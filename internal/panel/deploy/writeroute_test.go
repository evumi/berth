package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// writeEnv is a deployed PostgreSQL whose proxies keep a write route: what their file names and
// what PgBouncer loaded. onRoute, when set, runs first in every proxy_route and may fail it.
type writeEnv struct {
	*tenv
	mu      sync.Mutex
	route   map[string]string // proxy container -> member it sends writes to
	onRoute func(q *agentpb.DatabaseControl) error
	status  func(q *agentpb.DatabaseControl) (*agentpb.DatabaseControlResult, error)
	clock   time.Duration
}

func newWriteEnv(t *testing.T, replicas int) *writeEnv {
	t.Helper()
	w := &writeEnv{route: map[string]string{}}
	e := newTestEnv(t, 3, func(c *Config) { c.ReadRouteInterval = -1 })
	e.stop()
	e.fw = newFakeForwarder("node1", "node2", "node3")
	e.start(func(c *Config) {
		c.ReadRouteInterval = -1
		c.Now = func() time.Time {
			w.mu.Lock()
			defer w.mu.Unlock()
			return time.Now().Add(w.clock)
		}
	})
	w.tenv = e
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		reply := func(r *agentpb.DatabaseControlResult) (*agentpb.CommandResult, error, bool) {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: r}}, nil, true
		}
		if run := m.GetRun(); run != nil {
			w.mu.Lock()
			w.route["ctr-"+run.GetInstanceId()] = run.GetEnv()[databases.EnvPrimaryHost]
			w.mu.Unlock()
			return nil, nil, false
		}
		q := m.GetDatabaseControl()
		w.mu.Lock()
		onRoute, status := w.onRoute, w.status
		w.mu.Unlock()
		switch q.GetOp() {
		case "status":
			if status == nil {
				return nil, nil, false
			}
			r, err := status(q)
			if err != nil {
				return nil, err, true
			}
			return reply(r)
		case "proxy_route":
			if onRoute != nil {
				if err := onRoute(q); err != nil {
					return &agentpb.CommandResult{RequestId: m.RequestId, Error: err.Error()}, nil, true
				}
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			res := &agentpb.DatabaseControlResult{Ready: true}
			if w.route[q.GetContainerId()] != q.GetTarget() {
				w.route[q.GetContainerId()], res.Position = q.GetTarget(), "changed"
			}
			return reply(res)
		case "proxy_primary":
			w.mu.Lock()
			w.route[q.GetContainerId()] = q.GetTarget()
			w.mu.Unlock()
		}
		return nil, nil, false
	})
	pgCluster(e, "svc_pg", replicas)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	return w
}

func (w *writeEnv) set(f func()) { w.mu.Lock(); defer w.mu.Unlock(); f() }

func (w *writeEnv) advance(d time.Duration) { w.set(func() { w.clock += d }) }

func (w *writeEnv) proxies() []core.Instance { return w.live("svc_pg")[databases.ProxyMember] }

func (w *writeEnv) routeOf(p core.Instance) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.route[p.ContainerID]
}

// lose is a container restart that rebuilt the file system: same ID, the route of its creation.
func (w *writeEnv) lose(p core.Instance, event bool) {
	w.set(func() { w.route[p.ContainerID] = "pg--m0" })
	if event {
		w.o.OnEvent(p.NodeID, &agentpb.ContainerEvent{Action: "start", InstanceId: p.ID, ContainerId: p.ContainerID})
	}
}

func (w *writeEnv) sent(op string) []*agentpb.DatabaseControl {
	var out []*agentpb.DatabaseControl
	for _, s := range w.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == op {
			out = append(out, q)
		}
	}
	return out
}

// moveTo records member to as the primary, as a promotion does; the old one is gone when drop.
func (w *writeEnv) moveTo(to int, drop bool) {
	w.t.Helper()
	ctx, os := context.Background(), w.st.Org(w.org)
	for _, m := range w.members("svc_pg") {
		if m.Role == core.DBPrimary && m.Ordinal != to {
			if drop {
				if err := os.DeleteDBMember(ctx, "svc_pg", w.env, m.Ordinal); err != nil {
					w.t.Fatal(err)
				}
				continue
			}
			m.Role = core.DBReplica
		} else if m.Ordinal == to {
			m.Role = core.DBPrimary
		}
		if err := os.PutDBMember(ctx, &m); err != nil {
			w.t.Fatal(err)
		}
	}
	w.agents.mu.Lock()
	for o, is := range w.live("svc_pg") {
		for _, i := range is {
			w.agents.primaries[i.ContainerID] = o == to
		}
	}
	w.agents.mu.Unlock()
}

