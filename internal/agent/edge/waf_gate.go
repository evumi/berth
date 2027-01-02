package edge

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/evumi/berth/internal/core"
)

// wafGate admits a bounded number of requests and lets a bounded number wait. Clients take turns:
// with one queue for all, a single address that sent hundreds of requests at once filled it, and
// three of four ordinary visitors ran out of time behind them.
type wafGate struct {
	limit    func() int64 // read on every admission: the plugin restarts with another budget
	inFlight atomic.Int64
	queued   atomic.Int64
	mu       sync.Mutex
	lines    []*wafLine // one per waiting client; the first is next
	full     atomic.Uint64
	timeout  atomic.Uint64
	canceled atomic.Uint64
}

// wafLine is what waits for one client, in order. A waiter is told true when it has a place and
// false when it gave way to another client.
type wafLine struct {
	client  netip.Prefix
	waiters []chan bool
}

// wafClient is whose turn a request takes: an address, or the /64 a visitor has with IPv6.
// Addresses nobody knows share one.
func wafClient(a netip.Addr) netip.Prefix {
	a = a.Unmap()
	bits := 32
	if a.Is6() {
		bits = 64
	}
	p, _ := a.Prefix(bits)
	return p
}

// makeRoomLocked drops the newest waiter of the longest line, if that line is longer than the
// one of client would be. It reports whether there is room now.
func (g *wafGate) makeRoomLocked(client netip.Prefix) bool {
	own, longest := 0, 0
	for i, l := range g.lines {
		if l.client == client {
			own = len(l.waiters)
		}
		if len(l.waiters) > len(g.lines[longest].waiters) {
			longest = i
		}
	}
	l := g.lines[longest]
	last := len(l.waiters) - 1
	if last <= own {
		return false
	}
	l.waiters[last] <- false
	l.waiters = l.waiters[:last]
	g.queued.Add(-1)
	return true
}

// wakeLocked gives free places to waiting clients in turn, via atomic CAS on inFlight. The
// caller holds mu.
func (g *wafGate) wakeLocked() {
	limit := g.limit()
	for len(g.lines) > 0 {
		cur := g.inFlight.Load()
		if cur >= limit {
			break
		}
		if !g.inFlight.CompareAndSwap(cur, cur+1) {
			continue
		}
		l := g.lines[0]
		l.waiters[0] <- true
		l.waiters = l.waiters[1:]
		g.lines = g.lines[1:]
		if len(l.waiters) > 0 {
			g.lines = append(g.lines, l)
		}
		g.queued.Add(-1)
	}
	if len(g.lines) == 0 {
		g.lines = nil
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
// lock-free via atomic CAS on inFlight; saturated bursts queue, each client in order and clients in
// turn (bounded by wafQueueMax and ctx).
func (g *wafGate) acquire(ctx context.Context, client netip.Prefix) string {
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
	if len(g.lines) == 0 {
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
	if g.queued.Load() >= wafQueueMax && !g.makeRoomLocked(client) {
		g.mu.Unlock()
		g.full.Add(1)
		return core.WAFOutcomeQueueFull
	}
	ch := make(chan bool, 1)
	i := slices.IndexFunc(g.lines, func(l *wafLine) bool { return l.client == client })
	if i < 0 {
		i = len(g.lines)
		g.lines = append(g.lines, &wafLine{client: client})
	}
	g.lines[i].waiters = append(g.lines[i].waiters, ch)
	g.queued.Add(1)
	// Dekker handshake: re-check capacity after publishing queued so a concurrent fast-path
	// release cannot leave this waiter stranded.
	g.wakeLocked()
	g.mu.Unlock()

	select {
	case ok := <-ch:
		return g.told(ok)
	case <-ctx.Done():
	}
	g.mu.Lock()
	select {
	case ok := <-ch:
		if !ok {
			g.mu.Unlock()
			return g.told(false)
		}
		// release already transferred ownership of a place to us; pass it on.
		g.releaseLocked()
	default:
		if i := slices.IndexFunc(g.lines, func(l *wafLine) bool { return l.client == client }); i >= 0 {
			l := g.lines[i]
			if k := slices.Index(l.waiters, ch); k >= 0 {
				l.waiters = slices.Delete(l.waiters, k, k+1)
				g.queued.Add(-1)
			}
			if len(l.waiters) == 0 {
				g.lines = slices.Delete(g.lines, i, i+1)
			}
		}
	}
	g.mu.Unlock()
	return g.giveUp(ctx)
}

// told is what acquire returns for what a waiter was told.
func (g *wafGate) told(ok bool) string {
	if ok {
		return ""
	}
	g.full.Add(1)
	return core.WAFOutcomeQueueFull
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
