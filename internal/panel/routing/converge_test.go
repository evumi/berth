package routing

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/store"
)

// liveIngress is an IngressLister whose node set a test changes as nodes come and go.
type liveIngress struct {
	mu    sync.Mutex
	nodes []core.Node
}

func (l *liveIngress) IngressNodes(context.Context) ([]core.Node, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]core.Node(nil), l.nodes...), nil
}

func (l *liveIngress) set(nodes ...core.Node) {
	l.mu.Lock()
	l.nodes = nodes
	l.mu.Unlock()
}

func (f *fakeSender) pushes(node string) []*agentpb.ApplyRoutes {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*agentpb.ApplyRoutes(nil), f.got[node]...)
}

func (f *fakeSender) last(node string) string {
	p := f.pushes(node)
	if len(p) == 0 {
		return ""
	}
	return string(p[len(p)-1].TraefikYaml)
}

// migrationStore: one service with its only replica on ingress node A, as in the field report
// (S3 on A, ingress nodes A and B).
func migrationStore(t *testing.T) store.Store {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	if err := os.CreateService(ctx, &core.Service{ID: "svc_s3", Port: 9000, Public: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "i_s3", ServiceID: "svc_s3", EnvironmentID: "env1", NodeID: "nA", BackendAddr: "100.64.0.1:32768", Weight: 100, State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ID: "d_s3", ServiceID: "svc_s3", EnvironmentID: "env1", Hostname: "s3.example.org"}); err != nil {
		t.Fatal(err)
	}
	return st
}

const s3Backend = "100.64.0.1:32768"

// The field failure: a new panel starts, ingress B connects first and A, which runs the only
// replica, is still away. The startup window ends, B gets routes without A's backend. A then
// reconnects with the same address; pushing to A alone left B on its not-ready route until an
// operator forced a full refresh. Converge brings B back on its own, and leaves A, which
// already has the current routes, alone.
func TestConvergeRestoresOtherIngressAfterSameAddressReconnect(t *testing.T) {
	ctx := context.Background()
	st := migrationStore(t)
	started := time.Date(2026, 10, 31, 4, 46, 41, 0, time.UTC)
	now := started.Add(presence.StartupWindow + time.Second) // the window ended at 04:48:11
	a := core.Node{ID: "nA", Ingress: true, Worker: true, Status: core.NodeOffline, LastSeen: started.Add(-time.Minute)}
	b := core.Node{ID: "nB", Ingress: true, Worker: true, Status: core.NodeOnline, LastSeen: now}
	for _, n := range []core.Node{a, b} {
		if err := st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	ing := &liveIngress{}
	ing.set(b)
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ing, kek{}, Options{}, nil)
	r.now = func() time.Time { return now }
	r.clock.Started = started

	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if y := fs.last("nB"); strings.Contains(y, s3Backend) || !strings.Contains(y, NotReadyRouterPrefix) {
		t.Fatalf("B should hold the not-ready route while A is away:\n%s", y)
	}

	// A is back with the same backend address.
	a.Status, a.LastSeen = core.NodeOnline, now
	if err := st.System().UpsertNode(ctx, &a); err != nil {
		t.Fatal(err)
	}
	ing.set(a, b)
	if err := r.RefreshNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fs.last("nA"), s3Backend) {
		t.Fatal("A did not get its own backend")
	}
	if strings.Contains(fs.last("nB"), s3Backend) {
		t.Fatal("a push to A alone reached B")
	}
	sentA := len(fs.pushes("nA"))
	if err := r.Converge(ctx); err != nil {
		t.Fatal(err)
	}
	if y := fs.last("nB"); !strings.Contains(y, s3Backend) {
		t.Fatalf("B still lacks A's backend after the reconnect:\n%s", y)
	}
	if n := len(fs.pushes("nA")); n != sentA {
		t.Fatalf("A already had the current routes but got %d more pushes", n-sentA)
	}
	// Nothing changed since: converging again sends nothing.
	sentB := len(fs.pushes("nB"))
	if err := r.Converge(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fs.pushes("nA")) != sentA || len(fs.pushes("nB")) != sentB {
		t.Fatal("an unchanged table was pushed again")
	}
}

