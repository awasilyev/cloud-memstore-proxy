package proxy

import (
	"strings"
	"testing"
)

func shardNode(ip string, port int64) RESPValue {
	return RESPValue{Type: Array, Array: []RESPValue{
		{Type: BulkString, Str: "id"}, {Type: BulkString, Str: testNodeID},
		{Type: BulkString, Str: "port"}, {Type: Integer, Int: port},
		{Type: BulkString, Str: "ip"}, {Type: BulkString, Str: ip},
		{Type: BulkString, Str: "endpoint"}, {Type: BulkString, Str: "remote.example"},
		{Type: BulkString, Str: "hostname"}, {Type: BulkString, Str: "remote.example"},
		{Type: BulkString, Str: "role"}, {Type: BulkString, Str: "master"},
		{Type: BulkString, Str: "replication-offset"}, {Type: Integer, Int: 12345},
		{Type: BulkString, Str: "health"}, {Type: BulkString, Str: "online"},
	}}
}

func shardsResponse(nodes ...RESPValue) *RESPValue {
	return &RESPValue{Type: Array, Array: []RESPValue{{Type: Array, Array: []RESPValue{
		{Type: BulkString, Str: "slots"}, {Type: Array, Array: []RESPValue{{Type: Integer, Int: 0}, {Type: Integer, Int: 16383}}},
		{Type: BulkString, Str: "nodes"}, {Type: Array, Array: nodes},
	}}}}
}

func TestShardsRewrite(t *testing.T) {
	for _, variant := range []string{"plain", "tls-only", "both-ports", "endpoint-only", "null-endpoint", "ipv6"} {
		t.Run(variant, func(t *testing.T) {
			node := shardNode("10.96.0.3", 11011)
			remote := "10.96.0.3:11011"
			switch variant {
			case "tls-only":
				// TLS-only nodes can omit port, advertising only tls-port.
				for i := 0; i < len(node.Array); i += 2 {
					if node.Array[i].Str == "port" {
						node.Array[i].Str = "tls-port"
					}
				}
			case "both-ports":
				setField(&node, "port", RESPValue{Type: Integer, Int: 6379})
				setField(&node, "tls-port", RESPValue{Type: Integer, Int: 11011})
			case "endpoint-only":
				setField(&node, "ip", RESPValue{Type: BulkString, Null: true})
				remote = "remote.example:11011"
			case "null-endpoint":
				setField(&node, "endpoint", RESPValue{Type: BulkString, Null: true})
			case "ipv6":
				setField(&node, "ip", RESPValue{Type: BulkString, Str: "2001:db8::1"})
				remote = "[2001:db8::1]:11011"
			}
			v := shardsResponse(node)
			if err := rewriteTopology(v, map[string]string{remote: "127.0.0.1:16381"}); err != nil {
				t.Fatal(err)
			}
			wire := string(v.Serialize())
			if strings.Contains(wire, "10.96.") || strings.Contains(wire, "remote.example") || strings.Contains(wire, "2001:db8") {
				t.Fatalf("leaked SHARDS endpoint: %s", wire)
			}
			got := v.Array[0].Array[3].Array[0]
			if got.Array[fieldIndex(got.Array, "port")].Int != 16381 {
				t.Fatal("incorrect local client port")
			}
			if i := fieldIndex(got.Array, "tls-port"); i >= 0 && got.Array[i].Int != 0 {
				t.Fatal("upstream TLS port leaked")
			}
			for _, key := range []string{"id", "role", "health", "replication-offset"} {
				oldValue, newValue := node.Array[fieldIndex(node.Array, key)], got.Array[fieldIndex(got.Array, key)]
				if string(oldValue.Serialize()) != string(newValue.Serialize()) {
					t.Fatalf("%s changed", key)
				}
			}
		})
	}
}

func TestShardsOfflineNodesAreNotDialable(t *testing.T) {
	online := shardNode("10.96.0.3", 11011)
	offline := shardNode("10.96.0.4", 0)
	setField(&offline, "health", RESPValue{Type: BulkString, Str: "offline"})
	setField(&offline, "role", RESPValue{Type: BulkString, Str: "replica"})
	v := shardsResponse(online, offline)
	if err := rewriteTopology(v, map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}); err != nil {
		t.Fatal(err)
	}
	got := v.Array[0].Array[3].Array[1]
	if got.Array[fieldIndex(got.Array, "health")].Str != "offline" {
		t.Fatal("offline health changed")
	}
	if got.Array[fieldIndex(got.Array, "port")].Int != 0 {
		t.Fatal("offline node is dialable")
	}
	for _, key := range []string{"ip", "endpoint", "hostname"} {
		if got.Array[fieldIndex(got.Array, key)].Str != "" {
			t.Fatalf("offline %s leaked", key)
		}
	}
}

func TestTopologyRewriteIsAtomicAndRetryable(t *testing.T) {
	for _, response := range []*RESPValue{
		slotResponse("10.96.0.3:11011", "10.96.0.4:11012"),
		shardsResponse(shardNode("10.96.0.3", 11011), shardNode("10.96.0.4", 11012)),
		{Type: BulkString, Str: testNodeID + " 10.96.0.3:11011@21011 master - 0 0 1 connected\n" + testNodeID + " 10.96.0.4:11012@21012 slave - 0 0 1 connected\n"},
	} {
		original := string(response.Serialize())
		mapping := map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}
		if err := rewriteTopology(response, mapping); err == nil {
			t.Fatal("partial map accepted")
		}
		if string(response.Serialize()) != original {
			t.Fatal("failed rewrite mutated original response")
		}
		mapping["10.96.0.4:11012"] = "127.0.0.1:16382"
		if err := rewriteTopology(response, mapping); err != nil {
			t.Fatalf("retry after refresh failed: %v", err)
		}
		if strings.Contains(string(response.Serialize()), "10.96.") {
			t.Fatal("retry leaked remote address")
		}
	}
}

func TestMalformedShardsFailClosed(t *testing.T) {
	for _, variant := range []string{"unknown", "bad-port", "odd-record", "duplicate", "bad-slots"} {
		node := shardNode("10.96.0.3", 11011)
		switch variant {
		case "unknown":
			setField(&node, "ip", RESPValue{Type: BulkString, Str: "10.96.0.4"})
		case "bad-port":
			setField(&node, "port", RESPValue{Type: Integer, Int: 70000})
		case "odd-record":
			node.Array = append(node.Array, RESPValue{Type: BulkString, Str: "dangling"})
		case "duplicate":
			node.Array = append(node.Array, RESPValue{Type: BulkString, Str: "port"}, RESPValue{Type: Integer, Int: 11012})
		}
		v := shardsResponse(node)
		if variant == "bad-slots" {
			v.Array[0].Array[1].Array[1].Int = 16384
		}
		if err := rewriteTopology(v, map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}); err == nil {
			t.Fatalf("accepted %s", variant)
		}
	}
}
