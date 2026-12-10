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

// isTopologyResponse only matches complete, well-formed topology shapes: a loose
// match would turn ordinary replies (SLOWLOG GET, Lua tables) into TRYAGAIN.
func isTopologyResponse(v *RESPValue) bool {
	if v.IsRedirectError() {
		return true
	}
	if _, ok := clusterNodesText(v); ok {
		return true
	}
	if v.Type != Array || len(v.Array) == 0 {
		return false
	}
	if first := &v.Array[0]; (first.Type == Array || first.Type == Map) && looksLikeShards(first.Array) {
		return true
	}
	return looksLikeSlots(v)
}

// looksLikeSlots matches CLUSTER SLOTS: [[start, end, [ip, port, id, ...], ...], ...].
func looksLikeSlots(v *RESPValue) bool {
	for i := range v.Array {
		slotRange := &v.Array[i]
		if slotRange.Type != Array || len(slotRange.Array) < 3 {
			return false
		}
		start, end := &slotRange.Array[0], &slotRange.Array[1]
		if start.Type != Integer || end.Type != Integer || start.Int < 0 || start.Int > end.Int || end.Int > 16383 {
			return false
		}
		for j := 2; j < len(slotRange.Array); j++ {
			node := &slotRange.Array[j]
			if node.Type != Array || len(node.Array) < 3 || node.Array[0].Type != BulkString ||
				node.Array[1].Type != Integer || node.Array[2].Type != BulkString {
				return false
			}
		}
	}
	return true
}

// CLUSTER NODES is a bulk string in RESP2 and a "txt" verbatim string in RESP3.
func clusterNodesText(v *RESPValue) (string, bool) {
	text := v.Str
	switch {
	case v.Type == BulkString && !v.Null:
	case v.Type == VerbatimString && strings.HasPrefix(text, "txt:"):
		text = text[len("txt:"):]
	default:
		return "", false
	}
	return text, looksLikeClusterNodes(text)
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
	// READONLY is routine on replica endpoints and is not a topology signal.
	code, _, _ := strings.Cut(v.Str, " ")
	switch code {
	case "NOAUTH", "WRONGPASS", "MASTERDOWN", "CLUSTERDOWN":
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

// rewriteTopologyInPlace expects a value accepted by isTopologyResponse.
func rewriteTopologyInPlace(v *RESPValue, nodeMap map[string]string) error {
	if v.IsRedirectError() {
		if !v.RewriteRedirectError(nodeMap) {
			return fmt.Errorf("unmapped redirect")
		}
		return nil
	}
	if text, ok := clusterNodesText(v); ok {
		rewritten, err := rewriteClusterNodes(text, nodeMap)
		if err != nil {
			return err
		}
		v.Str = v.Str[:len(v.Str)-len(text)] + rewritten
		return nil
	}
	if looksLikeShards(v.Array[0].Array) {
		return rewriteClusterShards(v, nodeMap)
	}
	for i := range v.Array {
		slotRange := &v.Array[i]
		for j := 2; j < len(slotRange.Array); j++ {
			node := &slotRange.Array[j]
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

func rewriteClusterNodes(text string, nodeMap map[string]string) (string, error) {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	rewritten := make([]string, 0, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		address := strings.SplitN(strings.SplitN(fields[1], ",", 2)[0], "@", 2)[0]
		local, ok := nodeMap[address]
		if !ok {
			// Failed or address-less nodes may legitimately be missing from the map.
			if !reachableNodeFlags(fields[2]) || failedNodeFlags(fields[2]) {
				continue
			}
			return "", fmt.Errorf("unmapped cluster node")
		}
		// No remote hostname or usable gossip address should escape to clients.
		fields[1] = local + "@0"
		for j := 8; j < len(fields); j++ {
			// Migration/import annotations contain node IDs, not dialable endpoints.
			if strings.Contains(fields[j], ":") {
				return "", fmt.Errorf("unexpected cluster node metadata")
			}
		}
		rewritten = append(rewritten, strings.Join(fields, " "))
	}
	if len(rewritten) == 0 {
		return "", fmt.Errorf("no usable cluster nodes")
	}
	return strings.Join(rewritten, "\n") + "\n", nil
}

// looksLikeClusterNodes requires every line to be a CLUSTER NODES record.
func looksLikeClusterNodes(value string) bool {
	lines := strings.Split(strings.TrimSpace(value), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 8 || len(fields[0]) != 40 || !strings.Contains(fields[1], ":") {
			return false
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return false
		}
	}
	return true
}
