package proxy

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestRESP3RoundTrip(t *testing.T) {
	for _, wire := range []string{
		"_\r\n", "#t\r\n", "#f\r\n", ",1.234567890123456789\r\n",
		",inf\r\n", ",-inf\r\n", ",nan\r\n", "(3492890328409238509324850943850943825024385\r\n",
		"!16\r\nREADONLY replica\r\n", "=9\r\ntxt:hello\r\n",
		"%2\r\n+one\r\n:1\r\n+two\r\n~2\r\n#t\r\n_\r\n",
		">3\r\n+message\r\n+channel\r\n$4\r\ndata\r\n",
		"|1\r\n+ttl\r\n:10\r\n%0\r\n",
		"*2\r\n|1\r\n+ttl\r\n:10\r\n+first\r\n+second\r\n",
		"|0\r\n|0\r\n+OK\r\n",
		"%0\r\n", "~0\r\n", "$-1\r\n", "*-1\r\n",
	} {
		t.Run(wire, func(t *testing.T) {
			r := NewRESPReader(strings.NewReader(wire + "+NEXT\r\n"))
			v, err := r.ReadValue()
			if err != nil {
				t.Fatal(err)
			}
			if got := string(v.Serialize()); got != wire {
				t.Fatalf("got %q, want %q", got, wire)
			}
			next, err := r.ReadValue()
			if err != nil || next.Str != "NEXT" {
				t.Fatalf("lost framing: %+v, %v", next, err)
			}
		})
	}
}

func TestRESP3StreamedValues(t *testing.T) {
	for wire, want := range map[string]string{
		"$?\r\n;3\r\nfoo\r\n;3\r\nbar\r\n;0\r\n": "$6\r\nfoobar\r\n",
		"*?\r\n:1\r\n~?\r\n#f\r\n.\r\n.\r\n":     "*2\r\n:1\r\n~1\r\n#f\r\n",
		"%?\r\n+k\r\n_\r\n.\r\n":                 "%1\r\n+k\r\n_\r\n",
	} {
		v, err := NewRESPReader(strings.NewReader(wire)).ReadValue()
		if err != nil {
			t.Fatal(err)
		}
		if got := string(v.Serialize()); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestRESP3InvalidValues(t *testing.T) {
	for _, wire := range []string{
		"_x\r\n", "#x\r\n", ",nope\r\n", "(1x\r\n", "(--1\r\n",
		"!-1\r\n", "=-1\r\n", "=3\r\nabc\r\n", "% -1\r\n", "~-1\r\n",
		"%?\r\n+k\r\n.\r\n", "$?\r\n;-1\r\n", "$?\r\n;2\r\nabxx",
		"*?\r\n.x\r\n", "%1\r\n+k\r\n", "|1\r\n+k\r\n:1\r\n",
	} {
		t.Run(wire, func(t *testing.T) {
			if _, err := NewRESPReader(strings.NewReader(wire)).ReadValue(); err == nil {
				t.Fatal("accepted invalid value")
			}
		})
	}
}

func TestRESP3ServerForwarding(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "cluster"}[cluster], func(t *testing.T) {
			server, upstream := net.Pipe()
			client, downstream := net.Pipe()
			defer server.Close()
			defer upstream.Close()
			defer client.Close()
			defer downstream.Close()
			p := &Proxy{nodeMap: map[string]string{"10.0.0.1:6379": "127.0.0.1:6380"}}
			done := make(chan error, 1)
			go func() {
				if cluster {
					done <- p.proxyServerResponses(server, downstream)
				} else {
					done <- p.copyAndTrace(server, downstream, "", "")
				}
			}()
			wire := "%1\r\n+proto\r\n:3\r\n>2\r\n+invalidate\r\n*1\r\n+k\r\n|1\r\n+ttl\r\n:5\r\n_\r\n-MOVED 1 10.0.0.1:6379\r\n"
			want := wire
			if cluster {
				want = strings.ReplaceAll(wire, "10.0.0.1:6379", "127.0.0.1:6380")
			}
			go func() { upstream.Write([]byte(wire)); upstream.Close() }()
			client.SetReadDeadline(time.Now().Add(time.Second))
			got := make([]byte, len(want))
			if _, err := io.ReadFull(client, got); err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("got %q", got)
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("worker did not stop")
			}
		})
	}
}

