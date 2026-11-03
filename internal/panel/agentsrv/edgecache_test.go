package agentsrv

import (
	"io"
	"log/slog"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// The node page reads the edge cache from the last heartbeat of a connected node; an older
// agent (no cache field) or a disconnected node reports none.
func TestEdgeCacheStatus(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	for _, n := range []string{"n1", "n2"} {
		r.register(&conn{nodeID: n, stream: &fakeConnStream{}, done: make(chan struct{}), cancel: func() {}})
	}
	r.mu.Lock()
	r.heartbeat["n1"] = &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true, Cache: &agentpb.EdgeCacheStatus{Enabled: true, Hits: 7, Misses: 3, MemoryBytes: 1024,
		Hosts: []*agentpb.EdgeCacheHost{{Host: "shop.example.com", Hits: 7, Misses: 3}}}}}
	r.heartbeat["n2"] = &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true}}
	r.heartbeat["n3"] = &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true, Cache: &agentpb.EdgeCacheStatus{Enabled: true}}}
	r.mu.Unlock()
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
