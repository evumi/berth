package capacity

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

func TestSmallNodeBudgets(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name          string
		mem, cpu      int
		wantMem, want int
	}{
		{"4 CPU / 4096 MiB", 4096, 4000, 3686, 3600},
		{"4 CPU / 3915 MiB reported", 3915, 4000, 3523, 3600},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := memstore.New()
			putNode(t, st, core.Node{ID: "n", Status: core.NodeOnline, Worker: true, MemoryMB: tt.mem, CPUMilli: tt.cpu})
			q, err := Service{Store: st, Scheduler: scheduler.New(st.System(), nil)}.Defaults(ctx)
			if err != nil || q.MaxMemoryMB != tt.wantMem || q.MaxCPUMilli != tt.want {
				t.Fatalf("budget = %+v, %v", q, err)
			}
		})
	}
}

// The only worker disconnecting or being cordoned keeps the inherited team budget (placement
// still needs an eligible node); being taken offline or never reporting hardware does not.
func TestSingleWorkerTransientStatesKeepTheTeamBudget(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name     string
		node     core.Node
		eligible int
		planning int
	}{
		{"online", core.Node{Status: core.NodeOnline}, 1, 3523},
		{"disconnected", core.Node{Status: core.NodeOffline}, 0, 3523},
		{"cordoned", core.Node{Status: core.NodeOnline, Cordoned: true}, 0, 3523},
		{"move failed, back in place", core.Node{Status: core.NodeOnline, OfflineState: core.NodeOfflineFailed}, 0, 3523},
		{"being taken offline", core.Node{Status: core.NodeOnline, OfflineState: core.NodeOfflineMoving}, 0, 0},
		{"taken offline", core.Node{Status: core.NodeOffline, OfflineState: core.NodeOfflineDone}, 0, 0},
		{"pending", core.Node{Status: core.NodePending}, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := memstore.New()
			n := tt.node
			n.ID, n.Worker, n.MemoryMB, n.CPUMilli = "n", true, 3915, 4000
			putNode(t, st, n)
			if n.Cordoned {
				if err := st.System().SetNodeScheduling(ctx, "n", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
					t.Fatal(err)
				}
			}
			if n.OfflineState != core.NodeInService {
				if err := st.System().SetNodeOffline(ctx, "n", n.OfflineState, "", nil); err != nil {
					t.Fatal(err)
				}
			}
			svc := Service{Store: st, Scheduler: scheduler.New(st.System(), nil)}
			snap, err := svc.Inventory(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if snap.Summary.EligibleNodes != tt.eligible || snap.Summary.Planning.MemoryMB != tt.planning {
				t.Fatalf("eligible=%d planning=%+v", snap.Summary.EligibleNodes, snap.Summary.Planning)
			}
			q, err := svc.Defaults(ctx)
			if err != nil || q.MaxMemoryMB != tt.planning {
				t.Fatalf("defaults = %+v, %v", q, err)
			}
		})
	}
	// Unknown hardware is not counted as capacity, and never as unlimited.
	st := memstore.New()
	putNode(t, st, core.Node{ID: "n", Status: core.NodeOffline, Worker: true})
	if q, err := (Service{Store: st}).Defaults(ctx); err != nil || q.MaxMemoryMB != 0 || q.MaxCPUMilli != 0 {
		t.Fatalf("unknown hardware: %+v, %v", q, err)
	}
}