func (w *writeEnv) timeline() string {
	live, err := w.st.Org(w.org).LiveDeployment(context.Background(), "svc_pg", w.env)
	if err != nil {
		w.t.Fatal(err)
	}
	return w.events(live.ID)
}

// The incident: member 0 was replaced by member 1, the proxy container restarted with its ID,
// and its write route named member 0 again while everything else was right.
func TestWriteRouteFollowsTheRecordAfterAProxyRestart(t *testing.T) {
	for name, event := range map[string]bool{"start event": true, "event missed": false} {
		t.Run(name, func(t *testing.T) {
			w := newWriteEnv(t, 2)
			w.moveTo(1, true)
			w.o.readRoutePass(context.Background())
			p := w.proxies()[0]
			if got := w.routeOf(p); got != "pg--m1" {
				t.Fatalf("before the restart: %s", got)
			}
			w.lose(p, event)
			if !event {
				w.advance(writeRouteCheck)
			}
			w.o.readRoutePass(context.Background())
			if got := w.routeOf(p); got != "pg--m1" {
				t.Fatalf("the proxy still sends writes to %s", got)
			}
			if !strings.Contains(w.timeline(), "Berth corrected it") {
				t.Error("the repair is not on the timeline")
			}
		})
	}
}

func TestWriteRouteOfASingleMember(t *testing.T) {
	w := newWriteEnv(t, 1)
	w.agents.reset()
	w.o.readRoutePass(context.Background())
	if n := len(w.sent("proxy_route")); n != len(w.proxies()) || n == 0 {
		t.Fatalf("%d proxy_route", n)
	}
}

// An unchanged route costs nothing for a minute, then a check without clients, and a full
// verification every ten minutes.
func TestWriteRouteUnchangedIsCheap(t *testing.T) {
	w := newWriteEnv(t, 1)
	w.o.readRoutePass(context.Background())
	w.agents.reset()
	proxies, quick, full := len(w.proxies()), 0, 0
	for range 80 { // 20 minutes
		w.advance(15 * time.Second)
		w.o.readRoutePass(context.Background())
	}
	for _, q := range w.sent("proxy_route") {
		if q.GetPosition() == "quick" {
			quick++
		} else {
			full++
		}
	}
	if full < proxies || full > 2*proxies || quick+full > 20*proxies {
		t.Fatalf("%d quick and %d full checks of %d proxies in 20 minutes", quick, full, proxies)
	}
	if strings.Contains(w.timeline(), "Berth corrected it") {
		t.Error("an unchanged route was reported repaired")
	}
}

// A failure is retried with a growing delay, noted once, and its end noted too.
func TestWriteRouteRetriesWithBackoff(t *testing.T) {
	w := newWriteEnv(t, 1)
	w.set(func() {
		w.onRoute = func(*agentpb.DatabaseControl) error { return errors.New("reload PgBouncer: timed out") }
	})
	w.agents.reset()
	for range 80 {
		w.o.readRoutePass(context.Background())
		w.advance(15 * time.Second)
	}
	n := len(w.sent("proxy_route"))
	if perProxy := n / len(w.proxies()); perProxy < 4 || perProxy > 10 {
		t.Fatalf("%d attempts in 20 minutes", perProxy)
	}
	if c := strings.Count(w.timeline(), "does not reach the primary"); c != len(w.proxies()) {
		t.Fatalf("the failure was noted %d times", c)
	}
	w.set(func() { w.onRoute = nil })
	w.advance(databases.ReadRefresh)
	w.o.readRoutePass(context.Background())
	if !strings.Contains(w.timeline(), "reaches the primary pg--m0 again") {
		t.Error("the recovery is not on the timeline")
	}
}

