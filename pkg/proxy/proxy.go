package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/awasilyev/cloud-memstore-proxy/pkg/auth"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/config"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/discovery"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/logger"
)

const (
	authResponseBufferSize = 1024 // Buffer size for reading AUTH command responses
)

// isConnectionClosedError checks if an error is a connection closure error
// This includes EOF and "use of closed network connection" errors, which are expected
// when connections are closed normally
func isConnectionClosedError(err error) bool {
	if err == nil {
		return false
	}
	if err == io.EOF {
		return true
	}
	errStr := err.Error()
	// Check for various connection closure error messages
	return strings.Contains(errStr, "use of closed network connection") ||
		strings.Contains(errStr, "connection reset by peer") ||
		strings.Contains(errStr, "broken pipe")
}

// Manager manages multiple proxy instances
type Manager struct {
	config            *config.Config
	proxies           []*Proxy
	tokenSource       *auth.IAMTokenProvider
	authPassword      string // For Redis password auth
	authorizationMode string // From discovery: IAM_AUTH, PASSWORD_AUTH, AUTH_DISABLED
	tlsConfig         *tls.Config
	caPool            *x509.CertPool    // Instance CA certificates, nil when TLS verification is disabled
	perInstanceCA     bool              // CA is unique to the instance: chain verification identifies it
	nodeMap           map[string]string // Maps remote "ip:port" -> local "ip:port" for cluster redirects
	isClusterMode     bool              // True if cluster mode is detected
	mu                sync.Mutex
	refresh           *refreshCoordinator
	nodeProxies       map[string]*Proxy // Stable local listeners keyed by cluster node ID.
	nextNodePort      int
}

// Proxy represents a single proxy instance
type Proxy struct {
	localAddr     string
	remoteAddr    string
	endpoint      discovery.Endpoint
	listener      net.Listener
	config        *config.Config
	tokenSource   *auth.IAMTokenProvider
	authPassword  string // For Redis password auth
	tlsConfig     *tls.Config
	isClusterMode bool              // True if cluster mode redirect rewriting is enabled
	nodeMap       map[string]string // Maps remote "ip:port" -> local "ip:port" for cluster redirects
	tracing       bool              // Enable tracing mode
	connections   sync.WaitGroup
	shutdown      chan struct{}
	shutdownOnce  sync.Once
	manager       *Manager
}

// NewManager creates a new proxy manager
func NewManager(cfg *config.Config) *Manager {
	return &Manager{
		config:      cfg,
		proxies:     make([]*Proxy, 0),
		nodeMap:     make(map[string]string),
		refresh:     newRefreshCoordinator(),
		nodeProxies: make(map[string]*Proxy),
	}
}

// SetTLSConfig sets the TLS configuration for all proxies.
//
// Unless skipVerify is set, only the instance CA certificates in caCert are trusted (never the system
// roots) and the server certificate chain must verify against them. With a per-instance CA the chain
// identifies the instance; otherwise the endpoint IP must also be in the server certificate's SANs.
func (m *Manager) SetTLSConfig(caCert string, perInstanceCA, skipVerify bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if skipVerify {
		m.tlsConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // explicitly requested with -tls-skip-verify
		}
		logger.Info("WARNING: TLS certificate verification disabled (-tls-skip-verify)")
		return nil
	}

	if caCert == "" {
		return fmt.Errorf("no server CA certificate available to verify the instance; check memorystore.instances.get permission, or set -tls-skip-verify to connect without verification")
	}

	caCertPool := x509.NewCertPool()
	if !caCertPool.AppendCertsFromPEM([]byte(caCert)) {
		return fmt.Errorf("failed to parse CA certificate")
	}

	m.caPool = caCertPool
	m.perInstanceCA = perInstanceCA
	m.tlsConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    caCertPool,
		// Go's default verification always checks the hostname (the dialed IP), which cannot express the
		// per-instance CA chain-only check. VerifyConnection (set per endpoint in tlsConfigFor) replaces it
		// and, unlike VerifyPeerCertificate, also runs on resumed sessions.
		InsecureSkipVerify: true, //nolint:gosec // replaced by VerifyConnection
		VerifyConnection:   verifyConnection(caCertPool, ""),
	}

	logger.Info(fmt.Sprintf("TLS configuration initialized with instance CA certificates (per-instance CA: %v)", perInstanceCA))
	return nil
}

