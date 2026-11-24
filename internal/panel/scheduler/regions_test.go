package scheduler_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/scheduler"
)

type regionNode struct {
	id, region string
	cpu, mem   int
	cordoned   bool
	engine     string
}

func regionScheduler(t *testing.T, nodes ...regionNode) (*scheduler.Scheduler, *memstore.Store) {
	t.Helper()
	st := memstore.New()
	for _, n := range nodes {
		cpu := n.cpu
		if cpu == 0 {
			cpu = 4000
		}
		mem := n.mem
		if mem == 0 {
			mem = 8192
		}
		if err := st.System().UpsertNode(context.Background(), &core.Node{ID: n.id, Name: n.id, Region: n.region, Worker: true, Cordoned: n.cordoned, Status: core.NodeOnline, CPUMilli: cpu, MemoryMB: mem, ContainerEngine: n.engine}); err != nil {
			t.Fatal(err)
		}
	}
	s := scheduler.New(st.System(), nil)
	s.SetReservationStore(st)
	return s, st
}

func ids(nodes []core.Node) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.ID
	}
	return out
}

func regionsOfNodes(nodes []core.Node) map[string]int {
	out := map[string]int{}
	for _, n := range nodes {
		out[n.Region]++
	}
	return out
}

var res = core.Resources{CPUMilli: 1000, CPURequestMilli: 100, MemoryMB: 128}

// place runs both entry points (memory-only Place and CPU-reserving ReservePlace).
func place(t *testing.T, s *scheduler.Scheduler, ctx context.Context, n int, only []string) map[string][]core.Node {
	t.Helper()
	out := map[string][]core.Node{}
	nodes, err := s.Place(ctx, n, res.MemoryMB, only)
	if err != nil {
		t.Fatalf("Place: %v", err)
	}
	out["place"] = nodes
	nodes, release, err := s.ReservePlace(ctx, n, res, only, nil, false)
	if err != nil {
		t.Fatalf("ReservePlace: %v", err)
	}
	release("", nil)
	out["reserve"] = nodes
	return out
}

func TestEmptyRegionsKeepAutoPlacement(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "a", region: "hk"}, regionNode{id: "b", region: "hk", mem: 4096}, regionNode{id: "c", region: "us-west", mem: 2048}, regionNode{id: "d"})
	plain := place(t, s, context.Background(), 5, nil)
	auto := place(t, s, scheduler.WithExisting(scheduler.WithRegions(context.Background(), []string{}), []string{"a", "a"}), 5, nil)
	for k := range plain {
		if !slices.Equal(ids(plain[k]), ids(auto[k])) {
			t.Fatalf("%s: auto %v differs from no constraint %v", k, ids(auto[k]), ids(plain[k]))
		}
	}
}

func TestRegionsFilterAndSpreadAcrossRegionsFirst(t *testing.T) {
	s, _ := regionScheduler(t,
		regionNode{id: "hk1", region: "hk", mem: 16384}, regionNode{id: "hk2", region: "hk", mem: 16000},
		regionNode{id: "us1", region: "us-west", mem: 4096}, regionNode{id: "us2", region: "us-west", mem: 4000},
		regionNode{id: "sg1", region: "sg", mem: 65536}, regionNode{id: "none", mem: 65536})
	ctx := scheduler.WithRegions(context.Background(), []string{"us-west", "hk"})
	for k, nodes := range place(t, s, ctx, 4, nil) {
		got := regionsOfNodes(nodes)
		if got["us-west"] != 2 || got["hk"] != 2 || len(got) != 2 {
			t.Fatalf("%s: regions %v, want 2 us-west + 2 hk", k, got)
		}
		seen := map[string]bool{}
		for _, n := range nodes {
			seen[n.ID] = true
		}
		if len(seen) != 4 {
			t.Fatalf("%s: %v reuses a node before every in-region node has one", k, ids(nodes))
		}
		// The first copy goes to the region listed first, although hk has more memory.
		if nodes[0].Region != "us-west" {
			t.Fatalf("%s: first copy in %s, want us-west (listed first)", k, nodes[0].Region)
		}
	}
	for k, nodes := range place(t, s, ctx, 1, nil) {
		if nodes[0].Region != "us-west" {
			t.Fatalf("%s: single replica in %s", k, nodes[0].Region)
		}
	}
}

func TestRegionSpreadWithinRegionAcrossNodes(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk"}, regionNode{id: "hk2", region: "hk"}, regionNode{id: "hk3", region: "hk"}, regionNode{id: "us1", region: "us-west"})
	ctx := scheduler.WithRegions(context.Background(), []string{"hk"})
	for k, nodes := range place(t, s, ctx, 3, nil) {
		got := ids(nodes)
		sort.Strings(got)
		if !slices.Equal(got, []string{"hk1", "hk2", "hk3"}) {
			t.Fatalf("%s: %v, want one per hk node", k, got)
		}
	}
}

func TestRegionExistingCopiesSteerSpread(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk"}, regionNode{id: "us1", region: "us-west"})
	// A rolling batch already put one copy in hk (listed first): the next goes to us-west.
	ctx := scheduler.WithExisting(scheduler.WithRegions(context.Background(), []string{"hk", "us-west"}), []string{"hk1"})
	for k, nodes := range place(t, s, ctx, 1, nil) {
		if nodes[0].ID != "us1" {
			t.Fatalf("%s: placed on %s, want us1", k, nodes[0].ID)
		}
	}
}

