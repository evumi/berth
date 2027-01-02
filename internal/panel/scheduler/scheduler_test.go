package scheduler

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type nodes []core.Node

func (n nodes) ListNodes(context.Context) ([]core.Node, error) { return n, nil }

type usage struct {
	down map[string]bool
	used map[string]int
	open map[string]string // node -> why its isolation is off
}

func (u usage) Connected(id string) bool { return !u.down[id] }
func (u usage) Isolation(id string) (bool, string) {
	why, off := u.open[id]
	return !off, why
}
func (u usage) MemoryUsedMB(id string) (int, bool) {
	v, ok := u.used[id]
	return v, ok
}

func node(id string, mem int, worker, ingress bool, st core.NodeStatus) core.Node {
	return core.Node{ID: id, MemoryMB: mem, Worker: worker, Ingress: ingress, Status: st}
}

func TestSpread(t *testing.T) {
	c := func(id string, free int) Candidate { return Candidate{Node: core.Node{ID: id}, FreeMB: free} }
	tests := []struct {
		name     string
		cands    []Candidate
		replicas int
		mem      int
		want     []string
		err      error
	}{
		{"no nodes", nil, 1, 100, nil, ErrNoNode},
		{"single node takes all", []Candidate{c("a", 4000)}, 3, 512, []string{"a", "a", "a"}, nil},
		{"spread across nodes", []Candidate{c("a", 4000), c("b", 3000), c("c", 2000)}, 3, 512, []string{"a", "b", "c"}, nil},
		{"most free first, then wrap", []Candidate{c("b", 1000), c("a", 4000)}, 3, 512, []string{"a", "b", "a"}, nil},
		{"never share when another fits", []Candidate{c("a", 4000), c("b", 600)}, 2, 512, []string{"a", "b"}, nil},
		{"spread beats fit on fewer copies", []Candidate{c("a", 4000), c("b", 100)}, 2, 512, []string{"a", "b"}, nil},
		{"fit breaks ties on equal copy count", []Candidate{c("a", 100), c("b", 600)}, 1, 512, []string{"b"}, nil},
		{"overcommit when nothing fits", []Candidate{c("a", 100), c("b", 200)}, 2, 512, []string{"b", "a"}, nil},
		{"tie broken by id", []Candidate{c("b", 1000), c("a", 1000)}, 1, 100, []string{"a"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Spread(tt.cands, tt.replicas, tt.mem)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOfflineSchedulingFencesPinnedPlacement(t *testing.T) {
	ctx := context.Background()
	for _, state := range []core.NodeOfflineState{core.NodeOfflineMoving, core.NodeOfflineDone, core.NodeOfflineFailed} {
		n := node("n", 8000, true, true, core.NodeOnline)
		n.OfflineState = state
		s := New(nodes{n}, nil)
		if _, err := s.Place(ctx, 1, 100, nil); !errors.Is(err, ErrNoNode) {
			t.Fatalf("state %s accepted ordinary work", state)
		}
		_, err := s.Place(ctx, 1, 100, []string{"n"})
		if state == core.NodeOfflineFailed && err != nil {
			t.Fatal("failed source must allow pinned rollback")
		}
		if state != core.NodeOfflineFailed && !errors.Is(err, ErrNoNode) {
			t.Fatalf("state %s bypassed fence via pin", state)
		}
		ing, err := s.IngressNodes(ctx)
		if err != nil || len(ing) != 1 {
			t.Fatal("connected ingress must keep receiving route updates")
		}
	}
}

func TestSchedulerFilters(t *testing.T) {
	ns := nodes{
		node("n1", 8000, true, true, core.NodeOnline),
		node("n2", 8000, true, false, core.NodeOnline),
		node("n3", 8000, true, false, core.NodeOffline),
		node("n4", 8000, false, true, core.NodeOnline),
		node("n5", 8000, true, true, core.NodeOnline), // store says online, stream is down
	}
	u := usage{down: map[string]bool{"n5": true}, used: map[string]int{"n1": 7000, "n2": 1000}}
	s := New(ns, u)
	ctx := context.Background()

	ws, err := s.Workers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, w := range ws {
		ids = append(ids, w.Node.ID)
	}
	if !reflect.DeepEqual(ids, []string{"n2", "n1"}) {
		t.Fatalf("workers = %v", ids)
	}
	b, err := s.BuildNode(ctx, BuildOpts{})
	if err != nil || b.ID != "n2" {
		t.Fatalf("build node = %v, %v", b.ID, err)
	}
	ing, _ := s.IngressNodes(ctx)
	if len(ing) != 2 || ing[0].ID != "n1" || ing[1].ID != "n4" {
		t.Fatalf("ingress = %v", ing)
	}
	placed, err := s.Place(ctx, 2, 512, nil)
	if err != nil || placed[0].ID != "n2" || placed[1].ID != "n1" {
		t.Fatalf("place = %v, %v", placed, err)
	}
	placed, err = s.Place(ctx, 2, 512, []string{"n1"})
	if err != nil || placed[0].ID != "n1" || placed[1].ID != "n1" {
		t.Fatalf("restricted place = %v, %v", placed, err)
	}
	s.SetExclude(func(id string) bool { return id == "n2" })
	if b, _ := s.BuildNode(ctx, BuildOpts{}); b.ID != "n1" {
		t.Fatalf("excluded node chosen: %v", b.ID)
	}
	// Excluded (e.g. not mesh-ready) ingress nodes still get route pushes while connected.
	s.SetExclude(func(id string) bool { return id == "n2" || id == "n4" })
	if ing, _ := s.IngressNodes(ctx); len(ing) != 2 || ing[1].ID != "n4" {
		t.Fatalf("ingress with exclude = %v", ing)
	}
	if _, err := New(nodes{}, nil).BuildNode(ctx, BuildOpts{}); !errors.Is(err, ErrNoNode) {
		t.Fatalf("want ErrNoNode, got %v", err)
	}
}

func TestSchedulableExcludesCordoned(t *testing.T) {
	tests := []struct {
		name string
		node core.Node
		want bool
	}{
		{"online worker", core.Node{ID: "w", Worker: true, Status: core.NodeOnline}, true},
		{"cordoned worker", core.Node{ID: "w", Worker: true, Cordoned: true, Status: core.NodeOnline}, false},
		{"builder only", core.Node{ID: "b", Builder: true, Status: core.NodeOnline}, false},
		{"offline worker", core.Node{ID: "w", Worker: true, Status: core.NodeOffline}, false},
	}
	s := New(nodes{}, nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := s.Schedulable(tt.node); got != tt.want {
				t.Fatalf("Schedulable = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestBuildNodeChoice(t *testing.T) {
	online := core.NodeOnline
	tests := []struct {
		name  string
		nodes []core.Node
		usage usage
		opts  BuildOpts
		want  string
		err   error
	}{
		{
			name: "builder beats worker with more memory",
			nodes: []core.Node{
				{ID: "w", Worker: true, MemoryMB: 8000, Status: online},
				{ID: "b", Worker: true, Builder: true, MemoryMB: 4000, Status: online},
			},
			usage: usage{used: map[string]int{"b": 3000}},
			want:  "b",
		},
		{
			name: "cordoned builder is skipped",
			nodes: []core.Node{
				{ID: "w", Worker: true, MemoryMB: 8000, Status: online},
				{ID: "b", Worker: true, Builder: true, Cordoned: true, MemoryMB: 4000, Status: online},
			},
			want: "w",
		},
		{
			name: "offline builder is skipped",
			nodes: []core.Node{
				{ID: "w", Worker: true, MemoryMB: 8000, Status: online},
				{ID: "b", Worker: true, Builder: true, MemoryMB: 4000, Status: core.NodeOffline},
			},
			want: "w",
		},
		{
			name: "builder only node is used without NeedWorker",
			nodes: []core.Node{
				{ID: "b", Builder: true, MemoryMB: 4000, Status: online},
			},
			want: "b",
		},
		{
			name: "NeedWorker skips builder only node",
			nodes: []core.Node{
				{ID: "b", Builder: true, MemoryMB: 4000, Status: online},
			},
			opts: BuildOpts{NeedWorker: true},
			err:  ErrNoNode,
		},
		{
			name: "NeedWorker picks a worker over a builder",
			nodes: []core.Node{
				{ID: "b", Builder: true, MemoryMB: 8000, Status: online},
				{ID: "w", Worker: true, MemoryMB: 4000, Status: online},
			},
			opts: BuildOpts{NeedWorker: true},
			want: "w",
		},
		{
			name: "AllowCordoned counts a cordoned worker",
			nodes: []core.Node{
				{ID: "w", Worker: true, Cordoned: true, MemoryMB: 4000, Status: online},
			},
			opts: BuildOpts{NeedWorker: true, AllowCordoned: true},
			want: "w",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(nodes(tt.nodes), tt.usage)
			got, err := s.BuildNode(context.Background(), tt.opts)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			if got.ID != tt.want {
				t.Fatalf("node = %q, want %q", got.ID, tt.want)
			}
		})
	}
}

func TestWorkerArchs(t *testing.T) {
	online := core.NodeOnline
	ns := nodes{
		{ID: "a1", Worker: true, Arch: "arm64", Status: online},
		{ID: "a2", Worker: true, Arch: "amd64", Status: online},
		{ID: "a3", Worker: true, Arch: "arm64", Status: online},
		{ID: "unknown", Worker: true, Status: online},
		{ID: "cordoned", Worker: true, Cordoned: true, Arch: "riscv64", Status: online},
		{ID: "builder", Builder: true, Arch: "s390x", Status: online},
	}
	got, err := New(ns, nil).WorkerArchs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"amd64", "arm64"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("archs = %v, want %v", got, want)
	}
}

func TestArchNodes(t *testing.T) {
	online := core.NodeOnline
	tests := []struct {
		name  string
		arch  string
		nodes nodes
		want  []string
	}{
		{
			name:  "no arch means no restriction",
			arch:  "",
			nodes: nodes{{ID: "a", Worker: true, Arch: "amd64", Status: online}},
			want:  nil,
		},
		{
			name: "uniform workers need no restriction",
			arch: "amd64",
			nodes: nodes{
				{ID: "a", Worker: true, Arch: "amd64", Status: online},
				{ID: "b", Worker: true, Arch: "amd64", Status: online},
			},
			want: nil,
		},
		{
			name: "mixed workers list the ones that can run it",
			arch: "amd64",
			nodes: nodes{
				{ID: "a", Worker: true, Arch: "amd64", Status: online},
				{ID: "b", Worker: true, Arch: "arm64", Status: online},
				{ID: "c", Worker: true, Status: online},
				{ID: "d", Worker: true, Arch: "amd64", Cordoned: true, Status: online},
			},
			want: []string{"a", "c"},
		},
		{
			name: "no matching worker gives an empty list",
			arch: "amd64",
			nodes: nodes{
				{ID: "b", Worker: true, Arch: "arm64", Status: online},
			},
			want: []string{},
		},
		{
			name: "no schedulable worker is not an arch restriction",
			arch: "amd64",
			nodes: nodes{
				{ID: "b", Worker: true, Arch: "arm64", Cordoned: true, Status: online},
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New(tt.nodes, nil).ArchNodes(context.Background(), tt.arch)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ArchNodes = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestPlaceCordonedOnlyWhenPinned(t *testing.T) {
	ns := nodes{
		{ID: "pinned", Worker: true, Cordoned: true, MemoryMB: 8000, Status: core.NodeOnline},
	}
	s := New(ns, nil)
	ctx := context.Background()
	tests := []struct {
		name string
		only []string
		want []string
		err  error
	}{
		{"pinned cordoned node is used", []string{"pinned"}, []string{"pinned"}, nil},
		{"cordoned node is never a free choice", nil, nil, ErrNoNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			placed, err := s.Place(ctx, 1, 512, tt.only)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			var ids []string
			for _, n := range placed {
				ids = append(ids, n.ID)
			}
			if !reflect.DeepEqual(ids, tt.want) {
				t.Fatalf("placed = %v, want %v", ids, tt.want)
			}
		})
	}
}

type isolationUsage struct {
	usage
	capable map[string]bool
}

func (u isolationUsage) PreviewBuildIsolation(id string) bool { return u.capable[id] }

func TestPreviewBuildMixedFleet(t *testing.T) {
	old := node("old", 8192, true, false, core.NodeOnline)
	old.Builder = true
	modern := node("modern", 1024, true, false, core.NodeOnline)
	for _, tt := range []struct {
		name    string
		capable map[string]bool
		preview bool
		want    string
	}{
		{"production keeps legacy builder", nil, false, "old"},
		{"preview skips preferred legacy builder", map[string]bool{"modern": true}, true, "modern"},
		{"preview refuses legacy fleet", nil, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := New(nodes{old, modern}, isolationUsage{capable: tt.capable})
			got, err := s.BuildNode(context.Background(), BuildOpts{Preview: tt.preview})
			if tt.want == "" {
				if !errors.Is(err, ErrNoNode) || !strings.Contains(err.Error(), "upgrade") {
					t.Fatalf("%v", err)
				}
				return
			}
			if err != nil || got.ID != tt.want {
				t.Fatalf("got %s, %v", got.ID, err)
			}
		})
	}
	if _, err := New(nodes{modern}, nil).BuildNode(context.Background(), BuildOpts{Preview: true}); err == nil {
		t.Fatal("missing capability provider allowed preview")
	}
}

// A node whose containers are not isolated gets no user code, pinned or not, and the error says
// which node and why instead of claiming none is online.
func TestIsolationFailsClosed(t *testing.T) {
	ns := nodes{
		{ID: "n1", Name: "us", MemoryMB: 4096, Worker: true, Status: core.NodeOnline},
		{ID: "n2", Name: "hk", MemoryMB: 8192, Worker: true, Status: core.NodeOnline},
	}
	ctx := context.Background()
	s := New(ns, usage{open: map[string]string{"n2": "DOCKER-USER chain is missing"}})
	got, err := s.Place(ctx, 2, 512, nil)
	if err != nil || len(got) != 2 || got[0].ID != "n1" || got[1].ID != "n1" {
		t.Fatalf("placement %v, %v", got, err)
	}
	if s.Schedulable(ns[1]) {
		t.Fatal("open node schedulable")
	}
	if _, err := s.Place(ctx, 1, 512, []string{"n2"}); !errors.Is(err, ErrNotIsolated) || !errors.Is(err, ErrNoNode) || !strings.Contains(err.Error(), "hk: DOCKER-USER chain is missing") {
		t.Fatalf("pinned to the open node: %v", err)
	}
	if b, err := s.BuildNode(ctx, BuildOpts{}); err != nil || b.ID != "n1" {
		t.Fatalf("build node %v, %v", b, err)
	}
	s = New(ns, usage{open: map[string]string{"n1": "", "n2": "x"}})
	if _, err := s.BuildNode(ctx, BuildOpts{}); !errors.Is(err, ErrNotIsolated) || !strings.Contains(err.Error(), "us: isolation rules are not in force") {
		t.Fatalf("build: %v", err)
	} else {
		var ni *NotIsolatedError
		if !errors.As(err, &ni) || !errors.Is(err, ErrNoNode) || !slices.Equal(ni.Nodes, []string{"hk: x", "us: isolation rules are not in force"}) {
			t.Fatalf("refused nodes: %#v", err)
		}
	}
	s = New(ns, usage{down: map[string]bool{"n1": true, "n2": true}})
	if _, err := s.Place(ctx, 1, 512, nil); errors.Is(err, ErrNotIsolated) || !errors.Is(err, ErrNoNode) {
		t.Fatalf("offline nodes: %v", err)
	}
}