// tlsConfigFor returns the TLS configuration for connections to host, or nil when TLS is not configured
func (m *Manager) tlsConfigFor(host string) *tls.Config {
	if m.tlsConfig == nil || m.caPool == nil {
		return m.tlsConfig
	}
	cfg := m.tlsConfig.Clone()
	if !m.perInstanceCA {
		cfg.VerifyConnection = verifyConnection(m.caPool, host)
	}
	return cfg
}

// verifyConnection verifies the server chain against roots and, when host is set, that host is in the certificate's SANs
func verifyConnection(roots *x509.CertPool, host string) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		certs := cs.PeerCertificates
		if len(certs) == 0 {
			return fmt.Errorf("server presented no certificate")
		}

		intermediates := x509.NewCertPool()
		for _, cert := range certs[1:] {
			intermediates.AddCert(cert)
		}

		if _, err := certs[0].Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			DNSName:       host,
		}); err != nil {
			return &tls.CertificateVerificationError{UnverifiedCertificates: certs, Err: err}
		}
		return nil
	}
}

// SetAuthPassword sets the password for Redis authentication
func (m *Manager) SetAuthPassword(password string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authPassword = password
	if password != "" {
		logger.Info("Password authentication configured")
	}
}

// SetAuthorizationMode sets the authorization mode from discovery
func (m *Manager) SetAuthorizationMode(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authorizationMode = mode
	logger.Info(fmt.Sprintf("Authorization mode: %s", mode))
}

// SetClusterMode enables topology rewriting for cluster instances. It is set from the
// instance API before the first topology discovery, so responses are inspected even if
// that discovery fails. Cluster-disabled instances keep plain forwarding.
func (m *Manager) SetClusterMode(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.isClusterMode = enabled
	for _, p := range m.proxies {
		p.isClusterMode = enabled
	}
}

