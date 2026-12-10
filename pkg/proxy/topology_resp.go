package proxy

import (
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Rewriting is atomic: a failed attempt must leave the original remote endpoints
// intact so it can be retried against a newer map without mixing generations.
func rewriteTopology(v *RESPValue, nodeMap map[string]string) error {
	if !isTopologyResponse(v) {
		return nil
	}
	next := cloneRESP(*v)
	if err := rewriteTopologyInPlace(&next, nodeMap); err != nil {
		return err
	}
	*v = next
	return nil
}

func cloneRESP(v RESPValue) RESPValue {
	if v.Attributes != nil {
		next := make([]RESPValue, len(v.Attributes))
		for i := range v.Attributes {
			next[i] = cloneRESP(v.Attributes[i])
		}
		v.Attributes = next
	}
	if v.Array != nil {
		next := make([]RESPValue, len(v.Array))
		for i := range v.Array {
			next[i] = cloneRESP(v.Array[i])
		}
		v.Array = next
	}
	return v
}

func isTopologyResponse(v *RESPValue) bool {
	if v.IsRedirectError() || (v.Type == BulkString && looksLikeClusterNodes(v.Str)) {
		return true
	}
	if v.Type != Array || len(v.Array) == 0 || (v.Array[0].Type != Array && v.Array[0].Type != Map) {
		return false
	}
	first := v.Array[0].Array
	return looksLikeShards(first) || (len(first) >= 3 && first[0].Type == Integer && first[1].Type == Integer)
}

func needsDiscovery(v *RESPValue) bool {
	if v.Type == Array || v.Type == Map || v.Type == Set || v.Type == Push {
		for i := range v.Array {
			if needsDiscovery(&v.Array[i]) {
				return true
			}
		}
		return false
	}
	if v.Type != Error && v.Type != BlobError {
		return false
	}
	code, _, _ := strings.Cut(v.Str, " ")
	switch code {
	case "NOAUTH", "WRONGPASS", "READONLY", "MASTERDOWN", "CLUSTERDOWN":
		return true
	}
	return false
}

func (p *Proxy) rewriteWithRefresh(v *RESPValue) {
	if err := rewriteTopology(v, p.topologyMap()); err == nil {
		return
	}
	var done <-chan struct{}
	if p.manager != nil {
		// Recheck publication under the manager lock before requesting work. A burst
		// of responses from the previous generation must not start another refresh
		// immediately after a shared refresh has already fixed their mapping.
		p.manager.mu.Lock()
		if err := rewriteTopology(v, p.manager.nodeMap); err == nil {
			p.manager.mu.Unlock()
			return
		}
		done = p.manager.refresh.request()
		p.manager.mu.Unlock()
	}
	if p.manager != nil && p.manager.config.RefreshWait > 0 {
		timer := time.NewTimer(p.manager.config.RefreshWait)
		select {
		case <-done:
		case <-timer.C:
		case <-p.shutdown:
		}
		timer.Stop()
	}
	if err := rewriteTopology(v, p.topologyMap()); err != nil {
		*v = RESPValue{Type: Error, Str: "TRYAGAIN proxy topology is refreshing"}
	}
}

// Detect RESP2/RESP3 topology response shapes without modifying ordinary aggregates.
func rewriteTopologyInPlace(v *RESPValue, nodeMap map[string]string) error {
	if v.IsRedirectError() {
		if !v.RewriteRedirectError(nodeMap) {
			return fmt.Errorf("unmapped redirect")
		}
		return nil
	}
	if v.Type == BulkString && looksLikeClusterNodes(v.Str) {
		lines := strings.Split(strings.TrimSpace(v.Str), "\n")
		rewritten := make([]string, 0, len(lines))
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) < 8 {
				return fmt.Errorf("invalid cluster node")
			}
			if !usableNodeFlags(fields[2]) {
				continue
			}
			address := strings.SplitN(strings.SplitN(fields[1], ",", 2)[0], "@", 2)[0]
			local, ok := nodeMap[address]
			if !ok {
				return fmt.Errorf("unmapped cluster node")
			}
			// No remote hostname or usable gossip address should escape to clients.
			fields[1] = local + "@0"
			for j := 8; j < len(fields); j++ {
				// Migration/import annotations contain node IDs, not dialable endpoints.
				if strings.Contains(fields[j], ":") {
					return fmt.Errorf("unexpected cluster node metadata")
				}
			}
			rewritten = append(rewritten, strings.Join(fields, " "))
		}
		if len(rewritten) == 0 {
			return fmt.Errorf("no usable cluster nodes")
		}
		v.Str = strings.Join(rewritten, "\n") + "\n"
		return nil
	}
	if v.Type != Array || len(v.Array) == 0 || (v.Array[0].Type != Array && v.Array[0].Type != Map) {
		return nil
	}
	first := v.Array[0].Array
	if looksLikeShards(first) {
		return rewriteClusterShards(v, nodeMap)
	}
	if len(first) < 3 || first[0].Type != Integer || first[1].Type != Integer {
		return nil
	}
	for i := range v.Array {
		rangeValue := &v.Array[i]
		if rangeValue.Type != Array || len(rangeValue.Array) < 3 {
			return fmt.Errorf("invalid slot range")
		}
		for j := 2; j < len(rangeValue.Array); j++ {
			node := &rangeValue.Array[j]
			if node.Type != Array || len(node.Array) < 3 || node.Array[0].Type != BulkString || node.Array[1].Type != Integer {
				return fmt.Errorf("invalid slot node")
			}
			remote := net.JoinHostPort(node.Array[0].Str, strconv.FormatInt(node.Array[1].Int, 10))
			local, ok := nodeMap[remote]
			if !ok {
				return fmt.Errorf("unmapped slot node")
			}
			host, port, err := net.SplitHostPort(local)
			if err != nil {
				return err
			}
			n, err := strconv.ParseInt(port, 10, 64)
			if err != nil {
				return err
			}
			node.Array[0].Str, node.Array[1].Int = host, n
			// Optional hostname/endpoint metadata must not offer an alternate direct dial.
			node.Array = node.Array[:3]
		}
	}
	return nil
}

func looksLikeClusterNodes(value string) bool {
	fields := strings.Fields(value)
	if len(fields) < 8 || len(fields[0]) != 40 {
		return false
	}
	_, err := hex.DecodeString(fields[0])
	return err == nil && strings.Contains(fields[1], ":")
}
