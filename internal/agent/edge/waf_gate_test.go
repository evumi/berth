package edge

import (
	"context"
	"math/rand/v2"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestWAFClientsTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &wafGate{limit: func() int64 { return 1 }}
		flood, visitor := wafClient(netip.MustParseAddr("203.0.113.1")), wafClient(netip.MustParseAddr("198.51.100.7"))
		if g.acquire(t.Context(), flood) != "" {
			t.Fatal("no place")
		}
		var order []string
		var mu sync.Mutex
		var full atomic.Int64
		wait := func(name string, c netip.Prefix) {
			go func() {
				if out := g.acquire(t.Context(), c); out != "" {
					if out != core.WAFOutcomeQueueFull || name != "flood" {
						t.Errorf("%s: %s", name, out)
					}
					full.Add(1)
					return
				}
				mu.Lock()
				order = append(order, name)
				mu.Unlock()
				g.release()
			}()
			synctest.Wait()
		}
		for range wafQueueMax + 5 {
			wait("flood", flood)
		}
		if full.Load() != 5 {
			t.Fatalf("%d refused, want 5", full.Load())
		}
		wait("visitor", visitor) // takes the place of the newest of the flood
		if full.Load() != 6 || g.queued.Load() != wafQueueMax {
			t.Fatalf("refused %d, queued %d", full.Load(), g.queued.Load())
		}
		g.release()
		synctest.Wait()
		if len(order) != wafQueueMax || order[1] != "visitor" {
			t.Errorf("%d served, the visitor is not second: %v", len(order), order[:min(len(order), 4)])
		}
		if g.inFlight.Load() != 0 || g.queued.Load() != 0 || g.lines != nil {
			t.Errorf("left over: %d in flight, %d queued, %d lines", g.inFlight.Load(), g.queued.Load(), len(g.lines))
		}
	})
}

func TestWAFClientIsANetworkWithIPv6(t *testing.T) {
	a := func(s string) netip.Prefix { return wafClient(netip.MustParseAddr(s)) }
	if a("2001:db8::1") != a("2001:db8::ffff:1") || a("2001:db8::1") == a("2001:db8:0:1::1") || a("192.0.2.1") == a("192.0.2.2") || a("::ffff:192.0.2.1") != a("192.0.2.1") {
		t.Error("wrong client")
	}
	if wafClient(netip.Addr{}).IsValid() {
		t.Error("no address is no network")
	}
}

// Places and waiters add up whatever gives up, is evicted or is served at the same time.
func TestWAFGateUnderLoad(t *testing.T) {
	g := &wafGate{limit: func() int64 { return 3 }}
	var inside, served atomic.Int64
	var wg sync.WaitGroup
	for range 600 {
		wg.Go(func() {
			for range 40 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.IntN(2000))*time.Microsecond)
				if g.acquire(ctx, wafClient(netip.AddrFrom4([4]byte{192, 0, 2, byte(rand.IntN(9))}))) == "" {
					if inside.Add(1) > 3 {
						t.Error("more inside than places")
					}
					served.Add(1)
					inside.Add(-1)
					g.release()
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if g.inFlight.Load() != 0 || g.queued.Load() != 0 || len(g.lines) != 0 || served.Load() == 0 {
		t.Errorf("left over: %d in flight, %d queued, %d lines, %d served", g.inFlight.Load(), g.queued.Load(), len(g.lines), served.Load())
	}
}
