package proxy

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awasilyev/cloud-memstore-proxy/pkg/config"
)

func TestOrdinaryRepliesAreNotTopology(t *testing.T) {
	for name, v := range map[string]*RESPValue{
		"slowlog": {Type: Array, Array: []RESPValue{{Type: Array, Array: []RESPValue{
			{Type: Integer, Int: 1}, {Type: Integer, Int: 1700000000}, {Type: Integer, Int: 15},
			{Type: Array, Array: []RESPValue{{Type: BulkString, Str: "GET"}, {Type: BulkString, Str: "k"}}},
			{Type: BulkString, Str: "127.0.0.1:5000"}, {Type: BulkString, Str: ""},
		}}}},
		"lua table": {Type: Array, Array: []RESPValue{{Type: Array, Array: []RESPValue{
			{Type: Integer, Int: 1}, {Type: Integer, Int: 2}, {Type: Integer, Int: 3},
		}}}},
		"slot-like out of range": {Type: Array, Array: []RESPValue{{Type: Array, Array: []RESPValue{
			{Type: Integer, Int: 0}, {Type: Integer, Int: 20000},
			{Type: Array, Array: []RESPValue{{Type: BulkString, Str: "10.0.0.1"}, {Type: Integer, Int: 1}, {Type: BulkString, Str: "id"}}},
		}}}},
		"value containing one node line": {Type: BulkString, Str: testNodeID + " 10.96.0.3:11011@21011 master - 0 0 1 connected\nnot a node line\n"},
	} {
		t.Run(name, func(t *testing.T) {
			before := string(v.Serialize())
			if isTopologyResponse(v) {
				t.Fatal("ordinary reply detected as topology")
			}
			m := NewManager(&config.Config{RefreshWait: time.Second})
			p := &Proxy{manager: m}
			start := time.Now()
			p.rewriteWithRefresh(v)
			if string(v.Serialize()) != before || time.Since(start) > 100*time.Millisecond {
				t.Fatalf("ordinary reply modified or delayed: %q", v.Serialize())
			}
			select {
			case <-m.refresh.requests:
				t.Fatal("ordinary reply requested discovery")
			default:
			}
		})
	}
}

func TestRESP3ClusterNodesVerbatimRewrite(t *testing.T) {
	mapping := map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}
	v := &RESPValue{Type: VerbatimString, Str: "txt:" + testNodeID + " 10.96.0.3:11011@21011,remote.example myself,master - 0 0 1 connected 0-16383\n"}
	if err := rewriteTopology(v, mapping); err != nil {
		t.Fatal(err)
	}
	if v.Type != VerbatimString || !strings.HasPrefix(v.Str, "txt:") || strings.Contains(v.Str, "10.96.") ||
		strings.Contains(v.Str, "remote.example") || !strings.Contains(v.Str, "127.0.0.1:16381@0") {
		t.Fatalf("RESP3 CLUSTER NODES leaked or malformed: %q", v.Str)
	}
	unmapped := &RESPValue{Type: VerbatimString, Str: "txt:" + testNodeID + " 10.96.0.4:11012@21012 master - 0 0 1 connected\n"}
	if err := rewriteTopology(unmapped, mapping); err == nil {
		t.Fatal("unmapped RESP3 CLUSTER NODES accepted")
	}
}