// Nothing is sent while the primary is in doubt: the proxies keep what they have.
func TestWriteRouteNeverGuesses(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		set  func(w *writeEnv)
	}{
		{"no recorded primary", func(w *writeEnv) {
			for _, m := range w.members("svc_pg") {
				m.Role = core.DBReplica
				_ = w.st.Org(w.org).PutDBMember(ctx, &m)
			}
		}},
		{"promotion pending", func(w *writeEnv) {
			for _, m := range w.members("svc_pg") {
				if m.Role != core.DBPrimary {
					m.PromotionPending = true
					_ = w.st.Org(w.org).PutDBMember(ctx, &m)
				}
			}
		}},
		{"the member is a replica", func(w *writeEnv) {
			w.set(func() {
				w.status = func(*agentpb.DatabaseControl) (*agentpb.DatabaseControlResult, error) {
					return &agentpb.DatabaseControlResult{Role: "replica", Ready: true}, nil
				}
			})
		}},
		{"the member does not answer", func(w *writeEnv) {
			w.set(func() {
				w.status = func(*agentpb.DatabaseControl) (*agentpb.DatabaseControlResult, error) {
					return nil, errors.New("timed out")
				}
			})
		}},
		{"its node is offline", func(w *writeEnv) {
			for _, m := range w.members("svc_pg") {
				if m.Role == core.DBPrimary {
					w.agents.mu.Lock()
					w.agents.offline[m.NodeID] = true
					w.agents.mu.Unlock()
				}
			}
		}},
		{"a deployment holds the service", func(w *writeEnv) {
			w.o.mu.Lock()
			w.o.held["svc_pg|"]++
			w.o.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWriteEnv(t, 2)
			tc.set(w)
			w.agents.reset()
			w.o.readRoutePass(ctx)
			if a, b := w.sent("proxy_route"), w.sent("proxy_primary"); len(a)+len(b) != 0 {
				t.Fatalf("sent %v %v", a, b)
			}
		})
	}
}

// The primary comes up after its proxy: its start is what the waiting proxies are retried on.
func TestWriteRouteRetriedWhenTheMemberStarts(t *testing.T) {
	w := newWriteEnv(t, 1)
	w.set(func() { w.onRoute = func(*agentpb.DatabaseControl) error { return errors.New("no connection") } })
	for range 6 {
		w.o.readRoutePass(context.Background())
		w.advance(5 * time.Minute)
	}
	w.o.readRoutePass(context.Background())
	w.set(func() { w.onRoute = nil })
	w.agents.reset()
	w.o.readRoutePass(context.Background())
	if len(w.sent("proxy_route")) != 0 {
		t.Fatal("retried before its delay")
	}
	m := w.live("svc_pg")[0][0]
	w.o.OnEvent(m.NodeID, &agentpb.ContainerEvent{Action: "start", InstanceId: m.ID, ContainerId: m.ContainerID})
	w.o.readRoutePass(context.Background())
	if len(w.sent("proxy_route")) != len(w.proxies()) {
		t.Fatal("not retried when the primary started")
	}
}

// The slot is held while a proxy is pointed, so a switchover waits, and the pass that follows
// uses the new record. A restart during the operation makes its answer worthless.
func TestWriteRouteIsOrderedWithSwitchovers(t *testing.T) {
	w := newWriteEnv(t, 2)
	ctx := context.Background()
	p := w.proxies()[0]
	var once sync.Once
	claimed := false
	w.set(func() {
		w.onRoute = func(q *agentpb.DatabaseControl) error {
			if q.GetContainerId() == p.ContainerID {
				once.Do(func() {
					_, release, _ := w.o.claimRecovery(ctx, p)
					if release != nil {
						claimed = true
						release()
					}
					w.o.OnEvent(p.NodeID, &agentpb.ContainerEvent{Action: "start", InstanceId: p.ID, ContainerId: p.ContainerID})
				})
			}
			return nil
		}
	})
	w.o.readRoutePass(ctx)
	if claimed {
		t.Fatal("another holder got the slot while the route was sent")
	}
	w.agents.reset()
	w.o.readRoutePass(ctx)
	if n := len(w.sent("proxy_route")); n != 1 {
		t.Fatalf("%d proxy_route after a start during the last one, want 1", n)
	}
	w.moveTo(1, false)
	w.agents.reset()
	w.o.readRoutePass(ctx)
	for _, q := range w.sent("proxy_route") {
		if q.GetTarget() != "pg--m1" {
			t.Fatalf("sent %s after the switchover", q.GetTarget())
		}
	}
	if len(w.sent("proxy_route")) != len(w.proxies()) {
		t.Fatal("a changed record was not sent at once")
	}
}

