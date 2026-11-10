package deploy

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/agentpb"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestFailoverResumeAndDeduplication(t *testing.T) {
	e := newTestEnv(t, 2, func(c *Config) { c.OfflineGrace = 10 * time.Millisecond })
	s := e.service("svc_web", nil)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	ctx := context.Background()
	mustOffline(t, e, source, d.CreatedAt.Add(time.Millisecond))
	if err := e.o.ResumeFailovers(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 20)
		if len(ds) > 1 {
			if err := e.o.failoverNow(ctx, source); err != nil && !errors.Is(err, errFailoverPending) {
				t.Fatal(err)
			}
			ds, _ = e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 20)
			if len(ds) != 2 {
				t.Fatalf("duplicated failover: %d", len(ds))
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("persisted LastSeen did not resume failover")
}

// After a panel outage longer than the grace, a node the old process left "online" is still
// failed over, but only a full grace after the restart: agents need time to reconnect.
func TestResumeFailoverWaitsGraceFromStartAndCoversStaleOnline(t *testing.T) {
	e := newTestEnv(t, 2, func(c *Config) { c.OfflineGrace = 300 * time.Millisecond })
	s := e.service("svc_web", nil)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	ctx := context.Background()
	// Seen an hour ago, still "online" in the store, not connected.
	if err := e.st.System().SetNodeStatus(ctx, source, core.NodeOnline, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	e.agents.mu.Lock()
	e.agents.offline[source] = true
	e.agents.mu.Unlock()
	start := time.Now()
	if err := e.o.ResumeFailovers(ctx); err != nil {
		t.Fatal(err)
	}
	// agentsrv's MarkAllOffline, which runs concurrently at startup.
	mustOffline(t, e, source, time.Now().Add(-time.Hour))
	time.Sleep(100 * time.Millisecond)
	if ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 20); len(ds) != 1 && time.Since(start) < 300*time.Millisecond {
		t.Fatal("failover ran before the grace after startup")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 20); len(ds) > 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a node left online by the previous process was never failed over")
}

