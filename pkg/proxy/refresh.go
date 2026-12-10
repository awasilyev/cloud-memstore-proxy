package proxy

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

type refreshCoordinator struct {
	mu          sync.Mutex
	requests    chan struct{}
	done        chan struct{}
	stopped     bool
	running     bool
	minInterval time.Duration
	// cooldown spaces recovery cycles after a success, so a stream of errors from
	// routine events cannot turn into steady discovery API traffic.
	cooldown  time.Duration
	baseDelay time.Duration
	maxDelay  time.Duration
	jitter    func() float64
}

func newRefreshCoordinator() *refreshCoordinator {
	return &refreshCoordinator{
		requests:    make(chan struct{}, 1),
		minInterval: time.Second,
		cooldown:    5 * time.Second,
		baseDelay:   time.Second,
		maxDelay:    30 * time.Second,
		jitter:      rand.Float64,
	}
}

func (r *refreshCoordinator) request() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		done := make(chan struct{})
		close(done)
		return done
	}
	if r.done == nil {
		r.done = make(chan struct{})
		r.requests <- struct{}{}
	}
	return r.done
}

func (r *refreshCoordinator) complete() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done != nil {
		close(r.done)
		r.done = nil
	}
}

// Equal jitter keeps retries in [delay/2, delay], with exponential growth capped at maxDelay.
func (r *refreshCoordinator) retryDelay(failures int) time.Duration {
	delay := r.baseDelay
	for i := 1; i < failures && delay < r.maxDelay; i++ {
		if delay > r.maxDelay/2 {
			delay = r.maxDelay
		} else {
			delay *= 2
		}
	}
	if delay > r.maxDelay {
		delay = r.maxDelay
	}
	return time.Duration(float64(delay) * (0.5 + 0.5*r.jitter()))
}

func waitRefresh(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *refreshCoordinator) run(ctx context.Context, discover func(context.Context) error) {
	r.mu.Lock()
	if r.running || r.stopped {
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.stopped = true
		r.running = false
		if r.done != nil {
			close(r.done)
			r.done = nil
		}
	}()
	var lastAttempt, lastSuccess time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.requests:
		}
		failures := 0
		for {
			// Also bound repeated successful-but-stale responses during a traffic burst.
			delay := max(r.minInterval-time.Since(lastAttempt), r.cooldown-time.Since(lastSuccess))
			if !waitRefresh(ctx, delay) {
				return
			}
			lastAttempt = time.Now()
			if err := discover(ctx); err == nil {
				lastSuccess = time.Now()
				r.complete()
				break
			}
			failures++
			if !waitRefresh(ctx, r.retryDelay(failures)) {
				return
			}
		}
	}
}
