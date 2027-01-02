package agentsrv

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

type pruneStore struct {
	store.Store
	sys *pruneSystem
}

func (p pruneStore) System() store.SystemStore { return p.sys }

type pruneSystem struct {
	store.SystemStore
	metrics, edge atomic.Int32
}

func (p *pruneSystem) PruneMetrics(context.Context, time.Time) error {
	p.metrics.Add(1)
	return nil
}

func (p *pruneSystem) PruneEdgeTraffic(context.Context, time.Time) error {
	p.edge.Add(1)
	return nil
}

func (p *pruneSystem) PruneBrowserCheckCounts(context.Context, time.Time) error { return nil }

func TestPruneLoopRunsSoonAfterStartThenPeriodically(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sys := &pruneSystem{}
		srv := &Server{st: pruneStore{sys: sys}, log: slog.New(slog.DiscardHandler), now: time.Now}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { srv.pruneLoop(ctx, pruneDelay, pruneEvery); close(done) }()

		check := func(after time.Duration, want int32) {
			t.Helper()
			time.Sleep(after)
			synctest.Wait()
			if m, e := sys.metrics.Load(), sys.edge.Load(); m != want || e != want {
				t.Fatalf("prunes = %d metrics, %d edge; want %d", m, e, want)
			}
		}
		check(pruneDelay-time.Second, 0)
		check(2*time.Second, 1)
		check(pruneEvery, 2)
		cancel()
		<-done
	})
}
