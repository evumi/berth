package capacity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

func putNode(t *testing.T, st store.Store, n core.Node) {
	t.Helper()
	if err := st.System().UpsertNode(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
}

func TestCapacityFollowsEligibleWorkers(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	at := time.Date(2026, 10, 26, 8, 0, 0, 0, time.UTC)
	sched := scheduler.New(st.System(), nil)
	removing := func(id string) bool { return id == "excluded" }
	sched.SetExclude(removing)
	svc := Service{Store: st, Scheduler: sched, Removing: removing, Clock: func() time.Time { return at }}
	first := core.Node{ID: "a", Name: "first", Status: core.NodeOnline, Worker: true, MemoryMB: 3481, CPUMilli: 2000, LastSeen: at, CapacityReportedAt: at}
	putNode(t, st, first)
	q, err := svc.Defaults(ctx)
	if err != nil || q.MaxMemoryMB != 3132 || q.MaxCPUMilli != 1800 {
		t.Fatalf("single worker: %+v, %v", q, err)
	}
	for _, n := range []core.Node{
		{ID: "b", Status: core.NodeOnline, Worker: true, MemoryMB: 3379, CPUMilli: 4000},
		{ID: "offline", Status: core.NodeOffline, Worker: true, MemoryMB: 9999, CPUMilli: 9999, LastSeen: at.Add(-time.Hour), CapacityReportedAt: at.Add(-2 * time.Hour)},
		{ID: "pending", Status: core.NodePending, Worker: true},
		{ID: "ingress", Status: core.NodeOnline, Ingress: true, MemoryMB: 9999, CPUMilli: 9999},
		{ID: "excluded", Status: core.NodeOnline, Worker: true, MemoryMB: 9999, CPUMilli: 9999},
		{ID: "unknown", Status: core.NodeOnline, Worker: true},
	} {
		putNode(t, st, n)
	}
	snap, err := svc.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Summary.Hardware != (Resources{6000, 6860}) || snap.Summary.Allocatable != (Resources{5400, 6173}) || snap.Summary.EligibleNodes != 2 || snap.Summary.UnknownNodes != 1 {
		t.Fatalf("multi-node summary: %+v", snap.Summary)
	}
	if !snap.At.Equal(at) || *snap.Summary.Available.MemoryMB != 6173 {
		t.Fatalf("available: %+v", snap)
	}
	byID := map[string]Node{}
	for _, n := range snap.Nodes {
		byID[n.ID] = n
	}
	if byID["offline"].Schedulable || *byID["offline"].Hardware.MemoryMB != 9999 || *byID["offline"].Available.MemoryMB != 0 || !byID["offline"].CapacityReportedAt.Equal(at.Add(-2*time.Hour)) {
		t.Fatalf("offline: %+v", byID["offline"])
	}
	if byID["unknown"].Hardware.MemoryMB != nil || byID["unknown"].Available.MemoryMB != nil || byID["pending"].LastSeen != nil || byID["b"].CapacityReportedAt != nil {
		t.Fatal("missing observations became zero or acquired a timestamp")
	}
	for id, reason := range map[string]string{"offline": "offline", "pending": "pending", "ingress": "not_worker", "excluded": "excluded", "unknown": "unknown_capacity"} {
		if byID[id].Reason != reason {
			t.Fatalf("%s reason = %q", id, byID[id].Reason)
		}
	}
	// The planning budget keeps in-service workers whatever their connection state: "a",
	// "b" and the disconnected "offline" (9999 → 8999 MiB / 9999 → 8999 m); not pending,
	// ingress-only, excluded (being removed) or unreported nodes.
	if snap.Summary.Planning != (Resources{5400 + 8999, 6173 + 8999}) || snap.Summary.PlanningNodes != 3 {
		t.Fatalf("planning: %+v / %d", snap.Summary.Planning, snap.Summary.PlanningNodes)
	}
	// A worker that disconnects keeps its share of the inherited budget; one that is removed
	// or taken offline by an admin does not.
	first.Status = core.NodeOffline
	putNode(t, st, first)
	if err := st.System().DeleteNode(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	q, err = svc.Defaults(ctx)
	if err != nil || q.MaxCPUMilli != 1800+8999 || q.MaxMemoryMB != 3132+8999 {
		t.Fatalf("disconnected/removed capacity = %+v, %v", q, err)
	}
	if err := st.System().SetNodeOffline(ctx, "offline", core.NodeOfflineDone, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.System().SetNodeOffline(ctx, "a", core.NodeOfflineMoving, "", nil); err != nil {
		t.Fatal(err)
	}
	q, err = svc.Defaults(ctx)
	if err != nil || q.MaxCPUMilli != 0 || q.MaxMemoryMB != 0 {
		t.Fatalf("taken-offline capacity = %+v, %v", q, err)
	}
}

func TestAllocatedIsConfiguredLiveInstancesAcrossScopedServices(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "node", Status: core.NodeOnline, Worker: true, MemoryMB: 1000, CPUMilli: 2000})
	for _, org := range []string{"one", "two"} {
		os := st.Org(org)
		p := &core.Project{ID: "project_" + org}
		if _, err := os.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		svc := &core.Service{ID: "svc_" + org, Name: "private-name-" + org, ProjectID: p.ID, Resources: core.Resources{MemoryMB: 200, CPUMilli: 500}}
		if err := os.CreateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
		for i, state := range []core.InstanceState{core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining, core.InstanceStopped, core.InstanceFailed} {
			inst := &core.Instance{ID: org + string(rune('a'+i)), ServiceID: svc.ID, NodeID: "node", State: state}
			if err := os.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
		}
	}
	svc := Service{Store: st}
	snap, err := svc.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if *snap.Nodes[0].Allocated.MemoryMB != 1200 || *snap.Summary.Allocated.CPUMilli != 600 || snap.Summary.CPULimitMilli == nil || *snap.Summary.CPULimitMilli != 3000 || *snap.Summary.Available.MemoryMB != 0 {
		t.Fatalf("allocated: %+v", snap)
	}
	body, _ := json.Marshal(snap)
	if strings.Contains(string(body), "private-name") || strings.Contains(string(body), "svc_one") {
		t.Fatal("snapshot exposed service identities")
	}
	// A stale/missing service must not produce a confidently free node.
	if err := st.Org("one").CreateInstance(ctx, &core.Instance{ID: "missing", ServiceID: "svc_missing", NodeID: "node", State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	snap, err = svc.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Nodes[0].Allocated.MemoryMB != nil || snap.Nodes[0].Available.MemoryMB != nil || snap.Summary.Available.MemoryMB != nil {
		t.Fatal("missing allocation was reported as known")
	}
}

type failStore struct {
	store.Store
	system store.SystemStore
}

func TestSnapshotUsesDeployedCPUReservationAfterServiceChanges(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "node", Status: core.NodeOnline, Worker: true, CPUMilli: 2000, MemoryMB: 2048})
	os := st.Org("org")
	p := &core.Project{ID: "project"}
	if _, err := os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "service", ProjectID: p.ID, Resources: core.Resources{CPUMilli: 1000, CPURequestMilli: 200, MemoryMB: 128}}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	snapshot := svc.Resources
	if err := os.CreateInstance(ctx, &core.Instance{ID: "deployed", ServiceID: svc.ID, NodeID: "node", State: core.InstanceHealthy, Resources: &snapshot}); err != nil {
		t.Fatal(err)
	}
	svc.Resources = core.Resources{CPUMilli: 2000, CPURequestMilli: 600, MemoryMB: 256}
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	// Legacy instances have no snapshot and intentionally use the current service estimate.
	if err := os.CreateInstance(ctx, &core.Instance{ID: "legacy", ServiceID: svc.ID, NodeID: "node", State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	snap, err := (Service{Store: st}).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := snap.Nodes[0]
	if n.Allocated.CPUMilli == nil || *n.Allocated.CPUMilli != 800 || n.CPULimitMilli == nil || *n.CPULimitMilli != 3000 || *n.Allocated.MemoryMB != 384 {
		t.Fatalf("snapshot not preserved: %+v", n)
	}
}

func (s failStore) System() store.SystemStore { return s.system }

type failSystem struct {
	store.SystemStore
	failNodes bool
}

var errRead = errors.New("capacity read failed")

func (s failSystem) ListNodes(ctx context.Context) ([]core.Node, error) {
	if s.failNodes {
		return nil, errRead
	}
	return s.SystemStore.ListNodes(ctx)
}
func (s failSystem) AllLiveInstances(context.Context) ([]core.Instance, error) { return nil, errRead }

func TestDefaultsAvoidAllocationQueriesAndFailClosed(t *testing.T) {
	st := memstore.New()
	putNode(t, st, core.Node{ID: "n", Worker: true, Status: core.NodeOnline, CPUMilli: 2000, MemoryMB: 1000})
	svc := Service{Store: failStore{Store: st, system: failSystem{SystemStore: st.System()}}}
	q, err := svc.Defaults(context.Background())
	if err != nil || q.MaxMemoryMB != 900 {
		t.Fatalf("defaults unnecessarily query allocations: %+v, %v", q, err)
	}
	if _, err := svc.Snapshot(context.Background()); !errors.Is(err, errRead) {
		t.Fatalf("snapshot error = %v", err)
	}
	svc.Store = failStore{Store: st, system: failSystem{SystemStore: st.System(), failNodes: true}}
	if _, err := svc.Defaults(context.Background()); !errors.Is(err, errRead) {
		t.Fatalf("node read error = %v", err)
	}
}

// A database proxy counts its kind's current reservation (PgBouncer: 50m, 32 MB), not the
// allocation it was created with, and keeps its running CPU limit in the limit sum.
func TestSnapshotCountsProxyReservation(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "node", Status: core.NodeOnline, Worker: true, CPUMilli: 2000, MemoryMB: 2048})
	os := st.Org("org")
	p := &core.Project{ID: "project"}
	if _, err := os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	pg := &core.Service{ID: "pg", ProjectID: p.ID, Replicas: 3, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	if err := os.CreateService(ctx, pg); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "old-proxy", ServiceID: pg.ID, NodeID: "node", State: core.InstanceHealthy,
		Member: -1, Resources: &core.Resources{CPUMilli: 500, MemoryMB: 256}}); err != nil {
		t.Fatal(err)
	}
	snap, err := (Service{Store: st}).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := snap.Nodes[0]
	if *n.Allocated.CPUMilli != 50 || *n.Allocated.MemoryMB != 32 || *n.CPULimitMilli != 500 {
		t.Fatalf("proxy allocation: cpu %d mem %d limit %d", *n.Allocated.CPUMilli, *n.Allocated.MemoryMB, *n.CPULimitMilli)
	}
}