func TestRESP3RecoveryErrors(t *testing.T) {
	for _, kind := range []RESPType{BlobError, Error} {
		v := &RESPValue{Type: Map, Array: []RESPValue{{Type: BulkString, Str: "error"}, {Type: kind, Str: "CLUSTERDOWN unavailable"}}}
		if !needsDiscovery(v) {
			t.Fatal("missed recovery error")
		}
		v.Array[1].Str = "WRONGTYPE bad type"
		if needsDiscovery(v) {
			t.Fatal("logical error requested discovery")
		}
		redirect := &RESPValue{Type: kind, Str: "MOVED 1 10.0.0.1:6379"}
		if err := rewriteTopology(redirect, map[string]string{"10.0.0.1:6379": "127.0.0.1:6380"}); err != nil {
			t.Fatal(err)
		}
		if redirect.Type != kind || redirect.Str != "MOVED 1 127.0.0.1:6380" {
			t.Fatalf("bad redirect: %+v", redirect)
		}
	}
}

func TestRESP3ShardsRewrite(t *testing.T) {
	for _, missing := range []bool{false, true} {
		node := shardNode("10.96.0.3", 11011)
		node.Type = Map
		v := shardsResponse(node)
		v.Array[0].Type = Map
		v.Attributes = []RESPValue{{Type: Attribute, Array: []RESPValue{{Type: BulkString, Str: "ttl"}, {Type: Integer, Int: 10}}}}
		wire := v.Serialize()
		// Exercise actual RESP3 decoding, not just hand-constructed values.
		v, err := NewRESPReader(bytes.NewReader(wire)).ReadValue()
		if err != nil {
			t.Fatal(err)
		}
		mapping := map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}
		if missing {
			delete(mapping, "10.96.0.3:11011")
		}
		err = rewriteTopology(v, mapping)
		if missing {
			if err == nil || !bytes.Equal(v.Serialize(), wire) {
				t.Fatal("unmapped RESP3 topology did not fail atomically")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got := v.Array[0].Array[3].Array[0]
		if v.Array[0].Type != Map || got.Type != Map || len(v.Attributes) != 1 {
			t.Fatal("lost RESP3 maps or attributes")
		}
		if got.Array[fieldIndex(got.Array, "port")].Int != 16381 {
			t.Fatal("incorrect local port")
		}
		if strings.Contains(string(v.Serialize()), "10.96.") || strings.Contains(string(v.Serialize()), "remote.example") {
			t.Fatal("leaked remote endpoint")
		}
	}
}

func TestHelloAuthInterception(t *testing.T) {
	for _, args := range [][]string{
		{"HELLO", "3"},
		{"HELLO", "3", "AUTH", "default", "ignored"},
		{"HELLO", "3", "auth", "default", "ignored", "SETNAME", "AUTH"},
		{"HELLO", "3", "SETNAME", "AUTH", "AUTH", "default", "ignored"},
	} {
		client, downstream := net.Pipe()
		server, upstream := net.Pipe()
		p := &Proxy{}
		done := make(chan error, 1)
		go func() { done <- p.proxyClientCommands(downstream, server) }()
		command := &RESPValue{Type: Array}
		for _, arg := range args {
			command.Array = append(command.Array, RESPValue{Type: BulkString, Str: arg})
		}
		go func() { client.Write(command.Serialize()); client.Close() }()
		upstream.SetReadDeadline(time.Now().Add(time.Second))
		v, err := NewRESPReader(upstream).ReadValue()
		if err != nil {
			t.Fatal(err)
		}
		want := &RESPValue{Type: Array, Array: []RESPValue{{Type: BulkString, Str: "HELLO"}, {Type: BulkString, Str: "3"}}}
		if len(args) > 5 {
			want.Array = append(want.Array, RESPValue{Type: BulkString, Str: "SETNAME"}, RESPValue{Type: BulkString, Str: "AUTH"})
		}
		if !bytes.Equal(v.Serialize(), want.Serialize()) {
			t.Fatalf("got %q, want %q", v.Serialize(), want.Serialize())
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("worker did not stop")
		}
		client.Close()
		downstream.Close()
		server.Close()
		upstream.Close()
	}
}
