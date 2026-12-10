package proxy

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awasilyev/cloud-memstore-proxy/pkg/config"
)

func fastCoordinator() *refreshCoordinator {
	r := newRefreshCoordinator()
	r.minInterval = 0
	r.baseDelay = 2 * time.Millisecond
	r.maxDelay = 8 * time.Millisecond
	r.jitter = func() float64 { return 0.5 }
	return r
}

func awaitRefresh(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh timed out")
	}
}

func TestRefreshIdleAndRetryWithoutTraffic(t *testing.T) {
	r := fastCoordinator()
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		r.run(ctx, func(context.Context) error {
			if calls.Add(1) < 3 {
				return errors.New("temporarily unavailable")
			}
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); awaitRefresh(t, workerDone) })
	select {
	case <-time.After(10 * time.Millisecond):
	}
	if calls.Load() != 0 {
		t.Fatal("healthy idle worker polled discovery")
	}
	awaitRefresh(t, r.request())
	if calls.Load() != 3 {
		t.Fatalf("failed discovery did not retry autonomously: %d", calls.Load())
	}
	select {
	case <-time.After(20 * time.Millisecond):
	}
	if calls.Load() != 3 {
		t.Fatal("discovery continued polling after success")
	}
	awaitRefresh(t, r.request())
	if calls.Load() != 4 {
		t.Fatal("new error did not initiate a new recovery cycle")
	}
}

func TestRefreshSingleFlightAndCancellation(t *testing.T) {
	r := fastCoordinator()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, workerDone := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	go func() {
		defer close(workerDone)
		r.run(ctx, func(ctx context.Context) error {
			calls.Add(1)
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	done := r.request()
	awaitRefresh(t, started)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r.request() != done {
				t.Error("request did not join existing recovery")
			}
		}()
	}
	wg.Wait()
	// An accidental second worker must not introduce another discovery in flight.
	r.run(ctx, func(context.Context) error { calls.Add(1); return nil })
	if calls.Load() != 1 {
		t.Fatal("multiple discovery calls in flight")
	}
	cancel()
	awaitRefresh(t, workerDone)
	awaitRefresh(t, done)
	awaitRefresh(t, r.request())
}

func TestRefreshBackoffJitterAndCap(t *testing.T) {
	r := newRefreshCoordinator()
	for _, random := range []float64{0, 0.5, 0.99999} {
		r.jitter = func() float64 { return random }
		previous := time.Duration(0)
		for i, ceiling := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
			got := r.retryDelay(i + 1)
			if got < ceiling/2 || got > ceiling || got < previous {
				t.Fatalf("incorrect backoff: failures=%d delay=%s", i+1, got)
			}
			previous = got
		}
	}
}

func TestRefreshCancellationInterruptsBackoff(t *testing.T) {
	r := newRefreshCoordinator()
	r.baseDelay = time.Hour
	r.maxDelay = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempt, workerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(workerDone)
		r.run(ctx, func(context.Context) error { close(attempt); return errors.New("offline") })
	}()
	done := r.request()
	awaitRefresh(t, attempt)
	cancel()
	awaitRefresh(t, workerDone)
	awaitRefresh(t, done)
}

