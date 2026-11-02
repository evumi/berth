package edgelogs

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

type source struct {
	mu       sync.Mutex
	state    string
	snapshot core.EdgeLogSnapshot
	calls    int
}

type blockingSource struct {
	active, max int
	mu          sync.Mutex
	started     chan struct{}
}

func (s *blockingSource) EdgeLogState(string) string { return "ready" }
func (s *blockingSource) NodeEdgeLogs(ctx context.Context, _ string) (core.EdgeLogSnapshot, error) {
	s.mu.Lock()
	s.active++
	if s.active > s.max {
		s.max = s.active
	}
	s.mu.Unlock()
	s.started <- struct{}{}
	<-ctx.Done()
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	return core.EdgeLogSnapshot{}, ctx.Err()
}
func TestCollectionBoundedAndCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := memstore.New().System()
	for i := 0; i < 12; i++ {
		id := fmt.Sprint(i)
		if err := st.UpsertNode(ctx, &core.Node{ID: id, Name: id, Ingress: true}); err != nil {
			t.Fatal(err)
		}
	}
	s := &blockingSource{started: make(chan struct{}, 12)}
	m := &Manager{Store: st, Source: s}
	done := make(chan error, 1)
	go func() { done <- m.Collect(ctx) }()
	for i := 0; i < 4; i++ {
		select {
		case <-s.started:
		case <-time.After(time.Second):
			t.Fatal("collection not started")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("collector did not stop")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.max > 4 || s.active != 0 {
		t.Fatalf("concurrency %d, active %d", s.max, s.active)
	}
}

func (s *source) EdgeLogState(string) string { s.mu.Lock(); defer s.mu.Unlock(); return s.state }
func (s *source) NodeEdgeLogs(ctx context.Context, _ string) (core.EdgeLogSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.snapshot, ctx.Err()
}
func TestCollectionIndependentOfViewerAndRetention(t *testing.T) {
	ctx := context.Background()
	st := memstore.New().System()
	now := time.Now()
	if err := st.UpsertNode(ctx, &core.Node{ID: "n", Name: "n", Ingress: true}); err != nil {
		t.Fatal(err)
	}
	s := &source{state: "ready", snapshot: core.EdgeLogSnapshot{State: "ready", BootID: "abcdefghijklmnop", Entries: []core.EdgeLogEntry{{Sequence: 1, At: now, Level: "INFO", Message: "edge: listener started"}}}}
	m := &Manager{Store: st, Source: s, Now: func() time.Time { return now }}
	if err := m.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	s.state = "offline"
	p, err := m.NodeEdgeLogHistory(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(p.Entries) != 1 || p.State != "offline" || p.RetentionDays != 30 {
		t.Fatalf("offline history %+v %v", p, err)
	}
	if s.calls != 1 {
		t.Fatal("viewer fetched agent")
	}
	// The cleanup scheduler is disabled; the shared log policy still governs history.
	if err := st.PutSystemSetting(ctx, "node_cleanup.settings", []byte(`{"enabled":false,"log_days":1,"log_mb":1}`)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	p, err = m.NodeEdgeLogHistory(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(p.Entries) != 0 || p.RetentionDays != 1 {
		t.Fatal("read exposed expired history", p, err)
	}
	if err := m.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	// Reconnecting with the same ring must not restore already-expired events.
	s.state = "ready"
	if err := m.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	p, err = m.NodeEdgeLogHistory(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(p.Entries) != 0 {
		t.Fatal("expired history restored", p, err)
	}
}
