package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"

	"github.com/awasilyev/cloud-memstore-proxy/pkg/auth"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/discovery"
)

func cloneNodeMap(current map[string]string) map[string]string {
	next := make(map[string]string, len(current))
	for remote, local := range current {
		next[remote] = local
	}
	return next
}

type connectionSettings struct {
	remoteAddr    string
	tlsConfig     *tls.Config
	authPassword  string
	tokenSource   *auth.IAMTokenProvider
	isClusterMode bool
}

func (p *Proxy) connectionSettings() connectionSettings {
	if p.manager != nil {
		p.manager.mu.Lock()
		defer p.manager.mu.Unlock()
	}
	return connectionSettings{p.remoteAddr, p.tlsConfig, p.authPassword, p.tokenSource, p.isClusterMode}
}

// Published maps are immutable, so a response uses one complete topology generation.
func (p *Proxy) topologyMap() map[string]string {
	if p.manager == nil {
		return p.nodeMap
	}
	p.manager.mu.Lock()
	defer p.manager.mu.Unlock()
	return p.manager.nodeMap
}

func (p *Proxy) requestRefresh() <-chan struct{} {
	if p.manager != nil {
		return p.manager.refresh.request()
	}
	return nil
}

// RequestRefresh starts or joins a recovery cycle. It completes only after success or shutdown.
func (m *Manager) RequestRefresh() <-chan struct{} { return m.refresh.request() }

// RunRefresh runs the single discovery worker. No discovery happens while healthy and idle.
// Failed attempts retry independently of client traffic until success or cancellation.
func (m *Manager) RunRefresh(ctx context.Context, discover func(context.Context) error) {
	m.refresh.run(ctx, discover)
}

func (m *Manager) ProxyCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.proxies)
}

// RefreshEndpoints updates discovery/read endpoints without changing their local ports.
// Credentials and TLS settings must be configured before this call.
func (m *Manager) RefreshEndpoints(ctx context.Context, endpoints []discovery.Endpoint) error {
	if err := m.ensureTokenSource(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	activeTypes := make(map[string]bool)
	for i, endpoint := range endpoints {
		activeTypes[endpoint.Type] = true
		var target *Proxy
		for _, p := range m.proxies {
			if p.endpoint.Type == endpoint.Type {
				target = p
				break
			}
		}
		if target == nil {
			if err := m.addProxyLocked(endpoint, m.config.StartPort+i); err != nil {
				return err
			}
			target = m.proxies[len(m.proxies)-1]
		}
		m.updateTargetLocked(target, endpoint)
	}
	// Drop stale API endpoint keys; cluster mappings will be replaced on discovery.
	next := make(map[string]string)
	for _, p := range m.proxies {
		if !strings.HasPrefix(p.endpoint.Type, "cluster-") && !activeTypes[p.endpoint.Type] {
			p.remoteAddr = ""
		}
		if p.remoteAddr != "" {
			next[p.remoteAddr] = p.localAddr
		}
	}
	m.nodeMap = next
	return nil
}

func (m *Manager) updateTargetLocked(p *Proxy, endpoint discovery.Endpoint) {
	p.endpoint = endpoint
	p.remoteAddr = net.JoinHostPort(endpoint.Host, strconv.Itoa(endpoint.Port))
	p.tlsConfig = m.tlsConfigFor(endpoint.Host)
	p.authPassword = m.authPassword
	p.tokenSource = m.tokenSource
	p.isClusterMode = m.isClusterMode
}

// maxPortProbes bounds the search for a free local port when a node listener is created.
const maxPortProbes = 100

// addNodeProxyLocked creates a node listener, skipping local ports already taken by
// other processes (e.g. a second proxy sidecar or the health server).
func (m *Manager) addNodeProxyLocked(endpoint discovery.Endpoint) error {
	for attempt := 0; ; attempt++ {
		err := m.addProxyLocked(endpoint, m.nextNodePort)
		if m.nextNodePort != 0 {
			m.nextNodePort++
		}
		if err == nil || m.nextNodePort == 0 || !errors.Is(err, syscall.EADDRINUSE) || attempt+1 >= maxPortProbes || m.nextNodePort > 65535 {
			return err
		}
	}
}

func (m *Manager) reconcileNodes(ctx context.Context, nodes []ClusterNode, startPort int) (int, error) {
	if err := m.ensureTokenSource(ctx); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.nextNodePort < startPort {
		m.nextNodePort = startPort
	}
	next := make(map[string]string)
	active := make(map[string]bool)
	added := 0
	for _, node := range nodes {
		// Nodes in fail/fail? state stay mapped: CLUSTER SLOTS may still list them.
		if !reachableNodeFlags(node.Flags) {
			continue
		}
		host, port, err := net.SplitHostPort(node.Address)
		if err != nil || host == "" || node.Port == 0 {
			return added, fmt.Errorf("invalid cluster node address %q", node.Address)
		}
		remotePort, err := strconv.Atoi(port)
		if err != nil || remotePort < 1 || remotePort > 65535 {
			return added, fmt.Errorf("invalid cluster node port %q", port)
		}
		endpoint := discovery.Endpoint{Host: host, Port: remotePort, Type: "cluster-" + node.Role}
		p := m.nodeProxies[node.ID]
		if p == nil {
			if err := m.addNodeProxyLocked(endpoint); err != nil {
				return added, err
			}
			p = m.proxies[len(m.proxies)-1]
			m.nodeProxies[node.ID] = p
			added++
		}
		m.updateTargetLocked(p, endpoint)
		next[node.Address] = p.localAddr
		active[node.ID] = true
	}
	if len(active) == 0 {
		return added, fmt.Errorf("no usable cluster nodes found")
	}
	// Keep retired listeners reserved: cached client addresses must never reach a different node.
	for id, p := range m.nodeProxies {
		if !active[id] {
			p.remoteAddr = ""
		}
	}
	m.isClusterMode = true
	for _, p := range m.proxies {
		p.isClusterMode = true
		if !strings.HasPrefix(p.endpoint.Type, "cluster-") {
			if _, exists := next[p.remoteAddr]; !exists && p.remoteAddr != "" {
				next[p.remoteAddr] = p.localAddr
			}
		}
	}
	m.nodeMap = next
	return added, nil
}

// reachableNodeFlags reports whether a node has a usable client address.
func reachableNodeFlags(flags string) bool {
	for _, flag := range strings.Split(flags, ",") {
		switch flag {
		case "noaddr", "handshake":
			return false
		}
	}
	return true
}

func failedNodeFlags(flags string) bool {
	for _, flag := range strings.Split(flags, ",") {
		switch flag {
		case "fail", "fail?":
			return true
		}
	}
	return false
}