// ensureTokenSource creates the shared IAM token provider outside the manager lock:
// credential lookup can be slow and must not block new connections.
// Password auth takes precedence over IAM auth.
func (m *Manager) ensureTokenSource(ctx context.Context) error {
	m.mu.Lock()
	needed := m.authorizationMode == "IAM_AUTH" && m.authPassword == "" && m.tokenSource == nil
	m.mu.Unlock()
	if !needed {
		return nil
	}
	tokenSource, err := auth.NewIAMTokenProvider(ctx)
	if err != nil {
		return fmt.Errorf("failed to create IAM token provider: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tokenSource == nil {
		m.tokenSource = tokenSource
		logger.Info("IAM authentication initialized")
	}
	return nil
}

// AddProxy adds and starts a new proxy
func (m *Manager) AddProxy(ctx context.Context, endpoint discovery.Endpoint, localPort int) error {
	if err := m.ensureTokenSource(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addProxyLocked(endpoint, localPort)
}

func (m *Manager) addProxyLocked(endpoint discovery.Endpoint, localPort int) error {
	localAddr := net.JoinHostPort(m.config.LocalAddr, fmt.Sprint(localPort))
	remoteAddr := net.JoinHostPort(endpoint.Host, fmt.Sprint(endpoint.Port))

	proxy := &Proxy{
		localAddr:     localAddr,
		remoteAddr:    remoteAddr,
		endpoint:      endpoint,
		config:        m.config,
		tokenSource:   m.tokenSource,
		authPassword:  m.authPassword,
		tlsConfig:     m.tlsConfigFor(endpoint.Host),
		isClusterMode: m.isClusterMode,
		nodeMap:       m.nodeMap,
		tracing:       m.config.Tracing,
		shutdown:      make(chan struct{}),
		manager:       m,
	}

	if err := proxy.Start(); err != nil {
		return err
	}
	localAddr = proxy.listener.Addr().String()
	proxy.localAddr = localAddr

	// Track this node in the map for cluster redirect rewriting
	nextMap := cloneNodeMap(m.nodeMap)
	nextMap[remoteAddr] = localAddr
	m.nodeMap = nextMap
	proxy.nodeMap = nextMap

	m.proxies = append(m.proxies, proxy)
	return nil
}

// Shutdown shuts down all proxies
func (m *Manager) Shutdown() {
	m.mu.Lock()
	proxies := append([]*Proxy(nil), m.proxies...)
	m.mu.Unlock()

	for _, proxy := range proxies {
		proxy.Shutdown()
	}
}

// DiscoverAndAddClusterNodes discovers all nodes in a cluster and creates proxies for them
// Returns the number of additional nodes added (excluding the primary endpoint)
func (m *Manager) DiscoverAndAddClusterNodes(ctx context.Context, primaryEndpoint discovery.Endpoint, startPort int) (int, error) {
	m.mu.Lock()
	tlsConfig := m.tlsConfigFor(primaryEndpoint.Host)
	password, tokenSource := m.authPassword, m.tokenSource
	m.mu.Unlock()

	// Connect to the primary endpoint to discover cluster topology
	remoteAddr := net.JoinHostPort(primaryEndpoint.Host, fmt.Sprintf("%d", primaryEndpoint.Port))

	var conn net.Conn
	var err error

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if tlsConfig != nil {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsConfig}
		conn, err = tlsDialer.DialContext(ctx, "tcp", remoteAddr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", remoteAddr)
	}

	if err != nil {
		return 0, fmt.Errorf("failed to connect to primary endpoint: %w", err)
	}
	defer conn.Close()
	stopCancellation := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopCancellation()

	// Authenticate before running CLUSTER NODES
	if password != "" {
		if err := m.authenticatePasswordOnConn(conn, password); err != nil {
			return 0, fmt.Errorf("authentication failed: %w", err)
		}
	} else if tokenSource != nil {
		token, err := tokenSource.GetToken(ctx)
		if err != nil {
			return 0, fmt.Errorf("failed to get IAM token: %w", err)
		}
		if err := sendAuthCommand(conn, buildAuthCommand(token)); err != nil {
			return 0, fmt.Errorf("IAM authentication failed: %w", err)
		}
	}

	// Discover cluster nodes
	nodes, err := DiscoverClusterTopology(conn)
	if err != nil {
		return 0, fmt.Errorf("failed to discover cluster topology: %w", err)
	}

	if len(nodes) == 0 {
		return 0, fmt.Errorf("no cluster nodes found")
	}

	logger.Info(fmt.Sprintf("Discovered %d cluster nodes", len(nodes)))

	return m.reconcileNodes(ctx, nodes, startPort)
}

// buildAuthCommand constructs a RESP AUTH command for the given credential
func buildAuthCommand(credential string) string {
	return fmt.Sprintf("*2\r\n$4\r\nAUTH\r\n$%d\r\n%s\r\n", len(credential), credential)
}

// sendAuthCommand sends an AUTH command and validates the response
func sendAuthCommand(conn net.Conn, authCmd string) error {
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(authCmd)); err != nil {
		return fmt.Errorf("failed to send AUTH command: %w", err)
	}

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	response := make([]byte, authResponseBufferSize)
	n, err := conn.Read(response)
	if err != nil {
		return fmt.Errorf("failed to read AUTH response: %w", err)
	}

	respStr := string(response[:n])
	if len(respStr) >= 5 && respStr[:5] == "+OK\r\n" {
		conn.SetReadDeadline(time.Time{})
		conn.SetWriteDeadline(time.Time{})
		return nil
	}

	return fmt.Errorf("authentication failed: %s", respStr)
}

// authenticatePasswordOnConn performs password authentication on a connection
func (m *Manager) authenticatePasswordOnConn(conn net.Conn, password string) error {
	authCmd := buildAuthCommand(password)
	return sendAuthCommand(conn, authCmd)
}

// Start starts the proxy server
func (p *Proxy) Start() error {
	listener, err := net.Listen("tcp", p.localAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", p.localAddr, err)
	}
	p.listener = listener

	go p.acceptConnections()
	return nil
}

// Shutdown gracefully shuts down the proxy
func (p *Proxy) Shutdown() {
	p.shutdownOnce.Do(func() {
		close(p.shutdown)
		if p.listener != nil {
			p.listener.Close()
		}
		// Wait for all connections to finish (with timeout)
		done := make(chan struct{})
		go func() {
			p.connections.Wait()
			close(done)
		}()
		select {
		case <-done:
			logger.Debug(fmt.Sprintf("All connections closed for %s", p.localAddr))
		case <-time.After(5 * time.Second):
			logger.Error(fmt.Sprintf("Timeout waiting for connections to close for %s", p.localAddr))
		}
	})
}

// acceptConnections accepts and handles incoming connections
func (p *Proxy) acceptConnections() {
	for {
		select {
		case <-p.shutdown:
			return
		default:
		}

		// Set a deadline for Accept to allow checking shutdown channel
		p.listener.(*net.TCPListener).SetDeadline(time.Now().Add(1 * time.Second))

		clientConn, err := p.listener.Accept()
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			select {
			case <-p.shutdown:
				return
			default:
				logger.Error(fmt.Sprintf("Failed to accept connection: %v", err))
				continue
			}
		}

		p.connections.Add(1)
		go p.handleConnection(clientConn)
	}
}