// A node that reconnects is sent the current routes even when it confirmed that version before
// it left: its agent may have been replaced or reset meanwhile.
func TestConvergePushesToANodeThatLeftAndCameBack(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	ing := &liveIngress{}
	n1 := core.Node{ID: "n1", Ingress: true, Status: core.NodeOnline}
	ing.set(n1)
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ing, kek{}, Options{}, nil)
	if err := r.Converge(ctx); err != nil {
		t.Fatal(err)
	}
	ing.set()
	if err := r.Converge(ctx); err != nil {
		t.Fatal(err)
	}
	ing.set(n1)
	if err := r.Converge(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(fs.pushes("n1")); got != 2 {
		t.Fatalf("pushes to n1 = %d, want 2 (first connect and after it came back)", got)
	}
}

// A push that fails for a node still connected is retried without another trigger, and an
// unconfirmed one is not marked applied, so the next Converge sends it again.
func TestFailedPushIsRetried(t *testing.T) {
	ctx := context.Background()
	st := migrationStore(t)
	ing := &liveIngress{}
	ing.set(core.Node{ID: "nA", Ingress: true, Status: core.NodeOnline}, core.Node{ID: "nB", Ingress: true, Status: core.NodeOnline})
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{"nB": "stream reset"}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ing, kek{}, Options{}, nil)
	r.retryBase, r.retryMax = 10*time.Millisecond, 40*time.Millisecond
	if err := r.Converge(ctx); err == nil || !strings.Contains(err.Error(), "stream reset") {
		t.Fatalf("err = %v", err)
	}
	failed := len(fs.pushes("nB"))
	// Still failing: retries continue (with backoff) instead of giving up.
	waitFor(t, func() bool { return len(fs.pushes("nB")) >= failed+2 })
	fs.mu.Lock()
	delete(fs.fail, "nB")
	fs.mu.Unlock()
	waitFor(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.nodes["nB"] != nil && r.nodes["nB"].applied != "" && r.nodes["nB"].applied == r.lastVer
	})
	if !strings.Contains(fs.last("nB"), s3Backend) {
		t.Fatal("retried push lacks the current routes")
	}
	// Converged: no retry stays armed.
	waitFor(t, func() bool {
		r.retryMu.Lock()
		defer r.retryMu.Unlock()
		return r.retryT == nil && r.retryN == 0
	})

	fs.mu.Lock()
	fs.unconf["nA"] = true
	fs.mu.Unlock()
	if err := st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "i_s3b", ServiceID: "svc_s3", EnvironmentID: "env1", NodeID: "nB", BackendAddr: "100.64.0.2:32768", Weight: 100, State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	_ = r.Converge(ctx)
	before := len(fs.pushes("nA"))
	_ = r.Converge(ctx)
	if len(fs.pushes("nA")) == before {
		t.Fatal("an unconfirmed node was treated as up to date")
	}
}

// Concurrent reconnects and refreshes: every node ends on the newest version, and no node ever
// receives a version older than one it already got.
func TestConcurrentConvergeNeverRegresses(t *testing.T) {
	ctx := context.Background()
	st := migrationStore(t)
	ing := &liveIngress{}
	ing.set(core.Node{ID: "nA", Ingress: true, Status: core.NodeOnline}, core.Node{ID: "nB", Ingress: true, Status: core.NodeOnline}, core.Node{ID: "nC", Ingress: true, Status: core.NodeOnline})
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ing, kek{}, Options{}, nil)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = st.Org("org1").CreateInstance(ctx, &core.Instance{ID: fmt.Sprintf("i%d", i), ServiceID: "svc_s3", EnvironmentID: "env1", NodeID: "nA", BackendAddr: fmt.Sprintf("100.64.0.1:%d", 33000+i), Weight: 100, State: core.InstanceHealthy})
			switch i % 3 {
			case 0:
				_ = r.Converge(ctx)
			case 1:
				_ = r.RefreshNode(ctx, "nB")
			default:
				_ = r.RefreshRoutes(ctx)
			}
		}()
	}
	wg.Wait()
	if err := r.Converge(ctx); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	final := r.lastVer
	r.mu.Unlock()
	for _, id := range []string{"nA", "nB", "nC"} {
		p := fs.pushes(id)
		if len(p) == 0 || p[len(p)-1].Version != final {
			t.Fatalf("%s did not end on %s", id, final)
		}
		for i := 1; i < len(p); i++ {
			if versionSeq(p[i].Version) < versionSeq(p[i-1].Version) {
				t.Fatalf("%s got %s after %s", id, p[i].Version, p[i-1].Version)
			}
		}
		if !strings.Contains(string(p[len(p)-1].TraefikYaml), "100.64.0.1:33011") {
			t.Fatalf("%s's last routes miss the last instance", id)
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