// A replacement that keeps failing is not queued again on every retry.
func TestFailoverStopsAfterRepeatedFailedReplacements(t *testing.T) {
	e := newTestEnv(t, 2)
	s := e.service("svc_web", nil)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	lost := time.Now()
	mustOffline(t, e, source, lost)
	ctx := context.Background()
	os := e.st.Org(e.org)
	for i := 0; i < maxFailoverReplacements; i++ {
		f := &core.Deployment{ID: newID("dep_"), ProjectID: e.proj, ServiceID: s.ID, EnvironmentID: e.env,
			Status: core.DeployFailed, Trigger: "config", CreatedAt: lost.Add(time.Duration(i+1) * time.Second)}
		if err := os.CreateDeployment(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.o.failoverNow(ctx, source); err != nil {
		t.Fatalf("failover should give up on the service, got %v", err)
	}
	if ds, _ := os.Deployments(ctx, s.ID, e.env, 20); len(ds) != 1+maxFailoverReplacements {
		t.Fatalf("%d deployments: a failing replacement was queued again", len(ds))
	}
}

func mustOffline(t *testing.T, e *tenv, id string, at time.Time) {
	t.Helper()
	if err := e.st.System().SetNodeStatus(context.Background(), id, core.NodeOffline, at); err != nil {
		t.Fatal(err)
	}
	e.agents.mu.Lock()
	e.agents.offline[id] = true
	e.agents.mu.Unlock()
}

func TestFailoverNeverMovesPinnedVolumeData(t *testing.T) {
	e := newTestEnv(t, 2)
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	mustOffline(t, e, source, time.Now())
	if err := e.o.failoverNow(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	ds, _ := e.st.Org(e.org).Deployments(context.Background(), s.ID, e.env, 10)
	if len(ds) != 1 {
		t.Fatal("volume workload was queued on sudden loss")
	}
}

type blockingFailoverStore struct {
	store.Store
	entered chan struct{}
	release chan struct{}
	hits    atomic.Int32
}
type blockingFailoverSystem struct {
	store.SystemStore
	parent *blockingFailoverStore
}

func (s *blockingFailoverStore) System() store.SystemStore {
	return &blockingFailoverSystem{SystemStore: s.Store.System(), parent: s}
}
func (s *blockingFailoverSystem) AllLiveInstances(ctx context.Context) ([]core.Instance, error) {
	deadline, timed := ctx.Deadline()
	if timed && time.Until(deadline) <= time.Minute && s.parent.hits.Add(1) == 1 {
		close(s.parent.entered)
		select {
		case <-s.parent.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.SystemStore.AllLiveInstances(ctx)
}

func TestFailoverReconnectCancelsRunningAttemptWithoutRearm(t *testing.T) {
	e := newTestEnv(t, 2)
	e.stop()
	s := &blockingFailoverStore{Store: e.st, entered: make(chan struct{}), release: make(chan struct{})}
	e.st = s
	e.start(func(c *Config) { c.OfflineGrace = time.Millisecond })
	mustOffline(t, e, "node2", time.Now())
	e.o.NodeDisconnected("node2")
	select {
	case <-s.entered:
	case <-time.After(time.Second):
		t.Fatal("timer did not enter failover")
	}
	e.o.cancelFailover("node2")
	close(s.release)
	time.Sleep(30 * time.Millisecond)
	e.o.mu.Lock()
	pending := e.o.offline["node2"] != nil || e.o.failovers["node2"] != nil
	e.o.mu.Unlock()
	if pending {
		t.Fatal("cancelled running attempt rearmed itself")
	}
}

func TestFailoverRetryDelay(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want time.Duration
	}{{1, 30 * time.Second}, {2, time.Minute}, {6, 5 * time.Minute}} {
		if got := failoverRetryDelay(tc.n); got != tc.want {
			t.Fatalf("%d: %s", tc.n, got)
		}
	}
}

func TestFailoverRetriesReplacementFailureAndDeduplicates(t *testing.T) {
	e := newTestEnv(t, 2)
	s := e.service("svc_retry", nil)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	mustOffline(t, e, source, d.CreatedAt.Add(time.Millisecond))
	var pulls atomic.Int32
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if node != source && m.GetPull() != nil && pulls.Add(1) == 1 {
			return nil, errors.New("temporary pull failure"), true
		}
		return nil, nil, false
	})
	e.o.armFailover(source, 0, 0)
	ctx := context.Background()
	var first string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 10)
		for _, dep := range ds {
			if dep.ID != d.ID && dep.Status == core.DeployFailed {
				first = dep.ID
			}
		}
		if first != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if first == "" {
		t.Fatal("first replacement did not fail")
	}
	e.o.mu.Lock()
	timer := e.o.offline[source]
	e.o.mu.Unlock()
	if timer == nil {
		t.Fatal("successful queue discarded follow-through retry")
	}
	timer.Stop()
	e.o.failover(source, timer, 0)
	var retry string
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 10)
		for _, dep := range ds {
			if dep.ID != d.ID && dep.ID != first {
				retry = dep.ID
			}
		}
		if retry != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if retry == "" {
		t.Fatal("failed replacement was not retried")
	}
	if err := e.o.failoverNow(ctx, source); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	e.wait(retry, core.DeployLive)
	if err := e.o.failoverNow(ctx, source); err != nil {
		t.Fatal(err)
	}
	ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 10)
	if len(ds) != 3 {
		t.Fatalf("duplicate pending/live recovery: %d deployments", len(ds))
	}
}

// A restored panel cannot tell a node that is slow to find it from one that is down. Until the
// hold ends such a node is not failed over: it still runs its services, and a failover would
// start second copies and promote replicas next to running primaries.
func TestResumeFailoverHonoursTheRestoreHold(t *testing.T) {
	for name, hold := range map[string]time.Duration{"held": time.Hour, "hold already over": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 2, func(c *Config) {
				c.OfflineGrace = 50 * time.Millisecond
				c.FailoverHoldUntil = time.Now().Add(hold)
			})
			s := e.service("svc_web", nil)
			d := e.queue(s.ID, nil)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			source := e.instances(d.ID)[0].NodeID
			ctx := context.Background()
			mustOffline(t, e, source, d.CreatedAt.Add(time.Millisecond))
			if err := e.o.ResumeFailovers(ctx); err != nil {
				t.Fatal(err)
			}
			moved := func() bool {
				ds, _ := e.st.Org(e.org).Deployments(ctx, s.ID, e.env, 20)
				return len(ds) > 1
			}
			if hold > 0 {
				time.Sleep(400 * time.Millisecond)
				if moved() {
					t.Fatal("a node was failed over during the restore hold")
				}
				return
			}
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if moved() {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatal("after the hold the ordinary grace must apply")
		})
	}
}