// The production snapshot: the team configures 3072 MiB / 900 m, two database proxies
// (256 MiB limit, 100 m request each) bring the node's instance view to 3584 MiB / 1100 m.
// The node's planning headroom is then 0, yet the team is within its 3523 MiB budget, and
// headroom 0 is a configuration estimate, not exhausted physical memory.
func TestProxiesFillNodeViewWithoutPushingTheTeamOverQuota(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	putNode(t, st, core.Node{ID: "n", Status: core.NodeOnline, Worker: true, MemoryMB: 3915, CPUMilli: 4000})
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org1"}, "usr_x", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org1")
	p := &core.Project{ID: "prj"}
	if _, err := os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	inst := 0
	for _, s := range []struct {
		name          string
		replicas, mem int
		limit         int
	}{
		{"whoami", 2, 128, 250}, {"redis-ha", 2, 256, 1000}, {"analytics", 1, 512, 1000},
		{"evumi", 2, 512, 1000}, {"queue-redis", 1, 256, 1000}, {"queue", 1, 512, 1000},
	} {
		svc := &core.Service{ID: "svc_" + s.name, ProjectID: p.ID, Name: s.name, Replicas: s.replicas, Resources: core.Resources{MemoryMB: s.mem, CPUMilli: s.limit}}
		if err := os.CreateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
		for range s.replicas {
			inst++
			r := svc.Resources
			if err := os.CreateInstance(ctx, &core.Instance{ID: "i" + string(rune('a'+inst)), ServiceID: svc.ID, NodeID: "n", State: core.InstanceHealthy, Resources: &r}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The redis-ha proxies: instances of the database service with the proxy snapshot.
	proxy := core.Resources{CPUMilli: 500, MemoryMB: 256}
	for _, id := range []string{"proxy1", "proxy2"} {
		if err := os.CreateInstance(ctx, &core.Instance{ID: id, ServiceID: "svc_redis-ha", NodeID: "n", State: core.InstanceHealthy, Resources: &proxy}); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := (Service{Store: st, Scheduler: scheduler.New(st.System(), nil)}).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := snap.Nodes[0]
	if *n.Allocated.MemoryMB != 3584 || *n.Allocated.CPUMilli != 1100 || *n.Available.MemoryMB != 0 || *n.CPULimitMilli != 8500 {
		t.Fatalf("node view: allocated=%d/%d available=%d limits=%d", *n.Allocated.MemoryMB, *n.Allocated.CPUMilli, *n.Available.MemoryMB, *n.CPULimitMilli)
	}
	u, err := quota.ReadUsage(ctx, os)
	if err != nil || u.MemoryMB != 3072 || u.CPURequestMilli != 900 {
		t.Fatalf("team usage = %+v, %v", u, err)
	}
	c := quota.Checker{Capacity: Service{Store: st, Scheduler: scheduler.New(st.System(), nil)}.Defaults}
	queue, err := os.Service(ctx, "svc_queue")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckDeployment(ctx, os, queue); err != nil {
		t.Fatalf("proxies counted against the team: %v", err)
	}
}

// Measured free memory sums total minus used over planning workers, and is unknown when one
// of them has no fresh sample rather than understated.
func TestMemoryFreeIsMeasured(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	at := time.Date(2026, 10, 31, 8, 0, 0, 0, time.UTC)
	s := Service{Store: st, Clock: func() time.Time { return at }}
	putNode(t, st, core.Node{ID: "a", Status: core.NodeOnline, Worker: true, MemoryMB: 3915, CPUMilli: 4000})
	putNode(t, st, core.Node{ID: "ingress", Status: core.NodeOnline, MemoryMB: 2048, CPUMilli: 2000})
	if _, ok := s.MemoryFree(ctx); ok {
		t.Fatal("free memory known without samples")
	}
	pts := []store.NodeMetricPoint{
		{NodeID: "a", At: at.Add(-time.Minute), Detailed: true, TotalMB: 3915, UsedMB: 2072},
		{NodeID: "ingress", At: at.Add(-time.Minute), Detailed: true, TotalMB: 2048, UsedMB: 100},
	}
	if err := st.System().PutNodeMetrics(ctx, pts); err != nil {
		t.Fatal(err)
	}
	if free, ok := s.MemoryFree(ctx); !ok || free != 1843 {
		t.Fatalf("free = %d, %v", free, ok)
	}
	// A second worker without a fresh sample makes the figure unknown.
	putNode(t, st, core.Node{ID: "b", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, CPUMilli: 4000})
	if err := st.System().PutNodeMetrics(ctx, []store.NodeMetricPoint{{NodeID: "b", At: at.Add(-time.Hour), UsedMB: 100}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.MemoryFree(ctx); ok {
		t.Fatal("stale sample counted")
	}
}
