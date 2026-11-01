package routing

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ctxSender blocks every push until release is closed or the push's ctx ends; it records the
// versions it got.
type ctxSender struct {
	mu      sync.Mutex
	started chan string
	release chan struct{}
}

func (s *ctxSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	v := m.GetRoutes().GetVersion()
	s.started <- v
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: v, Confirmed: true}}}, nil
}

// An older snapshot queued behind a newer one is covered by the newer push's result, but not
// when that push ended only because its own caller's context did (an HTTP request whose client
// went away, a short RouteTimeout): the older caller (a deployment switching routes) still has
// a live context and pushes itself instead of getting "context canceled".
//
// The interleaving is the one push() allows: caller D renders seq 1, caller A renders seq 2,
// and A's per-node goroutine reaches the node's semaphore before D's.
func TestCoveredPushIgnoresOtherCallersCancel(t *testing.T) {
	s := &ctxSender{started: make(chan string, 4), release: make(chan struct{})}
	r := NewRefresher(routeStore(t), s, ingress{{ID: "n1"}}, kek{}, Options{}, nil)

	actx, cancelA := context.WithCancel(context.Background())
	aDone := make(chan error, 1)
	go func() { aDone <- r.pushNode(actx, "n1", &agentpb.ApplyRoutes{Version: "0000000000000002-b"}, 2, false) }()
	<-s.started // A holds the node's queue

	dDone := make(chan error, 1)
	go func() {
		dDone <- r.pushNode(context.Background(), "n1", &agentpb.ApplyRoutes{Version: "0000000000000001-a"}, 1, false)
	}()
	time.Sleep(50 * time.Millisecond) // D waits on the semaphore
	cancelA()                         // A's caller goes away
	if err := <-aDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("A: %v", err)
	}
	if v := <-s.started; v != "0000000000000001-a" {
		t.Fatalf("D's push not sent, got %s", v)
	}
	close(s.release)
	err := <-dDone
	if err != nil {
		t.Fatalf("D (live context) got %v; routes for D were never delivered or confirmed", err)
	}
}

// nodeHookStore runs hook once, right after System().Node reads the node row or right before
// the first SetNodeWarning (a concurrent write landing in the middle of the warning update).
type nodeHookStore struct {
	store.Store
	once sync.Once
	hook func()
}

func (s *nodeHookStore) System() store.SystemStore { return &nodeHookSys{s.Store.System(), s} }

type nodeHookSys struct {
	store.SystemStore
	p *nodeHookStore
}

func (y *nodeHookSys) Node(ctx context.Context, id string) (*core.Node, error) {
	n, err := y.SystemStore.Node(ctx, id)
	if err == nil && y.p.hook != nil {
		y.p.once.Do(y.p.hook)
	}
	return n, err
}

func (y *nodeHookSys) SetNodeWarning(ctx context.Context, id, w string, on bool) error {
	if y.p.hook != nil {
		y.p.once.Do(y.p.hook)
	}
	return y.SystemStore.SetNodeWarning(ctx, id, w, on)
}

type unconfSender struct{}

func (unconfSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: m.GetRoutes().GetVersion()}}}, nil
}