// handleConnection handles a single client connection
func (p *Proxy) handleConnection(clientConn net.Conn) {
	defer p.connections.Done()
	defer clientConn.Close()

	settings := p.connectionSettings()
	if settings.remoteAddr == "" {
		// Retired node listener: its node left the cluster. Refusing is expected and
		// must not trigger discovery; clients refresh topology through other nodes.
		logger.Debug(fmt.Sprintf("Rejecting connection from %s: listener %s has no backend", clientConn.RemoteAddr(), p.localAddr))
		return
	}
	logger.Debug(fmt.Sprintf("New connection from %s to %s", clientConn.RemoteAddr(), settings.remoteAddr))

	// Connect to remote Valkey instance
	var remoteConn net.Conn
	var err error

	if settings.tlsConfig != nil {
		// Establish TLS connection
		logger.Debug(fmt.Sprintf("Establishing TLS connection to %s", settings.remoteAddr))
		dialer := &net.Dialer{
			Timeout: 5 * time.Second,
		}
		remoteConn, err = tls.DialWithDialer(dialer, "tcp", settings.remoteAddr, settings.tlsConfig)
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to establish TLS connection to remote: %v", err))
			p.requestRefresh()
			return
		}
		logger.Debug(fmt.Sprintf("TLS handshake completed successfully, local=%s remote=%s", remoteConn.LocalAddr(), remoteConn.RemoteAddr()))
	} else {
		// Plain TCP connection
		remoteConn, err = net.DialTimeout("tcp", settings.remoteAddr, 5*time.Second)
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to connect to remote: %v", err))
			p.requestRefresh()
			return
		}
		logger.Debug(fmt.Sprintf("Connected to remote, local=%s remote=%s", remoteConn.LocalAddr(), remoteConn.RemoteAddr()))
	}
	defer remoteConn.Close()

	// Enable TCP keepalive for client connection
	if tcpConn, ok := clientConn.(*net.TCPConn); ok {
		tcpConn.SetKeepAlive(true)
		tcpConn.SetKeepAlivePeriod(30 * time.Second)
		// Disable Nagle's algorithm for lower latency
		tcpConn.SetNoDelay(true)
	}

	// Enable TCP keepalive for remote connection (if it's a TCP connection under TLS)
	if tlsConn, ok := remoteConn.(*tls.Conn); ok {
		if tcpConn, ok := tlsConn.NetConn().(*net.TCPConn); ok {
			tcpConn.SetKeepAlive(true)
			tcpConn.SetKeepAlivePeriod(30 * time.Second)
			tcpConn.SetNoDelay(true)
		}
	} else if tcpConn, ok := remoteConn.(*net.TCPConn); ok {
		tcpConn.SetKeepAlive(true)
		tcpConn.SetKeepAlivePeriod(30 * time.Second)
		tcpConn.SetNoDelay(true)
	}

	// Perform authentication based on configuration
	// Password auth takes precedence over IAM auth
	if settings.authPassword != "" {
		// Password authentication (for Redis instances)
		if err := p.authenticatePassword(remoteConn, settings.authPassword); err != nil {
			logger.Error(fmt.Sprintf("Password authentication failed: %v", err))
			p.requestRefresh()
			return
		}
		logger.Debug("Password authentication successful")
	} else if settings.tokenSource != nil {
		// IAM authentication (for Valkey with IAM_AUTH authorization mode)
		if err := authenticateIAM(remoteConn, settings.tokenSource); err != nil {
			logger.Error(fmt.Sprintf("IAM authentication failed: %v", err))
			p.requestRefresh()
			return
		}
		logger.Debug("IAM authentication successful")
	}

	// Choose connection handling strategy based on cluster mode
	if settings.isClusterMode {
		// Cluster mode: intercept server responses and rewrite MOVED/ASK redirects
		p.handleClusterConnection(clientConn, remoteConn)
	} else {
		// Non-cluster mode: forward responses unparsed; dial/auth failures drive recovery.
		p.handleSimpleConnection(clientConn, remoteConn)
	}

	logger.Debug(fmt.Sprintf("Connection closed: %s", clientConn.RemoteAddr()))
}