func TestTopologyWaitSharesRecoveryAndRewrites(t *testing.T) {
	for _, kind := range []string{"slots", "shards", "redirect"} {
		t.Run(kind, func(t *testing.T) {
			m := NewManager(&config.Config{RefreshWait: time.Second})
			m.refresh = fastCoordinator()
			ctx, cancel := context.WithCancel(context.Background())
			started, release, workerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			go func() {
				defer close(workerDone)
				m.RunRefresh(ctx, func(ctx context.Context) error {
					calls.Add(1)
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					m.mu.Lock()
					m.nodeMap = map[string]string{"10.96.0.3:11011": "127.0.0.1:16381"}
					m.mu.Unlock()
					return nil
				})
			}()
			t.Cleanup(func() { cancel(); awaitRefresh(t, workerDone) })
			p := &Proxy{manager: m}
			var wg sync.WaitGroup
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					v := slotResponse("10.96.0.3:11011")
					if kind == "shards" {
						v = shardsResponse(shardNode("10.96.0.3", 11011))
					}
					if kind == "redirect" {
						v = &RESPValue{Type: Error, Str: "MOVED 0 10.96.0.3:11011"}
					}
					p.rewriteWithRefresh(v)
					wire := string(v.Serialize())
					if strings.Contains(wire, "TRYAGAIN") || strings.Contains(wire, "10.96.") || !strings.Contains(wire, "127.0.0.1") {
						t.Errorf("response failed after refresh: %s", wire)
					}
				}()
			}
			awaitRefresh(t, started)
			close(release)
			wg.Wait()
			if calls.Load() != 1 {
				t.Fatal("waiters did not share one refresh")
			}
		})
	}
}

func TestTopologyWaitIsBoundedButRecoveryContinues(t *testing.T) {
	m := NewManager(&config.Config{RefreshWait: 10 * time.Millisecond})
	m.refresh = fastCoordinator()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, workerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(workerDone)
		m.RunRefresh(ctx, func(ctx context.Context) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(func() { cancel(); awaitRefresh(t, workerDone) })
	v := slotResponse("10.96.0.3:11011")
	p := &Proxy{manager: m}
	start := time.Now()
	p.rewriteWithRefresh(v)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("response wait was not bounded: %s", elapsed)
	}
	if v.Type != Error || !strings.HasPrefix(v.Str, "TRYAGAIN") || strings.Contains(v.Str, "10.96.") {
		t.Fatalf("unsafe timeout response: %+v", v)
	}
	done := m.RequestRefresh()
	select {
	case <-done:
		t.Fatal("client timeout stopped background recovery")
	default:
	}
	close(release)
	awaitRefresh(t, done)
}

func TestOnlyRecoveryErrorsTriggerDiscovery(t *testing.T) {
	for _, message := range []string{"NOAUTH Authentication required", "WRONGPASS invalid password", "READONLY replica", "MASTERDOWN unavailable", "CLUSTERDOWN unavailable"} {
		if !needsDiscovery(&RESPValue{Type: Error, Str: message}) {
			t.Fatalf("missed %s", message)
		}
	}
	for _, message := range []string{"WRONGTYPE invalid type", "ERR syntax error", "TRYAGAIN transient"} {
		if needsDiscovery(&RESPValue{Type: Error, Str: message}) {
			t.Fatalf("logical error triggered discovery: %s", message)
		}
	}
}

func TestStandaloneRedisErrorsRequestDiscoveryWithoutReplaying(t *testing.T) {
	for _, message := range []string{"READONLY replica", "NOAUTH Authentication required", "WRONGTYPE invalid type"} {
		t.Run(message, func(t *testing.T) {
			m := NewManager(&config.Config{})
			p := &Proxy{manager: m}
			server, upstream := net.Pipe()
			client, downstream := net.Pipe()
			defer server.Close()
			defer upstream.Close()
			defer client.Close()
			defer downstream.Close()
			done := make(chan error, 1)
			go func() { done <- p.proxyServerResponses(server, downstream, false) }()
			go func() { upstream.Write((&RESPValue{Type: Error, Str: message}).Serialize()) }()
			client.SetReadDeadline(time.Now().Add(time.Second))
			v, err := NewRESPReader(client).ReadValue()
			if err != nil || v.Type != Error || v.Str != message {
				t.Fatalf("original Redis error was not forwarded: %v, %+v", err, v)
			}
			select {
			case <-m.refresh.requests:
				if strings.HasPrefix(message, "WRONGTYPE") {
					t.Fatal("logical error requested rediscovery")
				}
			default:
				if !strings.HasPrefix(message, "WRONGTYPE") {
					t.Fatal("backend error did not request rediscovery")
				}
			}
			server.Close()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("response worker did not stop")
			}
		})
	}
}
