package proxy

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

var errStreamIdleTimeout = errors.New("upstream stopped producing model output before completing the stream")

// One reusable timer per active stream. Heartbeats and metadata never renew it;
// thinking, text and tool output do. Close permanently disarms the timer.
type streamIdleGuard struct {
	mu       sync.Mutex
	timer    *time.Timer
	limit    time.Duration
	cancel   func()
	until    time.Time
	closed   bool
	timedOut atomic.Bool
}

func (g *streamIdleGuard) progress() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.until = time.Now().Add(g.limit)
	if g.timer == nil {
		g.timer = time.AfterFunc(g.limit, g.expire)
	} else {
		g.timer.Reset(g.limit)
	}
}

func (g *streamIdleGuard) expire() {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	// A timer callback may already be queued when progress renews it.
	if left := time.Until(g.until); left > 0 {
		g.timer.Reset(left)
		g.mu.Unlock()
		return
	}
	g.closed = true
	g.timedOut.Store(true)
	g.mu.Unlock()
	g.cancel()
}

func (g *streamIdleGuard) close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	if g.timer != nil {
		g.timer.Stop()
	}
	g.mu.Unlock()
}