// proxyClientCommands handles client-to-server forwarding with AUTH command interception
// Intercepts AUTH commands from clients and responds with +OK without forwarding to server
func (p *Proxy) proxyClientCommands(clientConn, serverConn net.Conn) error {
	respReader := NewRESPReader(clientConn)

	for {
		// Read a RESP command from the client
		value, err := respReader.ReadValue()
		if err != nil {
			// Treat connection closure errors as EOF for consistency
			if isConnectionClosedError(err) {
				return io.EOF
			}
			return fmt.Errorf("failed to read RESP command from client: %w", err)
		}

		// Trace the command received from client
		if p.tracing {
			rawData := value.Serialize()
			logger.Trace("CLIENT->PROXY", rawData)
		}

		// Check if this is an AUTH command
		// AUTH commands are arrays: *2\r\n$4\r\nAUTH\r\n$<len>\r\n<password>\r\n
		if value.Type == Array && len(value.Array) >= 2 {
			// Check if first element is "AUTH" (case-insensitive)
			cmdName := ""
			switch value.Array[0].Type {
			case BulkString, SimpleString:
				cmdName = strings.ToUpper(value.Array[0].Str)
			}

			if cmdName == "AUTH" {
				// Intercept AUTH command: respond with +OK to client, don't forward to server
				logger.Debug("Intercepted AUTH command from client, responding with +OK")
				authResponse := []byte("+OK\r\n")
				if p.tracing {
					logger.Trace("PROXY->CLIENT", authResponse)
				}
				if _, err := clientConn.Write(authResponse); err != nil {
					return fmt.Errorf("failed to send AUTH response to client: %w", err)
				}
				// Continue to next command without forwarding AUTH to server
				continue
			}
			// RESP3 clients can combine protocol negotiation and authentication.
			// Keep the proxy's upstream credentials, just as for standalone AUTH.
			if cmdName == "HELLO" {
				for i := 2; i < len(value.Array); {
					option := &value.Array[i]
					if option.Type != BulkString && option.Type != SimpleString {
						break
					}
					switch strings.ToUpper(option.Str) {
					case "AUTH":
						if i+2 >= len(value.Array) {
							i = len(value.Array)
							continue
						}
						value.Array = append(value.Array[:i], value.Array[i+3:]...)
					case "SETNAME":
						i += 2
					default:
						i = len(value.Array)
					}
				}
			}
		}

		// For all other commands, forward to server
		data := value.Serialize()
		if p.tracing {
			logger.Trace("PROXY->SERVER", data)
		}
		if _, err := serverConn.Write(data); err != nil {
			return fmt.Errorf("failed to forward command to server: %w", err)
		}
	}
}

// handleSimpleConnection intercepts AUTH and copies responses verbatim for non-cluster
// instances: there is no topology to rewrite, so responses are not parsed.
func (p *Proxy) handleSimpleConnection(clientConn, remoteConn net.Conn) {
	errChan := make(chan error, 2)

	// Client -> Proxy -> Server: intercept AUTH commands
	go func() {
		err := p.proxyClientCommands(clientConn, remoteConn)
		// Only log non-connection-closure errors
		if err != nil && !isConnectionClosedError(err) {
			logger.Debug(fmt.Sprintf("Client->Server proxy error: %v", err))
		}
		errChan <- err
	}()

	// Server -> Proxy -> Client
	go func() {
		err := p.copyAndTrace(remoteConn, clientConn, "SERVER->PROXY", "PROXY->CLIENT")
		errChan <- err
	}()

	// Wait for either direction to complete
	<-errChan
}