func TestFailingNodesStayMapped(t *testing.T) {
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1"})
	t.Cleanup(m.Shutdown)
	nodes := []ClusterNode{
		{ID: "one", Address: "10.96.0.3:11001", Port: 11001, Flags: "master", Role: "master"},
		{ID: "two", Address: "10.96.0.3:11002", Port: 11002, Flags: "slave,fail?", Role: "replica"},
		{ID: "three", Address: "10.96.0.3:11003", Port: 11003, Flags: "slave,noaddr", Role: "replica"},
	}
	if _, err := m.reconcileNodes(context.Background(), nodes, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.nodeMap["10.96.0.3:11002"]; !ok {
		t.Fatal("fail? node dropped from the map")
	}
	if _, ok := m.nodeMap["10.96.0.3:11003"]; ok {
		t.Fatal("noaddr node mapped")
	}
	// The server keeps a fail? replica in CLUSTER SLOTS; the reply must still rewrite.
	if err := rewriteTopology(slotResponse("10.96.0.3:11001", "10.96.0.3:11002"), m.nodeMap); err != nil {
		t.Fatalf("SLOTS with fail? replica rejected: %v", err)
	}
}

func TestNodePortCollisionIsSkipped(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	busyPort := busy.Addr().(*net.TCPAddr).Port
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1"})
	t.Cleanup(m.Shutdown)
	node := ClusterNode{ID: "one", Address: "10.96.0.3:11001", Port: 11001, Flags: "master", Role: "master"}
	if _, err := m.reconcileNodes(context.Background(), []ClusterNode{node}, busyPort); err != nil {
		t.Fatalf("port collision broke discovery: %v", err)
	}
	if local := m.nodeProxies["one"].localAddr; local == busy.Addr().String() {
		t.Fatal("listener reused a busy port")
	}
}

func TestRetiredListenerAndDisconnectDoNotRequestDiscovery(t *testing.T) {
	m := NewManager(&config.Config{LocalAddr: "127.0.0.1"})
	t.Cleanup(m.Shutdown)
	nodes := []ClusterNode{
		{ID: "one", Address: "10.96.0.3:11001", Port: 11001, Flags: "master", Role: "master"},
		{ID: "two", Address: "10.96.0.3:11002", Port: 11002, Flags: "slave", Role: "replica"},
	}
	if _, err := m.reconcileNodes(context.Background(), nodes, 0); err != nil {
		t.Fatal(err)
	}
	retired := m.nodeProxies["two"]
	if _, err := m.reconcileNodes(context.Background(), nodes[:1], 0); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", retired.localAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("retired listener served a connection")
	}
	conn.Close()

	// An upstream disconnect alone is routine (idle timeout, QUIT).
	p := &Proxy{manager: m}
	server, upstream := net.Pipe()
	client, downstream := net.Pipe()
	defer client.Close()
	defer downstream.Close()
	go upstream.Close()
	if err := p.proxyServerResponses(server, downstream); err == nil {
		t.Fatal("expected EOF")
	}
	select {
	case <-m.refresh.requests:
		t.Fatal("routine event requested discovery")
	default:
	}
}

func TestRefreshCooldownAfterSuccess(t *testing.T) {
	r := fastCoordinator()
	r.cooldown = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	var calls atomic.Int32
	var last atomic.Int64
	go func() {
		defer close(workerDone)
		r.run(ctx, func(context.Context) error {
			calls.Add(1)
			last.Store(time.Now().UnixNano())
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); awaitRefresh(t, workerDone) })
	awaitRefresh(t, r.request())
	first := last.Load()
	awaitRefresh(t, r.request())
	if gap := time.Duration(last.Load() - first); calls.Load() != 2 || gap < r.cooldown {
		t.Fatalf("second cycle ignored cooldown: calls=%d gap=%s", calls.Load(), gap)
	}
}

func TestPipelinedResponsesAreForwardedInOrder(t *testing.T) {
	m := NewManager(&config.Config{})
	m.nodeMap = map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}
	p := &Proxy{manager: m}
	server, upstream := net.Pipe()
	client, downstream := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- p.proxyServerResponses(server, downstream); downstream.Close() }()
	var wire strings.Builder
	want := ""
	for i := 0; i < 50; i++ {
		wire.WriteString(":" + strconv.Itoa(i) + "\r\n")
		want += ":" + strconv.Itoa(i) + "\r\n"
	}
	wire.WriteString("-MOVED 1 10.96.0.3:11011\r\n")
	want += "-MOVED 1 127.0.0.1:16381\r\n"
	go func() { upstream.Write([]byte(wire.String())); upstream.Close() }()
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := make([]byte, len(want))
	n := 0
	for n < len(want) {
		k, err := client.Read(got[n:])
		if err != nil {
			t.Fatalf("read after %d bytes: %v", n, err)
		}
		n += k
	}
	if string(got) != want {
		t.Fatalf("got %q", got)
	}
	<-done
}
