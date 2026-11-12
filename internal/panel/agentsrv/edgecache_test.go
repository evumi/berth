package agentsrv

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The node page reads the edge cache from the last heartbeat of a connected node; an older
// agent (no cache field) or a disconnected node reports none.
func TestEdgeCacheStatus(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	hbs := map[string]*agentpb.Heartbeat{
		"n1": {Edge: &agentpb.EdgeStatus{Running: true, Cache: &agentpb.EdgeCacheStatus{Enabled: true, Hits: 7, Misses: 3, MemoryBytes: 1024,
			Hosts: []*agentpb.EdgeCacheHost{{Host: "shop.example.com", Hits: 7, Misses: 3}}}}},
		"n2": {Edge: &agentpb.EdgeStatus{Running: true}},
		"n3": {Edge: &agentpb.EdgeStatus{Running: true, Cache: &agentpb.EdgeCacheStatus{Enabled: true}}},
	}
	conns := map[string]*conn{}
	for n, hb := range hbs {
		c := &conn{nodeID: n, stream: &fakeConnStream{}, done: make(chan struct{}), cancel: func() {}}
		conns[n] = c
		r.register(c)
		r.recordHeartbeat(c, hb)
	}
	r.unregister(conns["n3"])
	st, ok := r.EdgeCacheStatus("n1")
	if !ok || !st.Enabled || st.Hits != 7 || st.Misses != 3 || st.MemoryBytes != 1024 || len(st.Hosts) != 1 || st.Hosts[0].Host != "shop.example.com" {
		t.Fatalf("%+v %v", st, ok)
	}
	if _, ok := r.EdgeCacheStatus("n2"); ok {
		t.Fatal("older agent reports a cache")
	}
	if _, ok := r.EdgeCacheStatus("n3"); ok {
		t.Fatal("a disconnected node reports a cache")
	}
}

// A reconnected node has no heartbeat until it sends one on the new connection (readiness is
// read from it), a late one from the replaced stream does not count as the new connection's,
// and the scheduler still sees the last known memory.
func TestLastHeartbeatIsPerConnection(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	mk := func() *conn {
		return &conn{nodeID: "n1", stream: &fakeConnStream{}, done: make(chan struct{}), cancel: func() {}}
	}
	old := mk()
	r.register(old)
	r.recordHeartbeat(old, &agentpb.Heartbeat{MemoryUsedMb: 100, Edge: &agentpb.EdgeStatus{Running: true}})
	if hb, ok := r.LastHeartbeat("n1"); !ok || !hb.GetEdge().GetRunning() {
		t.Fatal("no heartbeat on the first connection")
	}
	next := mk()
	r.register(next)
	r.recordHeartbeat(old, &agentpb.Heartbeat{MemoryUsedMb: 200, Edge: &agentpb.EdgeStatus{Running: true}, Isolation: true})
	if _, ok := r.LastHeartbeat("n1"); ok {
		t.Fatal("the previous connection's heartbeat vouches for the new one")
	}
	if next.isolation || next.legacySeen {
		t.Fatal("a replaced stream's heartbeat wrote the new connection's state")
	}
	if used, ok := r.MemoryUsedMB("n1"); !ok || used != 200 {
		t.Fatalf("last known memory: %d %v", used, ok)
	}
	r.recordHeartbeat(next, &agentpb.Heartbeat{MemoryUsedMb: 300})
	if hb, ok := r.LastHeartbeat("n1"); !ok || hb.GetMemoryUsedMb() != 300 {
		t.Fatal("no heartbeat on the new connection")
	}
}

// A Send that gives up on an offline node leaves no waiter behind.
func TestWaitConnDropsItsWaiter(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []context.Context{context.Background(), ctx} {
		if _, err := r.waitConn(c, "gone"); err == nil {
			t.Fatal("an offline node has a connection")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.waiters) != 0 {
		t.Fatalf("waiters left: %d", len(r.waiters["gone"]))
	}
}
