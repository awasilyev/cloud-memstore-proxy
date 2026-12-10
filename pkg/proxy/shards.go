package proxy

import (
	"fmt"
	"net"
	"strconv"
)

// CLUSTER SHARDS uses key/value arrays in RESP2 and maps in RESP3.
func fieldIndex(fields []RESPValue, name string) int {
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i].Type == BulkString && fields[i].Str == name {
			return i + 1
		}
	}
	return -1
}

func looksLikeShards(fields []RESPValue) bool {
	return fieldIndex(fields, "nodes") >= 0 && fieldIndex(fields, "slots") >= 0
}

func validateFields(v *RESPValue) error {
	if (v.Type != Array && v.Type != Map) || len(v.Array)%2 != 0 {
		return fmt.Errorf("invalid SHARDS record")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(v.Array); i += 2 {
		key := v.Array[i]
		if key.Type != BulkString || seen[key.Str] {
			return fmt.Errorf("invalid or duplicate SHARDS field")
		}
		seen[key.Str] = true
	}
	return nil
}

func setField(v *RESPValue, key string, value RESPValue) {
	if i := fieldIndex(v.Array, key); i >= 0 {
		v.Array[i] = value
	} else {
		v.Array = append(v.Array, RESPValue{Type: BulkString, Str: key}, value)
	}
}

func rewriteClusterShards(v *RESPValue, nodeMap map[string]string) error {
	for i := range v.Array {
		shard := &v.Array[i]
		if err := validateFields(shard); err != nil {
			return err
		}
		slotsIndex, nodesIndex := fieldIndex(shard.Array, "slots"), fieldIndex(shard.Array, "nodes")
		if slotsIndex < 0 || nodesIndex < 0 {
			return fmt.Errorf("SHARDS missing slots or nodes")
		}
		slots := &shard.Array[slotsIndex]
		if slots.Type != Array || len(slots.Array)%2 != 0 {
			return fmt.Errorf("invalid shard slots")
		}
		for j := 0; j < len(slots.Array); j += 2 {
			start, end := slots.Array[j], slots.Array[j+1]
			if start.Type != Integer || end.Type != Integer || start.Int < 0 || end.Int > 16383 || start.Int > end.Int {
				return fmt.Errorf("invalid shard slot range")
			}
		}
		nodes := &shard.Array[nodesIndex]
		if nodes.Type != Array || len(nodes.Array) == 0 {
			return fmt.Errorf("SHARDS missing nodes")
		}
		for j := range nodes.Array {
			if err := rewriteShardNode(&nodes.Array[j], nodeMap); err != nil {
				return err
			}
		}
	}
	return nil
}

func rewriteShardNode(node *RESPValue, nodeMap map[string]string) error {
	if err := validateFields(node); err != nil {
		return err
	}
	ports := make([]int64, 0, 2)
	for _, key := range []string{"port", "tls-port"} {
		if i := fieldIndex(node.Array, key); i >= 0 {
			value := node.Array[i]
			if value.Type != Integer || value.Int < 0 || value.Int > 65535 {
				return fmt.Errorf("invalid shard node port")
			}
			if value.Int > 0 {
				ports = append(ports, value.Int)
			}
		}
	}
	offline := false
	if i := fieldIndex(node.Array, "health"); i >= 0 {
		offline = node.Array[i].Str == "offline" || node.Array[i].Str == "fail"
	}
	local := ""
	for _, key := range []string{"ip", "endpoint", "hostname"} {
		if i := fieldIndex(node.Array, key); i >= 0 {
			value := node.Array[i]
			if value.Type != BulkString || value.Null {
				continue
			}
			for _, port := range ports {
				if candidate, found := nodeMap[net.JoinHostPort(value.Str, strconv.FormatInt(port, 10))]; found {
					local = candidate
					break
				}
			}
			if local != "" {
				break
			}
		}
	}
	if local == "" && !offline {
		return fmt.Errorf("unmapped shard node")
	}
	host := ""
	localPort := int64(0)
	if local != "" {
		var err error
		var portString string
		host, portString, err = net.SplitHostPort(local)
		if err != nil {
			return err
		}
		localPort, err = strconv.ParseInt(portString, 10, 64)
		if err != nil || localPort < 1 || localPort > 65535 {
			return fmt.Errorf("invalid local shard port")
		}
	}
	// Local connections are plaintext even when the upstream listener uses TLS.
	setField(node, "port", RESPValue{Type: Integer, Int: localPort})
	for _, key := range []string{"ip", "endpoint", "hostname"} {
		if key != "hostname" || fieldIndex(node.Array, key) >= 0 {
			setField(node, key, RESPValue{Type: BulkString, Str: host})
		}
	}
	if fieldIndex(node.Array, "tls-port") >= 0 {
		setField(node, "tls-port", RESPValue{Type: Integer, Int: 0})
	}
	return nil
}
