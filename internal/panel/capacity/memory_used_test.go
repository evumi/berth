package capacity

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

type heartbeats map[string]int

func (heartbeats) Schedulable(n core.Node) bool { return n.Status == core.NodeOnline && n.Worker }
func (h heartbeats) MemoryUsedMB(id string) (int, bool) {
	mb, ok := h[id]
	return mb, ok
}

func TestMeasuredMemoryComesFromHeartbeats(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "a", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, CPUMilli: 4000})
	hb := heartbeats{"a": 1024}
	s := Service{Store: st, Scheduler: hb}
	snap, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := snap.Nodes[0]; n.MemoryUsedMB == nil || *n.MemoryUsedMB != 1024 || *n.MemoryFreeMB != 3072 {
		t.Fatalf("node = %+v", n)
	}
	if m := snap.Summary; m.MemoryUsedMB == nil || *m.MemoryUsedMB != 1024 || *m.MemoryFreeMB != 3072 {
		t.Fatalf("summary = %+v", m)
	}
	// No stored samples (a separate telemetry store has them): the heartbeat is enough.
	if free, ok := s.MemoryFree(ctx); !ok || free != 3072 {
		t.Fatalf("free = %d, %v", free, ok)
	}
	// A node without a measurement makes the sum unknown, not smaller.
	putNode(t, st, core.Node{ID: "b", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, CPUMilli: 4000})
	if snap, err = s.Snapshot(ctx); err != nil || snap.Summary.MemoryUsedMB != nil || snap.Summary.MemoryFreeMB != nil {
		t.Fatalf("partial summary = %+v, %v", snap.Summary, err)
	}
	if _, ok := s.MemoryFree(ctx); ok {
		t.Fatal("partial free memory reported as known")
	}
}