type countStore struct {
	store.Store
	n *int
}

func (s countStore) Org(id string) store.OrgStore { return countOrg{s.Store.Org(id), s.n} }

type countOrg struct {
	store.OrgStore
	n *int
}

func (o countOrg) Service(ctx context.Context, id string) (*core.Service, error) {
	*o.n++
	return o.OrgStore.Service(ctx, id)
}

// Many proxies of one database read its service once, not once per proxy.
func TestSnapshotReadsProxyServiceOnce(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "node", Status: core.NodeOnline, Worker: true, CPUMilli: 8000, MemoryMB: 8192})
	os := st.Org("org")
	p := &core.Project{ID: "project"}
	if _, err := os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	pg := &core.Service{ID: "pg", ProjectID: p.ID, Replicas: 3, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	if err := os.CreateService(ctx, pg); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := os.CreateInstance(ctx, &core.Instance{ID: fmt.Sprint("proxy", i), ServiceID: pg.ID, NodeID: "node", State: core.InstanceHealthy,
			Member: -1, Resources: &core.Resources{CPUMilli: 500, MemoryMB: 256}}); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	snap, err := (Service{Store: countStore{st, &n}}).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || *snap.Nodes[0].Allocated.CPUMilli != 250 {
		t.Fatalf("%d service reads, cpu %d", n, *snap.Nodes[0].Allocated.CPUMilli)
	}
}
