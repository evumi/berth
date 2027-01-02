package edge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/evumi/berth/internal/core"
)

// wafGate admits a bounded number of requests and lets a bounded number wait, in order.
type wafGate struct {
	limit    func() int64 // read on every admission: the plugin restarts with another budget
	inFlight atomic.Int64
	queued   atomic.Int64
	mu       sync.Mutex
	waiters  []chan struct{}
	full     atomic.Uint64
	timeout  atomic.Uint64
	canceled atomic.Uint64
}

// wakeLocked wakes queued waiters in FIFO order up to the limit via atomic CAS on inFlight. The
// caller holds mu.
func (g *wafGate) wakeLocked() {
	limit := g.limit()
	for len(g.waiters) > 0 {
		cur := g.inFlight.Load()
		if cur >= limit {
			break
		}
		if !g.inFlight.CompareAndSwap(cur, cur+1) {
			continue
		}
		ch := g.waiters[0]
		g.waiters[0] = nil
		g.waiters = g.waiters[1:]
		g.queued.Add(-1)
		close(ch)
	}
	if len(g.waiters) == 0 {
		g.waiters = nil
	}
}

// giveUp is why ctx ended the wait.
func (g *wafGate) giveUp(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		g.canceled.Add(1)
		return core.WAFOutcomeCanceled
	}
	g.timeout.Add(1)
	return core.WAFOutcomeQueueTimeout
}

// acquire takes a place and returns "", or says why there is none. The uncontended common path is
// lock-free via atomic CAS on inFlight; saturated bursts queue in FIFO order (bounded by
// wafQueueMax and ctx).
func (g *wafGate) acquire(ctx context.Context) string {
	if ctx.Err() != nil {
		return g.giveUp(ctx)
	}
	limit := g.limit()
	for g.queued.Load() == 0 {
		cur := g.inFlight.Load()
		if cur >= limit {
			break
		}
		if g.inFlight.CompareAndSwap(cur, cur+1) {
			return ""
		}
	}

	g.mu.Lock()
	g.wakeLocked()
	if len(g.waiters) == 0 {
		limit = g.limit()
		for {
			cur := g.inFlight.Load()
			if cur >= limit {
				break
			}
			if g.inFlight.CompareAndSwap(cur, cur+1) {
				g.mu.Unlock()
				return ""
			}
		}
	}
	if len(g.waiters) >= wafQueueMax {
		g.mu.Unlock()
		g.full.Add(1)
		return core.WAFOutcomeQueueFull
	}
	ch := make(chan struct{})
	g.waiters = append(g.waiters, ch)
	g.queued.Add(1)
	// Dekker handshake: re-check capacity after publishing queued so a concurrent fast-path
	// release cannot leave this waiter stranded.
	g.wakeLocked()
	g.mu.Unlock()

	select {
	case <-ch:
		return ""
	case <-ctx.Done():
	}
	g.mu.Lock()
	select {
	case <-ch:
		// release already transferred ownership of a place to us; pass it on.
		g.releaseLocked()
	default:
		for i, w := range g.waiters {
			if w == ch {
				copy(g.waiters[i:], g.waiters[i+1:])
				g.waiters[len(g.waiters)-1] = nil
				g.waiters = g.waiters[:len(g.waiters)-1]
				g.queued.Add(-1)
				break
			}
		}
		if len(g.waiters) == 0 {
			g.waiters = nil
		}
	}
	g.mu.Unlock()
	return g.giveUp(ctx)
}

func (g *wafGate) release() {
	if g.queued.Load() == 0 {
		for {
			cur := g.inFlight.Load()
			if cur <= 0 {
				return
			}
			if g.inFlight.CompareAndSwap(cur, cur-1) {
				// Dekker re-check: if a waiter enqueued just before our CAS, wake it now.
				if g.queued.Load() > 0 {
					g.wake()
				}
				return
			}
		}
	}
	g.mu.Lock()
	g.releaseLocked()
	g.mu.Unlock()
}

func (g *wafGate) wake() {
	g.mu.Lock()
	g.wakeLocked()
	g.mu.Unlock()
}

func (g *wafGate) releaseLocked() {
	for {
		cur := g.inFlight.Load()
		if cur <= 0 || g.inFlight.CompareAndSwap(cur, cur-1) {
			break
		}
	}
	g.wakeLocked()
}