// handleClusterConnection handles bidirectional traffic with RESP protocol inspection
// Intercepts and rewrites MOVED/ASK responses to use local proxy addresses
func (p *Proxy) handleClusterConnection(clientConn, remoteConn net.Conn) {
	errChan := make(chan error, 2)

	// Client -> Proxy -> Server: intercept AUTH commands and forward others
	go func() {
		err := p.proxyClientCommands(clientConn, remoteConn)
		// Only log non-connection-closure errors (parse errors, etc.)
		if err != nil && !isConnectionClosedError(err) {
			logger.Debug(fmt.Sprintf("Client->Server proxy error: %v", err))
		}
		errChan <- err
	}()

	// Server -> Proxy -> Client: parse RESP and rewrite redirects, also trace
	go func() {
		err := p.proxyServerResponses(remoteConn, clientConn)
		// Only log non-connection-closure errors (parse errors, etc.)
		if err != nil && !isConnectionClosedError(err) {
			logger.Debug(fmt.Sprintf("Server->Client proxy error: %v", err))
		}
		errChan <- err
	}()

	// Wait for either direction to complete
	<-errChan
}

// proxyServerResponses rewrites cluster topology and inspects recovery errors.
// Writes are batched while more pipelined responses are already buffered.
func (p *Proxy) proxyServerResponses(serverConn, clientConn net.Conn) error {
	respReader := NewRESPReader(serverConn)
	writer := bufio.NewWriterSize(clientConn, 32*1024)

	for {
		value, err := respReader.ReadValue()
		if err != nil {
			// Upstream disconnects are not topology signals by themselves: a reconnect
			// that fails to dial or authenticate requests discovery.
			if isConnectionClosedError(err) || errors.Is(err, net.ErrClosed) {
				return io.EOF
			}
			return fmt.Errorf("failed to read RESP value: %w", err)
		}

		if p.tracing {
			logger.Trace("SERVER->PROXY", value.Serialize())
		}

		if needsDiscovery(value) {
			p.requestRefresh()
		}
		if isTopologyResponse(value) {
			// Flush earlier responses first: the rewrite may wait for discovery.
			if err := writer.Flush(); err != nil {
				return fmt.Errorf("failed to write to client: %w", err)
			}
			p.rewriteWithRefresh(value)
		}

		data := value.Serialize()
		if p.tracing {
			logger.Trace("PROXY->CLIENT", data)
		}
		if _, err := writer.Write(data); err != nil {
			return fmt.Errorf("failed to write to client: %w", err)
		}
		if respReader.Buffered() == 0 {
			if err := writer.Flush(); err != nil {
				return fmt.Errorf("failed to write to client: %w", err)
			}
		}
	}
}

// copyAndTrace copies data verbatim from src to dst, tracing it when enabled.
func (p *Proxy) copyAndTrace(src, dst net.Conn, inputLabel, outputLabel string) error {
	buf := make([]byte, 32*1024)
	for {
		nr, err := src.Read(buf)
		if nr > 0 {
			data := buf[:nr]
			if p.tracing {
				logger.Trace(inputLabel, data)
			}
			nw, ew := dst.Write(data)
			if p.tracing && nw > 0 {
				logger.Trace(outputLabel, data[:nw])
			}
			if ew != nil {
				return ew
			}
			if nw != nr {
				return io.ErrShortWrite
			}
		}
		if err != nil {
			if isConnectionClosedError(err) {
				return io.EOF
			}
			return err
		}
	}
}

// authenticateIAM performs IAM authentication with Valkey
func authenticateIAM(conn net.Conn, tokenSource *auth.IAMTokenProvider) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Get IAM token
	token, err := tokenSource.GetToken(ctx)
	if err != nil {
		return fmt.Errorf("failed to get IAM token: %w", err)
	}

	authCmd := buildAuthCommand(token)
	return sendAuthCommand(conn, authCmd)
}