// The degraded warning is written as one field: a status change (agent disconnect) landing
// while it is written is not undone.
func TestSetWarningKeepsConcurrentNodeUpdate(t *testing.T) {
	ctx := context.Background()
	base := routeStore(t)
	_ = base.System().UpsertNode(ctx, &core.Node{ID: "n1", Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.1"})
	st := &nodeHookStore{Store: base}
	r := NewRefresher(st, unconfSender{}, ingress{{ID: "n1"}}, kek{}, Options{DegradedAfter: 1}, nil)
	// Arm the hook only for the degraded-warning write (RefreshRoutes itself does not read Node).
	st.hook = func() {
		_ = base.System().SetNodeStatus(ctx, "n1", core.NodeOffline, time.Now())
	}
	if err := r.RefreshRoutes(ctx); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("push: %v", err)
	}
	n, err := base.System().Node(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Status != core.NodeOffline {
		t.Fatalf("node went offline while the degraded warning was written, but the row says %q again", n.Status)
	}
	if !slices.Contains(n.Warnings, WarnRoutesUnconfirmed) {
		t.Fatalf("warnings %v", n.Warnings)
	}
}

// A reconnect restarts the degraded accounting: a node degraded long ago is not excused at its
// first unconfirmed push after it comes back (it gets a new grace period), so deployments do
// not stop old instances while the freshly connected ingress never confirmed routes without
// them.
func TestReconnectedNodeGetsNewGrace(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	r := NewRefresher(st, unconfSender{}, ingress{{ID: "n1"}}, kek{}, Options{DegradedAfter: 1, DegradedGrace: time.Minute}, nil)
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	if err := r.RefreshRoutes(ctx); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("first: %v", err)
	}
	// The node disconnects (drops out of IngressNodes) and comes back an hour later.
	now = now.Add(time.Hour)
	if err := r.RefreshNode(ctx, "n1"); errors.Is(err, ErrUnconfirmed) {
		return // a reconnect restarted the grace period
	} else {
		t.Fatalf("reconnected, never-confirmed node is excused at once (err=%v)", err)
	}
}

// listIngress is an IngressLister whose list can change between calls.
type listIngress struct {
	mu    sync.Mutex
	nodes []core.Node
}

func (l *listIngress) IngressNodes(context.Context) ([]core.Node, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]core.Node(nil), l.nodes...), nil
}

func (l *listIngress) set(n ...core.Node) {
	l.mu.Lock()
	l.nodes = n
	l.mu.Unlock()
}

// A node that leaves the ingress list (disconnects) loses its degraded state: when it is back
// in the list it is not excused at once.
func TestDepartedNodeDegradedStateReset(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n1", Ingress: true, Status: core.NodeOnline})
	li := &listIngress{nodes: []core.Node{{ID: "n1"}}}
	r := NewRefresher(st, unconfSender{}, li, kek{}, Options{DegradedAfter: 1, DegradedGrace: time.Minute}, nil)
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	if err := r.RefreshRoutes(ctx); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("first: %v", err)
	}
	li.set()
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatalf("no ingress: %v", err)
	}
	if d := r.Degraded(); len(d) != 0 {
		t.Fatalf("departed node still degraded: %v", d)
	}
	if n, _ := st.System().Node(ctx, "n1"); slices.Contains(n.Warnings, WarnRoutesUnconfirmed) {
		t.Fatalf("warning kept: %v", n.Warnings)
	}
	now = now.Add(time.Hour)
	li.set(core.Node{ID: "n1"})
	if err := r.RefreshRoutes(ctx); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("returning node excused at once: %v", err)
	}
}

type hungSender struct{}

func (hungSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A connected agent that never answers counts as unconfirmed: it becomes degraded and is
// excused after the grace period instead of failing every push forever.
func TestHungAgentBecomesDegraded(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n1", Ingress: true, Status: core.NodeOnline})
	r := NewRefresher(st, hungSender{}, ingress{{ID: "n1"}}, kek{}, Options{DegradedAfter: 2, DegradedGrace: time.Minute}, nil)
	r.timeout = 20 * time.Millisecond
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if err := r.RefreshRoutes(ctx); !errors.Is(err, ErrUnconfirmed) {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	if d := r.Degraded(); len(d) != 1 {
		t.Fatalf("degraded = %v", d)
	}
	now = now.Add(time.Minute)
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatalf("after grace: %v", err)
	}
}

// goneSender fails the push and takes the node out of the ingress list, like an agent that
// disconnects while the push is in flight.
type goneSender struct{ li *listIngress }

func (g goneSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if node == "n2" {
		g.li.set(core.Node{ID: "n1"})
		return nil, errors.New("node is not connected")
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: m.GetRoutes().GetVersion(), Confirmed: true}}}, nil
}

func TestNodeDisconnectingDuringPushDropsOut(t *testing.T) {
	li := &listIngress{nodes: []core.Node{{ID: "n1"}, {ID: "n2"}}}
	r := NewRefresher(routeStore(t), goneSender{li}, li, kek{}, Options{}, nil)
	if err := r.RefreshRoutes(context.Background()); err != nil {
		t.Fatalf("a node that disconnected mid-push failed the caller: %v", err)
	}
}
