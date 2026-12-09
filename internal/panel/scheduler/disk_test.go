package scheduler_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/scheduler"
)

type nodes []core.Node

func (n nodes) ListNodes(context.Context) ([]core.Node, error) { return n, nil }

func newMem(t *testing.T, ns nodes) *memstore.Store {
	t.Helper()
	st := memstore.New()
	for _, n := range ns {
		n := n
		if err := st.System().UpsertNode(context.Background(), &n); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

type diskUsage struct {
	disk map[string][2]int // node -> total, free (MiB)
	used map[string]int    // node -> memory in use (MiB); absent: unknown
}

func (diskUsage) Connected(string) bool { return true }
func (u diskUsage) MemoryUsedMB(id string) (int, bool) {
	v, ok := u.used[id]
	return v, ok
}
func (diskUsage) Isolation(string) (bool, string) { return true, "" }

func (u diskUsage) DiskMB(id string) (int, int, bool) {
	d, ok := u.disk[id]
	return d[0], d[1], ok
}

func workers(ids ...string) nodes {
	var out nodes
	for _, id := range ids {
		out = append(out, core.Node{ID: id, Name: id, MemoryMB: 8192, CPUMilli: 4000, Worker: true, Status: core.NodeOnline})
	}
	return out
}

func TestPlaceAvoidsLowDisk(t *testing.T) {
	ctx := context.Background()
	full := [2]int{100 << 10, 1 << 10}
	roomy := [2]int{100 << 10, 60 << 10}
	tests := []struct {
		name string
		disk map[string][2]int
		only []string
		want []string
	}{
		{"a full node is passed over", map[string][2]int{"a": full, "b": roomy}, nil, []string{"b"}},
		{"every node full: placement proceeds as before", map[string][2]int{"a": full, "b": full}, nil, []string{"a"}},
		{"an agent without disk figures counts as roomy", map[string][2]int{"a": full}, nil, []string{"b"}},
		{"pinned to the full node: not moved", map[string][2]int{"a": full, "b": roomy}, []string{"a"}, []string{"a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := scheduler.New(workers("a", "b"), diskUsage{disk: tt.disk})
			got, err := s.Place(ctx, 1, 100, tt.only)
			if err != nil || !reflect.DeepEqual(ids(got), tt.want) {
				t.Fatalf("placed %v, %v; want %v", ids(got), err, tt.want)
			}
		})
	}
}

func TestReservePlaceAvoidsLowDiskButFallsBackOnCPU(t *testing.T) {
	ctx := context.Background()
	st := newMem(t, workers("a", "b"))
	s := scheduler.New(st.System(), diskUsage{disk: map[string][2]int{"a": {100 << 10, 1 << 10}, "b": {100 << 10, 60 << 10}}})
	s.SetReservationStore(st)
	res := core.Resources{CPUMilli: 1000, CPURequestMilli: 1000, MemoryMB: 128}
	got, release, err := s.ReservePlace(ctx, 1, res, nil, nil, false)
	if err != nil || ids(got)[0] != "b" {
		t.Fatalf("placed %v, %v; want b", ids(got), err)
	}
	// b's CPU budget (3600 of 4000) is used up by three more; the fourth falls back to the full node.
	for range 2 {
		if _, _, err := s.ReservePlace(ctx, 1, res, nil, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err = s.ReservePlace(ctx, 1, res, nil, nil, false)
	if err != nil || ids(got)[0] != "a" {
		t.Fatalf("placed %v, %v; want the full node a once b has no CPU room", ids(got), err)
	}
	release("", nil)
}

func TestPreferBreaksTiesOnly(t *testing.T) {
	ctx := scheduler.WithPrefer(context.Background(), []string{"small"})
	ns := nodes{
		{ID: "big", MemoryMB: 16000, Worker: true, Status: core.NodeOnline},
		{ID: "small", MemoryMB: 4000, Worker: true, Status: core.NodeOnline},
	}
	s := scheduler.New(ns, nil)
	got, err := s.Place(ctx, 1, 100, nil)
	if err != nil || ids(got)[0] != "small" {
		t.Fatalf("one replica: %v, %v; want the preferred node over the one with more memory", ids(got), err)
	}
	got, err = s.Place(ctx, 2, 100, nil)
	if err != nil || !reflect.DeepEqual(ids(got), []string{"small", "big"}) {
		t.Fatalf("two replicas: %v, %v; want spreading kept", ids(got), err)
	}
	// A preferred node that does not fit is not chosen.
	got, err = s.Place(ctx, 1, 5000, nil)
	if err != nil || ids(got)[0] != "big" {
		t.Fatalf("preferred node without room: %v, %v", ids(got), err)
	}
	// The preference never moves work onto a node that is out of the candidates.
	got, err = s.Place(ctx, 1, 100, []string{"big"})
	if err != nil || ids(got)[0] != "big" {
		t.Fatalf("pinned: %v, %v", ids(got), err)
	}
}

func TestPreferWithRegionsAndReservations(t *testing.T) {
	ns := nodes{
		{ID: "big", Region: "hk", MemoryMB: 16000, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "small", Region: "hk", MemoryMB: 4000, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "other", Region: "us", MemoryMB: 16000, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
	}
	ctx := scheduler.WithPrefer(scheduler.WithRegions(context.Background(), []string{"hk"}), []string{"small"})
	got, err := scheduler.New(ns, nil).Place(ctx, 1, 100, nil)
	if err != nil || ids(got)[0] != "small" {
		t.Fatalf("region placement: %v, %v", ids(got), err)
	}
	st := newMem(t, ns)
	s := scheduler.New(st.System(), nil)
	s.SetReservationStore(st)
	got, release, err := s.ReservePlace(scheduler.WithPrefer(context.Background(), []string{"small"}), 1, core.Resources{CPUMilli: 100, MemoryMB: 128}, nil, nil, false)
	if err != nil || ids(got)[0] != "small" {
		t.Fatalf("reserved placement: %v, %v", ids(got), err)
	}
	release("", nil)
}

func TestLowDiskIsATieBreakNotAFilter(t *testing.T) {
	ctx := context.Background()
	full := [2]int{100 << 10, 1 << 10}
	roomy := [2]int{100 << 10, 60 << 10}
	disk := map[string][2]int{"a": full, "b": roomy}
	// Two replicas keep spreading over both nodes although a is low.
	got, err := scheduler.New(workers("a", "b"), diskUsage{disk: disk}).Place(ctx, 2, 100, nil)
	if err != nil || !reflect.DeepEqual(sorted(ids(got)), []string{"a", "b"}) {
		t.Fatalf("Place: %v, %v; want one replica on each node", ids(got), err)
	}
	st := newMem(t, workers("a", "b"))
	s := scheduler.New(st.System(), diskUsage{disk: disk})
	s.SetReservationStore(st)
	got, release, err := s.ReservePlace(ctx, 2, core.Resources{CPUMilli: 100, MemoryMB: 128}, nil, nil, false)
	if err != nil || !reflect.DeepEqual(sorted(ids(got)), []string{"a", "b"}) {
		t.Fatalf("ReservePlace: %v, %v; want one replica on each node", ids(got), err)
	}
	release("", nil)
	// Regions keep spreading: the only node of the second region is low.
	ns := nodes{
		{ID: "a", Region: "hk", MemoryMB: 8192, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "b", Region: "us", MemoryMB: 8192, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
	}
	rctx := scheduler.WithRegions(ctx, []string{"hk", "us"})
	got, err = scheduler.New(ns, diskUsage{disk: map[string][2]int{"b": full, "a": roomy}}).Place(rctx, 2, 100, nil)
	if err != nil || !reflect.DeepEqual(sorted(ids(got)), []string{"a", "b"}) {
		t.Fatalf("regions: %v, %v; want both regions used", ids(got), err)
	}
}

func TestMemoryFitBeatsLowDiskAndPrefer(t *testing.T) {
	ctx := context.Background()
	full := [2]int{100 << 10, 1 << 10}
	roomy := [2]int{100 << 10, 60 << 10}
	ns := nodes{
		{ID: "a", MemoryMB: 8192, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "b", MemoryMB: 8192, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
	}
	usage := diskUsage{disk: map[string][2]int{"a": full, "b": roomy}, used: map[string]int{"b": 8000}}
	// b has a fine disk but 192 MB free; a is low with 8 GiB free for a 2 GiB copy.
	got, err := scheduler.New(ns, usage).Place(ctx, 1, 2048, nil)
	if err != nil || ids(got)[0] != "a" {
		t.Fatalf("Place: %v, %v; want the node with the memory", ids(got), err)
	}
	st := newMem(t, ns)
	s := scheduler.New(st.System(), usage)
	s.SetReservationStore(st)
	got, release, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 100, MemoryMB: 2048}, nil, nil, false)
	if err != nil || ids(got)[0] != "a" {
		t.Fatalf("ReservePlace: %v, %v; want the node with the memory", ids(got), err)
	}
	release("", nil)
	// Prefer does not beat memory fit in ReservePlace: a runs the service but has 2.7 GiB free,
	// b has 8 GiB, the copy needs 5 GiB.
	usage = diskUsage{used: map[string]int{"a": 8192 - 2700}}
	st = newMem(t, ns)
	s = scheduler.New(st.System(), usage)
	s.SetReservationStore(st)
	got, release, err = s.ReservePlace(scheduler.WithPrefer(ctx, []string{"a"}), 1, core.Resources{CPUMilli: 100, MemoryMB: 5120}, nil, nil, false)
	if err != nil || ids(got)[0] != "b" {
		t.Fatalf("prefer vs memory: %v, %v; want b", ids(got), err)
	}
	release("", nil)
	// With room on both, the preferred node still wins.
	got, release, err = s.ReservePlace(scheduler.WithPrefer(ctx, []string{"a"}), 1, core.Resources{CPUMilli: 100, MemoryMB: 1024}, nil, nil, false)
	if err != nil || ids(got)[0] != "a" {
		t.Fatalf("prefer with room: %v, %v; want a", ids(got), err)
	}
	release("", nil)
}

func sorted(s []string) []string { out := slices.Clone(s); slices.Sort(out); return out }

func TestBuildNodeAvoidsLowDiskAfterBuilderBeforeFreeMB(t *testing.T) {
	ctx := context.Background()
	full := [2]int{100 << 10, 1 << 10}
	roomy := [2]int{100 << 10, 60 << 10}

	// Between two workers (neither a builder), the roomy node wins even with less free RAM.
	ns := nodes{
		{ID: "w_big_full", Worker: true, MemoryMB: 16384, Status: core.NodeOnline},
		{ID: "w_small_roomy", Worker: true, MemoryMB: 4096, Status: core.NodeOnline},
	}
	s := scheduler.New(ns, diskUsage{disk: map[string][2]int{"w_big_full": full, "w_small_roomy": roomy}})
	if got, err := s.BuildNode(ctx, scheduler.BuildOpts{}); err != nil || got.ID != "w_small_roomy" {
		t.Fatalf("BuildNode workers = %s, %v; want w_small_roomy", got.ID, err)
	}

	// Between two builders, the roomy builder wins over a fuller builder with more RAM.
	bs := nodes{
		{ID: "b_big_full", Builder: true, MemoryMB: 16384, Status: core.NodeOnline},
		{ID: "b_small_roomy", Builder: true, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "w_huge_roomy", Worker: true, MemoryMB: 32768, Status: core.NodeOnline},
	}
	s = scheduler.New(bs, diskUsage{disk: map[string][2]int{"b_big_full": full, "b_small_roomy": roomy, "w_huge_roomy": roomy}})
	if got, err := s.BuildNode(ctx, scheduler.BuildOpts{}); err != nil || got.ID != "b_small_roomy" {
		t.Fatalf("BuildNode builders = %s, %v; want b_small_roomy", got.ID, err)
	}

	// Dedicated builder still takes precedence over a non-builder worker even if low disk.
	mixed := nodes{
		{ID: "b_full", Builder: true, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "w_roomy", Worker: true, MemoryMB: 16384, Status: core.NodeOnline},
	}
	s = scheduler.New(mixed, diskUsage{disk: map[string][2]int{"b_full": full, "w_roomy": roomy}})
	if got, err := s.BuildNode(ctx, scheduler.BuildOpts{}); err != nil || got.ID != "b_full" {
		t.Fatalf("BuildNode builder vs worker = %s, %v; want b_full", got.ID, err)
	}
}

func TestPlaceAndReservePlaceAgreeOnTieBreakAndTogetherNoStore(t *testing.T) {
	ctx := context.Background()
	full := [2]int{100 << 10, 1 << 10}
	roomy := [2]int{100 << 10, 60 << 10}
	ns := nodes{
		{ID: "z_fit_full", MemoryMB: 8192, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "a_nofit_roomy", MemoryMB: 512, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "m_fit_roomy", MemoryMB: 4096, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
		{ID: "b_fit_roomy_same", MemoryMB: 4096, CPUMilli: 4000, Worker: true, Status: core.NodeOnline},
	}
	u := diskUsage{disk: map[string][2]int{"z_fit_full": full, "a_nofit_roomy": roomy, "m_fit_roomy": roomy, "b_fit_roomy_same": roomy}}
	st := newMem(t, ns)
	s := scheduler.New(st.System(), u)
	s.SetReservationStore(st)

	// Tie-break order: count -> fit -> !lowDisk -> prefer -> free -> nodeID.
	// Replica 1: b_fit_roomy_same beats m_fit_roomy by nodeID; both beat z_fit_full by !lowDisk,
	// and z_fit_full beats a_nofit_roomy by fit.
	p, err := s.Place(ctx, 4, 1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, release, err := s.ReservePlace(ctx, 4, core.Resources{CPUMilli: 100, CPURequestMilli: 100, MemoryMB: 1024}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	release("", nil)
	want := []string{"b_fit_roomy_same", "m_fit_roomy", "z_fit_full", "a_nofit_roomy"}
	if !reflect.DeepEqual(ids(p), want) || !reflect.DeepEqual(ids(r), want) {
		t.Fatalf("Place=%v ReservePlace=%v want=%v", ids(p), ids(r), want)
	}

	// Without a reservation store, together && replicas > 1 checks combined memory (mem * replicas).
	noStore := scheduler.New(nodes{
		{ID: "small", MemoryMB: 1500, Worker: true, Status: core.NodeOnline},
		{ID: "big", MemoryMB: 4096, Worker: true, Status: core.NodeOnline},
	}, nil)
	got, rel, err := noStore.ReservePlace(scheduler.WithPrefer(ctx, []string{"small"}), 2, core.Resources{MemoryMB: 1024}, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	rel("", nil)
	if !reflect.DeepEqual(ids(got), []string{"big", "big"}) {
		t.Fatalf("together without store = %v, want [big big] (combined 2048 MB does not fit on small)", ids(got))
	}
}
