package eastwest

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// countingStore counts the computations (one AllLiveInstances call each).
type countingStore struct {
	store.Store
	loads atomic.Int64
	delay time.Duration
}

type countingSystem struct {
	store.SystemStore
	s *countingStore
}

func (c *countingStore) System() store.SystemStore { return countingSystem{c.Store.System(), c} }
func (c countingSystem) AllLiveInstances(ctx context.Context) ([]core.Instance, error) {
	c.s.loads.Add(1)
	time.Sleep(c.s.delay)
	return c.SystemStore.AllLiveInstances(ctx)
}

// blockingSender holds every push to the nodes in block until released.
type blockingSender struct {
	*fakeSender
	block   map[string]chan struct{}
	started chan string
}

func (b *blockingSender) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if ch, ok := b.block[node]; ok && cmd.GetEnvProxies() != nil {
		b.started <- node
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.fakeSender.Send(ctx, node, cmd)
}

// seedTwoProjects stores two organizations whose production environments have a service named
// "db" each, plus a second environment of the first organization; every service runs on nB and
// its client "app" on nA.
func seedTwoProjects(t *testing.T, st store.Store) {
	t.Helper()
	ctx := context.Background()
	type envSpec struct{ org, project, env, code string }
	for _, e := range []envSpec{{"org1", "prj1", "env_prod", "abc234"}, {"org1", "prj1", "env_pr7", "abd234"}, {"org2", "prj2", "env_o2", "abe234"}} {
		kind := core.EnvProduction
		if e.env == "env_pr7" {
			kind = core.EnvPreview
		}
		if err := st.Org(e.org).CreateEnvironment(ctx, &core.Environment{ID: e.env, Name: e.env, ProjectID: e.project, Kind: kind, DNSCode: e.code}); err != nil {
			t.Fatal(err)
		}
	}
	for _, sv := range []core.Service{
		svc("svc_app", "org1", "prj1", "app", 3000), svc("svc_db", "org1", "prj1", "db", 5432),
		svc("svc_app2", "org2", "prj2", "app", 3000), svc("svc_db2", "org2", "prj2", "db", 5432),
	} {
		if err := st.Org(sv.OrgID).CreateService(ctx, &sv); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range []core.Instance{
		inst("a1", "org1", "svc_app", "env_prod", "nA", "100.64.0.1:1", core.InstanceHealthy, 100),
		inst("d1", "org1", "svc_db", "env_prod", "nB", "100.64.0.2:2", core.InstanceHealthy, 100),
		inst("a2", "org1", "svc_app", "env_pr7", "nA", "100.64.0.1:3", core.InstanceHealthy, 100),
		inst("a3", "org2", "svc_app2", "env_o2", "nA", "100.64.0.1:4", core.InstanceHealthy, 100),
		inst("d3", "org2", "svc_db2", "env_o2", "nB", "100.64.0.2:5", core.InstanceHealthy, 100),
	} {
		if err := st.Org(i.OrgID).CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
}

// A node's table lists only services of the environments it runs, from that environment's own
// project: the preview of org1 (which has no db) and org2 (whose db has the same name) never
// see org1's production db, and org1 production never sees org2's.
func TestSyncNamesStayInTheirEnvironment(t *testing.T) {
	st := memstore.New()
	seedTwoProjects(t, st)
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(st, fs, nodes{"nA", "nB"}, Config{Log: quiet()})
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range fs.last("nA").GetEnvs() {
		var names []string
		for _, s := range e.GetServices() {
			names = append(names, s.GetAlias()+"="+strings.Join(s.GetBackends(), ","))
		}
		got[e.GetEnvId()] = strings.Join(names, " ")
	}
	want := map[string]string{"env_prod": "db=100.64.0.2:2", "env_o2": "db=100.64.0.2:5", "env_pr7": ""}
	for env, w := range want {
		if g, ok := got[env]; w != "" && (!ok || g != w) {
			t.Errorf("nA env %s: %q, want %q", env, g, w)
		}
	}
	if g, ok := got["env_pr7"]; ok && g != "" {
		t.Errorf("the preview must not list production's db: %q", g)
	}
}

// Callers that arrive while a computation runs share the next one: a burst of RunContainer
// syncs costs two computations, not one per caller.
func TestSyncCoalescesComputations(t *testing.T) {
	cs := &countingStore{Store: memstore.New(), delay: 30 * time.Millisecond}
	seedTwoProjects(t, cs.Store)
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(cs, fs, nodes{"nA", "nB"}, Config{Log: quiet()})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.SyncNode(context.Background(), "nA"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := cs.loads.Load(); n > 3 {
		t.Fatalf("%d computations for 20 concurrent syncs, want at most 3", n)
	}
	// A request made after a computation finished never reuses it.
	before := cs.loads.Load()
	i := inst("d9", "org1", "svc_db", "env_prod", "nC", "100.64.0.3:9", core.InstanceHealthy, 100)
	if err := cs.Org("org1").CreateInstance(context.Background(), &i); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncNode(context.Background(), "nA"); err != nil {
		t.Fatal(err)
	}
	if cs.loads.Load() != before+1 {
		t.Fatalf("a later request must compute again: %d -> %d", before, cs.loads.Load())
	}
	if g := fs.last("nA").GetEnvs()[0].GetServices()[0].GetBackends(); len(g) != 2 {
		t.Fatalf("the new instance is missing: %v", g)
	}
}

// A node that does not answer holds up neither the other nodes nor the next round, and the
// stuck node gets only the newest set once it answers.
func TestSlowNodeDoesNotDelayOthers(t *testing.T) {
	st := memstore.New()
	seedTwoProjects(t, st)
	release := make(chan struct{})
	bs := &blockingSender{fakeSender: &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}},
		block: map[string]chan struct{}{"nA": release}, started: make(chan string, 16)}
	m := New(st, bs, nodes{"nA", "nB"}, Config{Log: quiet(), Debounce: time.Millisecond, Resync: time.Hour, PushTimeout: 5 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	m.Trigger()
	if n := <-bs.started; n != "nA" {
		t.Fatalf("started %s", n)
	}
	waitFor(t, func() bool { return bs.count("nB") == 1 }, "nB's first set while nA is stuck")
	// A change that only nB's table shows, then one that only nA's shows, while nA is stuck:
	// nB gets the first at once (the round did not wait for nA); nA queues only the latest.
	add := func(id, svcID, node, addr string) {
		it := inst(id, "org1", svcID, "env_prod", node, addr, core.InstanceHealthy, 100)
		if err := st.Org("org1").CreateInstance(ctx, &it); err != nil {
			t.Fatal(err)
		}
		m.Trigger()
	}
	add("x1", "svc_app", "nC", "100.64.0.10:7")
	waitFor(t, func() bool { return bs.count("nB") == 2 }, "nB's second set while nA is stuck")
	add("x2", "svc_db", "nD", "100.64.0.11:7")
	add("x3", "svc_db", "nE", "100.64.0.12:7")
	time.Sleep(60 * time.Millisecond)
	close(release)
	waitFor(t, func() bool { return bs.count("nA") >= 1 }, "nA after release")
	time.Sleep(50 * time.Millisecond)
	last := bs.last("nA")
	if len(last.GetEnvs()) == 0 {
		t.Fatal("nA got an empty set")
	}
	var seen int
	for _, s := range last.GetEnvs()[0].GetServices() {
		if s.GetAlias() == "db" {
			seen = len(s.GetBackends())
		}
	}
	if seen != 3 {
		t.Fatalf("nA must end with the newest table (3 db backends), got %d", seen)
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	// The held push and the newest set only: the intermediate sets were replaced while queued.
	if n := len(bs.msgs["nA"]); n != 2 {
		t.Fatalf("nA got %d pushes, want 2 (the held one and the newest)", n)
	}
	for i := 1; i < len(bs.msgs["nA"]); i++ {
		if bs.msgs["nA"][i].GetVersion() <= bs.msgs["nA"][i-1].GetVersion() {
			t.Fatalf("nA saw version %s after %s", bs.msgs["nA"][i].GetVersion(), bs.msgs["nA"][i-1].GetVersion())
		}
	}
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A slow push or computation is logged at Info with its timings; a fast round stays at Debug.
func TestSlowRoundIsLogged(t *testing.T) {
	st := memstore.New()
	seedTwoProjects(t, st)
	var buf strings.Builder
	var mu sync.Mutex
	log := newCaptureLog(&buf, &mu)
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(st, fs, nodes{"nA", "nB"}, Config{Log: log, SlowRound: time.Nanosecond})
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	for _, want := range []string{"level=INFO", "east-west sync", "queued_ms=", "plan_wait_ms=", "compute_ms=", "east-west push", "push_ms=", "node=nA"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	buf.Reset()
	m2 := New(st, fs, nodes{"nA", "nB"}, Config{Log: log}) // default threshold: a fast round is Debug
	if err := m2.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(buf.String(), "level=INFO") {
		t.Errorf("a fast round must not log at Info:\n%s", buf.String())
	}
}

func newCaptureLog(w *strings.Builder, mu *sync.Mutex) *slog.Logger {
	return slog.New(slog.NewTextHandler(lockedWriter{w, mu}, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

type lockedWriter struct {
	b  *strings.Builder
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// firstPushBlocks holds only the first east-west push to its node until released.
type firstPushBlocks struct {
	*fakeSender
	node    string
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func (b *firstPushBlocks) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if node == b.node && cmd.GetEnvProxies() != nil {
		first := false
		b.once.Do(func() { first = true })
		if first {
			close(b.started)
			select {
			case <-b.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return b.fakeSender.Send(ctx, node, cmd)
}

// A push whose set equals the one in flight is still newer when a waited push of another set
// was applied meanwhile: async h1 in flight, waited h2, then h1 again. The last must be sent,
// or the node keeps routing by h2 until the periodic resync.
func TestAsyncPushAfterWaitedPushIsNotDropped(t *testing.T) {
	st := memstore.New()
	seedTwoProjects(t, st)
	b := &firstPushBlocks{fakeSender: &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}},
		node: "nA", release: make(chan struct{}), started: make(chan struct{})}
	m := New(st, b, nodes{"nA", "nB"}, Config{Log: quiet(), Debounce: time.Millisecond, Resync: time.Hour, PushTimeout: 5 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	m.Trigger()
	<-b.started // h1 (one db backend) is in flight to nA
	x := inst("x1", "org1", "svc_db", "env_prod", "nC", "100.64.0.9:7", core.InstanceHealthy, 100)
	if err := st.Org("org1").CreateInstance(ctx, &x); err != nil {
		t.Fatal(err)
	}
	synced := make(chan error, 1)
	// Waited h2 (two backends): it bypasses the worker and queues behind h1 on the node's turn.
	go func() { synced <- m.SyncNode(ctx, "nA") }()
	time.Sleep(60 * time.Millisecond)
	x.State = core.InstanceStopped
	if err := st.Org("org1").UpdateInstance(ctx, &x); err != nil {
		t.Fatal(err)
	}
	m.Trigger() // async h1 again
	time.Sleep(60 * time.Millisecond)
	close(b.release)
	if err := <-synced; err != nil {
		t.Fatal(err)
	}
	newest := func() *agentpb.ApplyEnvProxies {
		b.mu.Lock()
		defer b.mu.Unlock()
		var top *agentpb.ApplyEnvProxies
		for _, ms := range b.msgs["nA"] {
			if top == nil || ms.GetVersion() > top.GetVersion() {
				top = ms
			}
		}
		return top
	}
	dbBackends := func(ms *agentpb.ApplyEnvProxies) int {
		for _, e := range ms.GetEnvs() {
			if e.GetEnvId() != "env_prod" {
				continue
			}
			for _, s := range e.GetServices() {
				if s.GetAlias() == "db" {
					return len(s.GetBackends())
				}
			}
		}
		return -1
	}
	waitFor(t, func() bool { n := newest(); return n != nil && dbBackends(n) == 1 && b.count("nA") >= 3 }, "the push that returns nA to one backend")
}
