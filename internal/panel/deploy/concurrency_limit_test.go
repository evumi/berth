package deploy

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestConcurrencyLimitScalesWithOnlineNodes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		nodes, offline, explicit, want int
	}{
		{1, 0, 0, 4},
		{2, 0, 0, 4},
		{3, 0, 0, 6},
		{5, 0, 0, 10},
		{12, 0, 0, 16},
		{5, 2, 0, 6}, // nodes that are not connected do not count
		{5, 0, 1, 1}, // an explicit value is kept exactly
		{1, 0, 40, 40},
	} {
		t.Run(fmt.Sprintf("%d_nodes_%d_offline_explicit_%d", tc.nodes, tc.offline, tc.explicit), func(t *testing.T) {
			e := newTestEnv(t, tc.nodes, func(c *Config) { c.Concurrency = tc.explicit })
			e.agents.mu.Lock() // the orchestrator's loops read it already
			for i := 1; i <= tc.offline; i++ {
				e.agents.offline[fmt.Sprintf("node%d", i)] = true
			}
			e.agents.mu.Unlock()
			if got := e.o.concurrencyLimit(ctx); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
		})
	}
}

// Eight deployments parked waiting for a linked database must re-acquire concurrency slots
// when the database goes live instead of all eight stampeding past the limit of 4.
func TestParkedDatabaseWaitersReacquireConcurrencySlots(t *testing.T) {
	const limit = 4
	const waiters = 8
	e := newTestEnv(t, 2, func(c *Config) {
		c.Concurrency = limit
		c.PollInterval = 5 * time.Millisecond
		c.CancelPoll = 5 * time.Millisecond
	})
	ctx := context.Background()
	os := e.st.Org(e.org)
	e.service("svc_db", func(s *core.Service) {
		s.Name = "pg"
		s.Slug = "pg"
		s.Port = 5432
		s.Public = false
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:16"}
	})
	appIDs := make([]string, waiters)
	for i := range waiters {
		id := fmt.Sprintf("svc_app_%d", i)
		appIDs[i] = id
		e.service(id, nil)
		if _, err := os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: "svc_db", ServiceID: id}); err != nil {
			t.Fatal(err)
		}
	}

	releaseDB := make(chan struct{})
	var dbReleaseOnce sync.Once
	unlockDB := func() { dbReleaseOnce.Do(func() { close(releaseDB) }) }
	defer unlockDB()

	var inFlight, maxInFlight atomic.Int64
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if p := m.GetPull(); p != nil && strings.HasPrefix(p.GetImage(), "postgres:") {
			select {
			case <-releaseDB:
			case <-time.After(10 * time.Second):
			}
			return nil, nil, false
		}
		if r := m.GetRun(); r != nil && r.GetLabels()["berth.service"] != "svc_db" {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			inFlight.Add(-1)
		}
		return nil, nil, false
	})

	dbDep := e.queue("svc_db", nil)
	appDeps := make([]*core.Deployment, waiters)
	for i, id := range appIDs {
		appDeps[i] = e.queue(id, nil)
	}
	for _, d := range appDeps {
		waitEvent(t, e, d.ID, "Waiting for database pg to be ready")
	}
	// All 8 apps are parked while the database deploys.
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.o.mu.Lock()
		p := e.o.parked
		e.o.mu.Unlock()
		if p == waiters {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("parked = %d, want %d", p, waiters)
		}
		time.Sleep(5 * time.Millisecond)
	}
	unlockDB()
	e.wait(dbDep.ID, core.DeployLive)
	for _, d := range appDeps {
		e.wait(d.ID, core.DeployLive)
	}
	e.settle()
	if got := maxInFlight.Load(); got > limit {
		t.Fatalf("max concurrent app container starts = %d, exceeded concurrency limit %d", got, limit)
	}
	e.o.mu.Lock()
	parked := e.o.parked
	e.o.mu.Unlock()
	if parked != 0 {
		t.Fatalf("leaked parked count = %d", parked)
	}
}