func TestRegionsNeverPlaceOutside(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk"}, regionNode{id: "none"}, regionNode{id: "us1", region: "us-west", cordoned: true})
	// Only an unlabelled node and a cordoned in-region node exist outside hk's selection.
	ctx := scheduler.WithRegions(context.Background(), []string{"us-west"})
	if _, err := s.Place(ctx, 1, 128, nil); !errors.Is(err, scheduler.ErrRegionUnavailable) || !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("Place err = %v, want ErrRegionUnavailable", err)
	}
	if _, _, err := s.ReservePlace(ctx, 1, res, nil, nil, false); !errors.Is(err, scheduler.ErrRegionUnavailable) {
		t.Fatalf("ReservePlace err = %v, want ErrRegionUnavailable", err)
	}
	// A pin (volume, image, external port) outside the regions is refused, not followed.
	for _, only := range [][]string{{"hk1"}, {"none"}} {
		_, err := s.Place(ctx, 1, 128, only)
		if !errors.Is(err, scheduler.ErrOutsideRegions) {
			t.Fatalf("pinned %v: err = %v, want ErrOutsideRegions", only, err)
		}
		if _, _, err := s.ReservePlace(ctx, 1, res, only, nil, false); !errors.Is(err, scheduler.ErrOutsideRegions) {
			t.Fatalf("reserve pinned %v: err = %v", only, err)
		}
	}
	// A cordoned in-region node still takes work pinned to it.
	nodes, err := s.Place(ctx, 1, 128, []string{"us1"})
	if err != nil || nodes[0].ID != "us1" {
		t.Fatalf("pinned cordoned in-region: %v %v", nodes, err)
	}
	if archs, err := s.WorkerArchs(ctx); err != nil || len(archs) != 0 {
		t.Fatalf("archs %v %v", archs, err)
	}
}

func TestRegionInsufficientCapacity(t *testing.T) {
	// 1000m CPU each keeps 100m for the platform: 900m fit.
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk", cpu: 1000}, regionNode{id: "us1", region: "us-west", cpu: 64000})
	ctx := scheduler.WithRegions(context.Background(), []string{"hk"})
	big := core.Resources{CPUMilli: 2000, CPURequestMilli: 1000, MemoryMB: 128}
	if _, _, err := s.ReservePlace(ctx, 1, big, nil, nil, false); !errors.Is(err, scheduler.ErrRegionCapacity) || !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("err = %v, want ErrRegionCapacity", err)
	}
	// Capacity concentrates copies: hk is full after 2 x 400m, the rest goes to us-west.
	ctx = scheduler.WithRegions(context.Background(), []string{"hk", "us-west"})
	mid := core.Resources{CPUMilli: 1000, CPURequestMilli: 400, MemoryMB: 128}
	nodes, release, err := s.ReservePlace(ctx, 5, mid, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release("", nil)
	if got := regionsOfNodes(nodes); got["hk"] != 2 || got["us-west"] != 3 {
		t.Fatalf("regions %v, want 2 hk (full) + 3 us-west", got)
	}
}

func TestRegionConcurrentReservationsCannotOverbook(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk", cpu: 1000}, regionNode{id: "us1", region: "us-west", cpu: 64000})
	ctx := scheduler.WithRegions(context.Background(), []string{"hk"})
	var mu sync.Mutex
	var releases []func(string, func() error) (bool, error)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			nodes, release, err := s.ReservePlace(ctx, 1, res, nil, nil, false)
			if err != nil {
				if !errors.Is(err, scheduler.ErrRegionCapacity) {
					t.Errorf("reserve: %v", err)
				}
				return
			}
			if nodes[0].ID != "hk1" {
				t.Errorf("placed outside hk: %s", nodes[0].ID)
			}
			mu.Lock()
			releases = append(releases, release)
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(releases) != 9 {
		t.Fatalf("got %d reservations in hk, want 9 (900m)", len(releases))
	}
	for _, r := range releases {
		r("", nil)
	}
}

func TestRegionBuildNodeOnlyWhenImageStays(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk", mem: 65536}, regionNode{id: "us1", region: "us-west"})
	ctx := scheduler.WithRegions(context.Background(), []string{"us-west"})
	n, err := s.BuildNode(ctx, scheduler.BuildOpts{NeedWorker: true})
	if err != nil || n.ID != "us1" {
		t.Fatalf("no registry: %v %v, want us1", n.ID, err)
	}
	n, err = s.BuildNode(ctx, scheduler.BuildOpts{})
	if err != nil || n.ID != "hk1" {
		t.Fatalf("with registry: %v %v, want the freest node hk1", n.ID, err)
	}
	ctx = scheduler.WithRegions(context.Background(), []string{"sg"})
	if _, err := s.BuildNode(ctx, scheduler.BuildOpts{NeedWorker: true}); !errors.Is(err, scheduler.ErrRegionUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestRegionsSummary(t *testing.T) {
	s, _ := regionScheduler(t, regionNode{id: "hk1", region: "hk", engine: "podman"}, regionNode{id: "hk2", region: "hk", cordoned: true, engine: "docker"},
		regionNode{id: "hk3", region: "hk", engine: "podman"}, regionNode{id: "us1", region: "us-west", cordoned: true}, regionNode{id: "none"})
	got, err := s.Regions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Engines list every node's engine, cordoned ones too (the picker tells regions apart).
	want := []scheduler.RegionStatus{{Region: "hk", Workers: 2, Available: true, Engines: []string{"docker", "podman"}}, {Region: "us-west"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
