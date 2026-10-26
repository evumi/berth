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
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// slowSender blocks pushes to the nodes in block until release is closed; unconf nodes answer
// unconfirmed.
type slowSender struct {
	mu      sync.Mutex
	block   map[string]bool
	unconf  map[string]bool
	release chan struct{}
	sent    map[string]int
}

func (s *slowSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	s.mu.Lock()
	s.sent[node]++
	block, unconf := s.block[node], s.unconf[node]
	s.mu.Unlock()
	if block {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	v := m.GetRoutes().GetVersion()
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: v, Confirmed: !unconf}}}, nil
}

func (s *slowSender) count(node string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[node]
}

func routeStore(t *testing.T) store.Store {
	ctx := context.Background()
	st := memstore.New()
	_ = st.Org("org1").CreateService(ctx, &core.Service{ID: "svc_web", Port: 3000, Public: true})
	_ = st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "i1", ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: "127.0.0.1:1", Weight: 100, State: core.InstanceHealthy})
	_ = st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d1", ServiceID: "svc_web", EnvironmentID: "env1", Hostname: "web.example.org"})
	return st
}

// A node whose agent takes long to confirm holds up neither pushes to other nodes nor callers
// whose context ends: the refresher's lock is not held across agent calls.
func TestSlowIngressDoesNotBlockOtherPushes(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	s := &slowSender{block: map[string]bool{"n1": true}, unconf: map[string]bool{}, release: make(chan struct{}), sent: map[string]int{}}
	r := NewRefresher(st, s, ingress{{ID: "n1"}, {ID: "n2"}}, kek{}, Options{}, nil)
	slow := make(chan error, 1)
	go func() { slow <- r.RefreshRoutes(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for s.count("n1") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	done := make(chan error, 1)
	go func() { done <- r.RefreshNode(ctx, "n2") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a push to n2 waited for n1's slow confirmation")
	}
	// A second push to n1 waits behind the first, but only as long as its caller allows.
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := r.RefreshNode(cctx, "n1"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("queued push ignored its context: %v after %s", err, time.Since(start))
	}
	close(s.release)
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
}

// An ingress that keeps not confirming is degraded (node warning) and, after the grace
// period, no longer blocks callers; pushes to it continue and a confirmation clears it.
func TestDegradedIngressIsExcusedAfterGrace(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n1", Ingress: true, Status: core.NodeOnline, Warnings: []string{"other"}})
	s := &slowSender{block: map[string]bool{}, unconf: map[string]bool{"n1": true}, release: make(chan struct{}), sent: map[string]int{}}
	r := NewRefresher(st, s, ingress{{ID: "n1"}, {ID: "n2"}}, kek{}, Options{DegradedAfter: 2, DegradedGrace: time.Minute}, nil)
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	warnings := func() []string {
		n, err := st.System().Node(ctx, "n1")
		if err != nil {
			t.Fatal(err)
		}
		return n.Warnings
	}
	for i := 0; i < 2; i++ {
		if err := r.RefreshRoutes(ctx); !errors.Is(err, ErrUnconfirmed) {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	if d := r.Degraded(); len(d) != 1 || d[0] != "n1" {
		t.Fatalf("degraded = %v", d)
	}
	if w := warnings(); !slices.Contains(w, WarnRoutesUnconfirmed) || !slices.Contains(w, "other") {
		t.Fatalf("warnings = %v", w)
	}
	now = now.Add(time.Minute)
	before := s.count("n1")
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatalf("after the grace period a degraded node still blocks: %v", err)
	}
	if s.count("n1") == before {
		t.Fatal("pushes to the degraded node stopped")
	}
	s.mu.Lock()
	s.unconf["n1"] = false
	s.mu.Unlock()
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if d := r.Degraded(); len(d) != 0 {
		t.Fatalf("still degraded after confirming: %v", d)
	}
	if w := warnings(); slices.Contains(w, WarnRoutesUnconfirmed) || !slices.Contains(w, "other") {
		t.Fatalf("warnings after recovery = %v", w)
	}
}
