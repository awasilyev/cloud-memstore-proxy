package proxy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awasilyev/cloud-memstore-proxy/pkg/config"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/discovery"
)

const testNodeID = "0123456789012345678901234567890123456789"

func slotResponse(addresses ...string) *RESPValue {
	rangeValue := RESPValue{Type: Array, Array: []RESPValue{{Type: Integer, Int: 0}, {Type: Integer, Int: 16383}}}
	for _, address := range addresses {
		host, port, _ := net.SplitHostPort(address)
		n, _ := strconv.Atoi(port)
		rangeValue.Array = append(rangeValue.Array, RESPValue{Type: Array, Array: []RESPValue{
			{Type: BulkString, Str: host}, {Type: Integer, Int: int64(n)}, {Type: BulkString, Str: testNodeID},
		}})
	}
	return &RESPValue{Type: Array, Array: []RESPValue{rangeValue}}
}

func TestTopologyRewrite(t *testing.T) {
	mapping := map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}
	for _, kind := range []string{"MOVED", "ASK"} {
		t.Run(kind, func(t *testing.T) {
			v := &RESPValue{Type: Error, Str: kind + " 0 10.96.0.3:11011"}
			if err := rewriteTopology(v, mapping); err != nil || v.Str != kind+" 0 127.0.0.1:16381" {
				t.Fatalf("rewrite: %v, %s", err, v.Str)
			}
			if err := rewriteTopology(&RESPValue{Type: Error, Str: kind + " 0 10.96.0.4:11012"}, mapping); err == nil {
				t.Fatal("unknown redirect accepted")
			}
		})
	}
	v := slotResponse("10.96.0.3:11011")
	v.Array[0].Array[2].Array = append(v.Array[0].Array[2].Array, RESPValue{Type: BulkString, Str: "remote.example"})
	if err := rewriteTopology(v, mapping); err != nil || strings.Contains(string(v.Serialize()), "10.96.") {
		t.Fatalf("SLOTS rewrite: %v, %s", err, v.Serialize())
	}
	if strings.Contains(string(v.Serialize()), "remote.example") {
		t.Fatal("remote SLOTS metadata leaked")
	}
	if err := rewriteTopology(slotResponse("10.96.0.3:11011", "10.96.0.4:11012"), mapping); err == nil {
		t.Fatal("partially mapped SLOTS accepted")
	}
	v = &RESPValue{Type: BulkString, Str: testNodeID + " 10.96.0.3:11011@21011,remote.example myself,master - 0 0 1 connected 0-16383\n"}
	if err := rewriteTopology(v, mapping); err != nil || strings.Contains(v.Str, "10.96.") || strings.Contains(v.Str, "remote.example") || !strings.Contains(v.Str, "127.0.0.1:16381@0") {
		t.Fatalf("NODES rewrite: %v, %s", err, v.Str)
	}
	if err := rewriteTopology(&RESPValue{Type: BulkString, Str: testNodeID + " 10.96.0.4:11012@21012 master - 0 0 1 connected\n"}, mapping); err == nil {
		t.Fatal("unmapped NODES accepted")
	}
	v = &RESPValue{Type: BulkString, Str: testNodeID + " 10.96.0.3:11011@21011 master - 0 0 1 connected\n" + strings.Repeat("a", 40) + " 10.96.0.4:11012@21012 fail,slave - 0 0 1 disconnected\n"}
	if err := rewriteTopology(v, mapping); err != nil || strings.Contains(v.Str, "10.96.") || strings.Contains(v.Str, "disconnected") {
		t.Fatalf("failed node blocked NODES discovery: %v, %s", err, v.Str)
	}
	ordinary := &RESPValue{Type: Array, Array: []RESPValue{{Type: Array, Array: []RESPValue{{Type: BulkString, Str: "10.96.0.3"}, {Type: Integer, Int: 11011}, {Type: BulkString, Str: "application data"}}}}}
	before := string(ordinary.Serialize())
	if err := rewriteTopology(ordinary, mapping); err != nil || string(ordinary.Serialize()) != before {
		t.Fatal("ordinary array modified")
	}
}

