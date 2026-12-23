package scheduler

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestBuildNodePrefersIdleNodes(t *testing.T) {
	online := func(id string, mem, tier int, builder bool) core.Node {
		return core.Node{ID: id, MemoryMB: mem, CostTier: tier, Worker: true, Builder: builder, Status: core.NodeOnline}
	}
	for _, tt := range []struct {
		name     string
		nodes    nodes
		inFlight map[string]int
		want     string
	}{
		{"most free memory while idle", nodes{online("n1", 4000, 0, false), online("n2", 8000, 0, false)}, nil, "n2"},
		{"an idle node before a busy one with more memory", nodes{online("n1", 4000, 0, false), online("n2", 8000, 0, false)}, map[string]int{"n2": 1}, "n1"},
		{"fewer builds when all are busy", nodes{online("n1", 4000, 0, false), online("n2", 8000, 0, false)}, map[string]int{"n1": 1, "n2": 2}, "n1"},
		{"a busy builder before an idle worker", nodes{online("n1", 8000, 0, false), online("n2", 4000, 0, true)}, map[string]int{"n2": 3}, "n2"},
		{"a busy cheap node before an idle expensive one", nodes{online("n1", 8000, 2, false), online("n2", 4000, 1, false)}, map[string]int{"n2": 1}, "n2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, err := New(tt.nodes, nil).BuildNode(context.Background(), BuildOpts{InFlight: tt.inFlight})
			if err != nil || n.ID != tt.want {
				t.Fatalf("got %q, %v; want %q", n.ID, err, tt.want)
			}
		})
	}
}
