package capacity

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// Right after a panel start no node has been verified in the mesh yet: placement skips them,
// but the inherited team budget must still count them. Only a node being removed leaves it.
func TestPlanningIgnoresNodesNotYetInTheMesh(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "a", Status: core.NodeOnline, Worker: true, MemoryMB: 4000, CPUMilli: 2000})
	putNode(t, st, core.Node{ID: "gone", Status: core.NodeOnline, Worker: true, MemoryMB: 4000, CPUMilli: 2000})
	sched := scheduler.New(st.System(), nil)
	sched.SetExclude(func(id string) bool { return id == "gone" || id == "a" /* not in the mesh yet */ })

	svc := Service{Store: st, Scheduler: sched, Removing: func(id string) bool { return id == "gone" }}
	if q, err := svc.Defaults(ctx); err != nil || q.MaxCPUMilli != 1800 || q.MaxMemoryMB != 3600 {
		t.Fatalf("defaults = %+v, %v", q, err)
	}
	if snap, err := svc.Snapshot(ctx); err != nil || snap.Summary.EligibleNodes != 0 {
		t.Fatalf("eligible = %d, %v (placement must still skip nodes outside the mesh)", snap.Summary.EligibleNodes, err)
	}
}