func TestParseClusterClientPort(t *testing.T) {
	for _, address := range []string{"10.96.0.3:11011@21011,hostname", "10.96.0.3:11011", "[::1]:11011@21011"} {
		nodes, err := parseClusterNodes(testNodeID + " " + address + " master - 0 0 1 connected 0-16383\n")
		if err != nil || len(nodes) != 1 || nodes[0].Port != 11011 || !strings.HasSuffix(nodes[0].Address, ":11011") {
			t.Fatalf("%s: %v, %+v", address, err, nodes)
		}
	}
}

// fakeBackend enforces AUTH, allowing tests to prove reconnected traffic is authenticated.
func fakeBackend(t *testing.T, name string) (discovery.Endpoint, *int, *sync.Mutex) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	connections := make(map[net.Conn]bool)
	authCount := 0
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for conn := range connections {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[conn] = true
			mu.Unlock()
			go func() {
				defer conn.Close()
				reader := NewRESPReader(conn)
				authed := false
				for {
					v, err := reader.ReadValue()
					if err != nil {
						return
					}
					if v.Type != Array || len(v.Array) == 0 {
						return
					}
					var reply string
					switch strings.ToUpper(v.Array[0].Str) {
					case "AUTH":
						if len(v.Array) == 2 && v.Array[1].Str == "secret" {
							authed = true
							mu.Lock()
							authCount++
							mu.Unlock()
							reply = "+OK\r\n"
						} else {
							reply = "-WRONGPASS\r\n"
						}
					case "CLUSTER":
						if !authed {
							reply = "-NOAUTH\r\n"
						} else {
							topology := testNodeID + " " + listener.Addr().String() + "@0 myself,master - 0 0 1 connected 0-16383\n"
							reply = fmt.Sprintf("$%d\r\n%s\r\n", len(topology), topology)
						}
					default:
						if authed {
							reply = "+" + name + "\r\n"
						} else {
							reply = "-NOAUTH\r\n"
						}
					}
					if _, err := conn.Write([]byte(reply)); err != nil {
						return
					}
				}
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	n, _ := strconv.Atoi(port)
	return discovery.Endpoint{Host: host, Port: n, Type: "primary"}, &authCount, &mu
}

func pingProxy(t *testing.T, address string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	fmt.Fprint(conn, "*1\r\n$4\r\nPING\r\n")
	v, err := NewRESPReader(conn).ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	return v.Str
}

func TestDiscoveryEndpointChangeReauthenticates(t *testing.T) {
	oldEndpoint, _, _ := fakeBackend(t, "OLD")
	newEndpoint, authCount, mu := fakeBackend(t, "NEW")
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1", StartPort: 0})
	m.SetAuthPassword("secret")
	if err := m.AddProxy(context.Background(), oldEndpoint, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	local := m.proxies[0].localAddr
	if got := pingProxy(t, local); got != "OLD" {
		t.Fatalf("got %s", got)
	}
	if err := m.RefreshEndpoints(context.Background(), []discovery.Endpoint{newEndpoint}); err != nil {
		t.Fatal(err)
	}
	if got := pingProxy(t, local); got != "NEW" {
		t.Fatalf("got %s", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if *authCount != 1 {
		t.Fatalf("new backend AUTH count: %d", *authCount)
	}
	if _, exists := m.nodeMap[net.JoinHostPort(oldEndpoint.Host, strconv.Itoa(oldEndpoint.Port))]; exists {
		t.Fatal("stale discovery address retained")
	}
}

func TestNodeTopologyChangeKeepsListener(t *testing.T) {
	oldEndpoint, _, _ := fakeBackend(t, "OLD")
	newEndpoint, _, _ := fakeBackend(t, "NEW")
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1"})
	m.SetAuthPassword("secret")
	t.Cleanup(m.Shutdown)
	node := ClusterNode{ID: testNodeID, Address: net.JoinHostPort(oldEndpoint.Host, strconv.Itoa(oldEndpoint.Port)), Port: oldEndpoint.Port, Role: "master"}
	if _, err := m.reconcileNodes(context.Background(), []ClusterNode{node}, 0); err != nil {
		t.Fatal(err)
	}
	local := m.nodeMap[node.Address]
	if got := pingProxy(t, local); got != "OLD" {
		t.Fatal(got)
	}
	oldAddress := node.Address
	node.Address = net.JoinHostPort(newEndpoint.Host, strconv.Itoa(newEndpoint.Port))
	node.Port = newEndpoint.Port
	// An IP-only change must also update the target and discard the old exact-match key.
	ipChange := node
	ipChange.Address = "192.0.2.1:11011"
	ipChange.Port = 11011
	if _, err := m.reconcileNodes(context.Background(), []ClusterNode{ipChange}, 0); err != nil {
		t.Fatal(err)
	}
	if m.nodeMap[ipChange.Address] != local || m.nodeProxies[node.ID].remoteAddr != ipChange.Address {
		t.Fatal("IP change not reconciled")
	}
	if _, err := m.reconcileNodes(context.Background(), []ClusterNode{node}, 0); err != nil {
		t.Fatal(err)
	}
	if m.nodeMap[node.Address] != local {
		t.Fatal("local listener changed")
	}
	if _, exists := m.nodeMap[oldAddress]; exists {
		t.Fatal("stale node retained")
	}
	if got := pingProxy(t, local); got != "NEW" {
		t.Fatal(got)
	}
}

func TestUnknownTopologyFailsClosedOnWire(t *testing.T) {
	for _, value := range []*RESPValue{
		slotResponse("10.96.0.3:11011", "10.96.0.4:11012"),
		shardsResponse(shardNode("10.96.0.3", 11011), shardNode("10.96.0.4", 11012)),
		{Type: Error, Str: "MOVED 0 10.96.0.4:11012"},
		{Type: BulkString, Str: testNodeID + " 10.96.0.4:11012@21012 master - 0 0 1 connected\n"},
	} {
		server, upstream := net.Pipe()
		client, downstream := net.Pipe()
		m := NewManager(&config.Config{})
		m.nodeMap = map[string]string{"10.96.0.3:11011": "127.0.0.1:16379"}
		p := &Proxy{manager: m}
		done := make(chan error, 1)
		go func() { done <- p.proxyServerResponses(server, downstream, true) }()
		go func() { upstream.Write(value.Serialize()); upstream.Close() }()
		client.SetReadDeadline(time.Now().Add(time.Second))
		got, err := NewRESPReader(client).ReadValue()
		if err != nil || got.Type != Error || !strings.HasPrefix(got.Str, "TRYAGAIN") || strings.Contains(got.Str, "10.96.") {
			t.Fatalf("leaked topology: %v, %+v", err, got)
		}
		select {
		case <-m.refresh.requests:
		default:
			t.Fatal("refresh not requested")
		}
		client.Close()
		downstream.Close()
		server.Close()
		<-done
	}
}

func TestAuthenticatedClusterDiscoveryRefresh(t *testing.T) {
	useFakeIAMCredentials(t)
	oldEndpoint, _, _ := fakeBackend(t, "OLD")
	newEndpoint, _, _ := fakeBackend(t, "NEW")
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1"})
	m.SetAuthorizationMode("IAM_AUTH")
	t.Cleanup(m.Shutdown)
	if err := m.AddProxy(context.Background(), oldEndpoint, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DiscoverAndAddClusterNodes(context.Background(), oldEndpoint, 0); err != nil {
		t.Fatal(err)
	}
	local := m.nodeProxies[testNodeID].localAddr
	if got := pingProxy(t, local); got != "OLD" {
		t.Fatal(got)
	}
	if err := m.RefreshEndpoints(context.Background(), []discovery.Endpoint{newEndpoint}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DiscoverAndAddClusterNodes(context.Background(), newEndpoint, 0); err != nil {
		t.Fatal(err)
	}
	if m.nodeProxies[testNodeID].localAddr != local {
		t.Fatal("listener changed after discovery")
	}
	if got := pingProxy(t, local); got != "NEW" {
		t.Fatal(got)
	}
	if _, err := m.DiscoverAndAddClusterNodes(context.Background(), discovery.Endpoint{Host: "127.0.0.1", Port: 0}, 0); err == nil {
		t.Fatal("discovery unexpectedly succeeded")
	}
	if got := pingProxy(t, local); got != "NEW" {
		t.Fatalf("failed discovery damaged last known target: %s", got)
	}
}

// ADC and token exchange are entirely local; no cloud credentials or API access are used.
func useFakeIAMCredentials(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"secret","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(server.Close)
	credential := map[string]string{
		"type":         "service_account",
		"client_email": "proxy-test@example.invalid",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"token_uri":    server.URL,
	}
	data, err := json.Marshal(credential)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
}

func TestSharedPSCNodesAndConcurrentRefresh(t *testing.T) {
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1"})
	t.Cleanup(m.Shutdown)
	nodes := []ClusterNode{
		{ID: "one", Address: "10.96.0.3:11001", Port: 11001, Role: "master"},
		{ID: "two", Address: "10.96.0.3:11002", Port: 11002, Role: "replica"},
		{ID: "three", Address: "10.96.0.3:11003", Port: 11003, Role: "replica"},
	}
	if _, err := m.reconcileNodes(context.Background(), nodes, 0); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, local := range m.nodeMap {
		if seen[local] {
			t.Fatal("nodes sharing an IP collapsed")
		}
		seen[local] = true
	}
	p := m.nodeProxies["one"]
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			settings := p.connectionSettings()
			mapping := p.topologyMap()
			_ = rewriteTopology(slotResponse(settings.remoteAddr), mapping)
		}
	}()
	for i := 0; i < 100; i++ {
		nodes[0].Address = fmt.Sprintf("10.96.0.4:%d", 11001+i)
		nodes[0].Port = 11001 + i
		if _, err := m.reconcileNodes(context.Background(), nodes, 0); err != nil {
			t.Fatal(err)
		}
	}
	<-done
	retired := m.nodeProxies["three"]
	if _, err := m.reconcileNodes(context.Background(), nodes[:2], 0); err != nil {
		t.Fatal(err)
	}
	if retired.connectionSettings().remoteAddr != "" {
		t.Fatal("retired listener still targets removed node")
	}
	if _, exists := p.topologyMap()[nodes[2].Address]; exists {
		t.Fatal("removed node still advertised")
	}
	replacement := ClusterNode{ID: "replacement", Address: "10.96.0.5:11004", Port: 11004, Role: "replica"}
	if _, err := m.reconcileNodes(context.Background(), append(nodes[:2:2], replacement), 0); err != nil {
		t.Fatal(err)
	}
	if m.nodeProxies[replacement.ID].localAddr == retired.localAddr {
		t.Fatal("retired listener reassigned to a different node ID")
	}
}

func TestShardsFieldOrdering(t *testing.T) {
	for _, keys := range [][]string{{"slots", "nodes"}, {"nodes", "slots"}} {
		slots := RESPValue{Type: Array, Array: []RESPValue{{Type: Integer, Int: 0}, {Type: Integer, Int: 16383}}}
		nodes := RESPValue{Type: Array, Array: []RESPValue{shardNode("10.96.0.3", 11011)}}
		values := map[string]RESPValue{"slots": slots, "nodes": nodes}
		v := &RESPValue{Type: Array, Array: []RESPValue{{Type: Array, Array: []RESPValue{
			{Type: BulkString, Str: keys[0]}, values[keys[0]],
			{Type: BulkString, Str: keys[1]}, values[keys[1]],
		}}}}
		if err := rewriteTopology(v, map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}); err != nil || v.Type != Array || strings.Contains(string(v.Serialize()), "10.96.") {
			t.Fatalf("unsafe SHARDS response: %v, %+v", err, v)
		}
	}
}

func TestFragmentedClusterDiscovery(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		if _, err := NewRESPReader(server).ReadValue(); err != nil {
			return
		}
		topology := testNodeID + " 10.96.0.3:11011@21011 master - 0 0 1 connected 0-16383\n"
		fmt.Fprintf(server, "$%d\r\n", len(topology))
		for i := 0; i < len(topology); i++ {
			if _, err := server.Write([]byte(topology[i : i+1])); err != nil {
				return
			}
		}
		fmt.Fprint(server, "\r\n")
	}()
	nodes, err := DiscoverClusterTopology(client)
	if err != nil || len(nodes) != 1 || nodes[0].Address != "10.96.0.3:11011" {
		t.Fatalf("fragmented discovery: %v, %+v", err, nodes)
	}
}