// An agent without proxy_route gets proxy_primary once per start of its proxy.
func TestWriteRouteOfAnOlderAgent(t *testing.T) {
	w := newWriteEnv(t, 2)
	w.fw.mu.Lock()
	w.fw.noWrite = map[string]bool{"node1": true, "node2": true, "node3": true}
	w.fw.mu.Unlock()
	w.moveTo(1, true)
	w.agents.reset()
	for range 20 {
		w.o.readRoutePass(context.Background())
		w.advance(time.Minute)
	}
	if n := len(w.sent("proxy_primary")); n != len(w.proxies()) || len(w.sent("proxy_route")) != 0 {
		t.Fatalf("%d proxy_primary for %d proxies", n, len(w.proxies()))
	}
	p := w.proxies()[0]
	w.lose(p, true)
	w.o.readRoutePass(context.Background())
	if got := w.routeOf(p); got != "pg--m1" {
		t.Fatalf("after a restart the proxy sends writes to %s", got)
	}
	// The node was away, so no event came.
	w.lose(p, false)
	w.o.writeRouteNodeBack(p.NodeID)
	w.o.readRoutePass(context.Background())
	if got := w.routeOf(p); got != "pg--m1" {
		t.Fatalf("after a reconnect the proxy sends writes to %s", got)
	}
}

// A returned node's proxies get the primary recorded once the slot is free, not the one of when
// the fence began, and nothing while someone else holds the slot.
func TestRepointReturnedReadsTheRecordAgain(t *testing.T) {
	w := newWriteEnv(t, 2)
	ctx := context.Background()
	p := w.proxies()[0]
	live, err := w.st.System().AllLiveInstances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ks := replicatedClusters(ctx, w.o, live, "postgres", func(core.Instance) bool { return true })
	if len(ks) != 1 {
		t.Fatalf("%d clusters", len(ks))
	}
	_, release, _ := w.o.claimRecovery(ctx, p)
	if release == nil {
		t.Fatal("the slot is not free")
	}
	w.agents.reset()
	done := make(chan error, 1)
	go func() { done <- w.o.repointReturned(ctx, ks[0], p.NodeID, live) }()
	time.Sleep(50 * time.Millisecond)
	if n := len(w.sent("proxy_primary")); n != 0 {
		t.Fatalf("%d proxy_primary while the slot was held", n)
	}
	w.moveTo(1, false)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := w.sent("proxy_primary"); len(got) != 1 || got[0].GetTarget() != "pg--m1" {
		t.Fatalf("sent %v", got)
	}
	// A deployment's hold: left to the pass.
	w.o.mu.Lock()
	w.o.held["svc_pg|"]++
	w.o.mu.Unlock()
	w.agents.reset()
	if err := w.o.repointReturned(ctx, ks[0], p.NodeID, live); err != nil || len(w.sent("proxy_primary")) != 0 {
		t.Fatalf("%v, sent %v", err, w.sent("proxy_primary"))
	}
}

func TestProxyRouteWaitFitsAPromotion(t *testing.T) {
	if d := writeRouteLimit + promotionStatusTimeout; d >= promotionSlotWait {
		t.Fatalf("a route check may hold the slot for %s, a promotion waits %s", d, promotionSlotWait)
	}
	if left := writeRouteLimit - pausedAskWait; left < proxyRouteWait {
		t.Fatalf("a question that hangs leaves %s for the check, which needs %s", left, proxyRouteWait)
	}
}

// Checks of many databases at once must not keep other services' deployments queued.
func TestWriteRouteTakesNoWorkerSlot(t *testing.T) {
	w := newWriteEnv(t, 1)
	used := -1
	w.set(func() {
		w.onRoute = func(*agentpb.DatabaseControl) error {
			w.o.mu.Lock()
			used = len(w.o.active) - w.o.parked
			w.o.mu.Unlock()
			return nil
		}
	})
	w.o.readRoutePass(context.Background())
	w.o.mu.Lock()
	defer w.o.mu.Unlock()
	if used != 0 || w.o.parked != 0 || len(w.o.active) != 0 {
		t.Fatalf("a check used %d worker slots; after it %d parked, %d active", used, w.o.parked, len(w.o.active))
	}
}
