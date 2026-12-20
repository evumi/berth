package panelmove

import (
	"context"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// retiringList is an endpoint list with the retired list next to it (agentsrv.Server).
type retiringList struct {
	memList
	retired []string
}

func (l *retiringList) AgentRetiredEndpoints(context.Context) ([]string, error) {
	return slices.Clone(l.retired), nil
}
func (l *retiringList) SetAgentRetiredEndpoints(_ context.Context, a []string) ([]string, error) {
	l.retired = slices.Clone(a)
	return a, nil
}

// Closing a move takes the old machine's addresses out of what agents dial. The shape is the
// 2026-11-26 move: the old panel at 203.0.113.96, the new one on the node 198.51.100.189
// (mesh 100.64.0.4), and worker units that still say --panel 203.0.113.96:7001.
func TestCompleteRetiresTheOldPanelAddresses(t *testing.T) {
	ctx := context.Background()
	oldNode := core.Node{ID: "node_old", PublicIP: "203.0.113.96", BackendIP: "100.64.0.1"}
	target := core.Node{ID: "node_new", PublicIP: "198.51.100.189", BackendIP: "100.64.0.4"}
	tests := []struct {
		name        string
		live        []string
		wantLive    []string
		wantRetired []string
	}{
		{"old public address listed, a name kept",
			[]string{"203.0.113.96:7001", "panel.example.com:7001", "100.64.0.4:7001"},
			[]string{"panel.example.com:7001", "100.64.0.4:7001"},
			[]string{"203.0.113.96:7001", "100.64.0.1:7001"}},
		{"old address on another port is retired too",
			[]string{"203.0.113.96:17001", "100.64.0.4:7001"},
			[]string{"100.64.0.4:7001"},
			[]string{"203.0.113.96:17001", "203.0.113.96:7001", "100.64.0.1:7001"}},
		{"not listed: the flag's address is still retired",
			[]string{"100.64.0.4:7001"},
			[]string{"100.64.0.4:7001"},
			[]string{"203.0.113.96:7001", "100.64.0.1:7001"}},
		{"nothing else to dial: the list is left alone",
			[]string{"203.0.113.96:7001"},
			[]string{"203.0.113.96:7001"},
			nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eps := &retiringList{memList: memList{list: slices.Clone(tc.live)}}
			m := New(Config{DataDir: t.TempDir(), Epoch: 2, Settings: memSettings{}, Endpoints: eps, Backends: &memList{}, GRPCPort: 7001,
				Nodes:         func(context.Context) ([]core.Node, error) { return []core.Node{oldNode, target}, nil },
				IsControlNode: func(n core.Node) bool { return n.ID == oldNode.ID }, Connected: func(string) bool { return true }})
			hosts := m.sourceHosts(ctx, &target)
			if !slices.Equal(hosts, []string{"203.0.113.96", "100.64.0.1"}) {
				t.Fatalf("source hosts %v", hosts)
			}
			s := &State{ID: "pmv_1", TargetNodeID: target.ID, GRPCEndpoint: "100.64.0.4:7001", TargetPublicIP: target.PublicIP,
				Phase: PhasePromoted, SourceEpoch: 1, SourceHosts: hosts}
			if err := m.save(ctx, s); err != nil {
				t.Fatal(err)
			}
			if err := m.Complete(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(eps.list, tc.wantLive) {
				t.Errorf("live %v, want %v", eps.list, tc.wantLive)
			}
			if !slices.Equal(eps.retired, tc.wantRetired) {
				t.Errorf("retired %v, want %v", eps.retired, tc.wantRetired)
			}
		})
	}
}

// A move begun by a panel without SourceHosts (an older version) closes as before, and so does
// one whose endpoint list cannot hold retired addresses.
func TestCompleteWithoutSourceHosts(t *testing.T) {
	ctx := context.Background()
	eps := &retiringList{memList: memList{list: []string{"203.0.113.96:7001", "100.64.0.4:7001"}}}
	plain := &memList{list: []string{"203.0.113.96:7001", "100.64.0.4:7001"}}
	for _, e := range []Endpoints{eps, plain} {
		m := New(Config{DataDir: t.TempDir(), Epoch: 2, Settings: memSettings{}, Endpoints: e, Backends: &memList{}, GRPCPort: 7001})
		s := &State{ID: "pmv_1", GRPCEndpoint: "100.64.0.4:7001", Phase: PhasePromoted, SourceEpoch: 1}
		if e == Endpoints(plain) {
			s.SourceHosts = []string{"203.0.113.96"}
		}
		if err := m.save(ctx, s); err != nil {
			t.Fatal(err)
		}
		if err := m.Complete(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(eps.retired) != 0 || len(eps.list) != 2 || len(plain.list) != 2 {
		t.Fatalf("lists changed: %v %v %v", eps.list, eps.retired, plain.list)
	}
}

// The target's own addresses are never the source's, even when the node table says both.
func TestSourceHostsSkipTargetAndNames(t *testing.T) {
	target := core.Node{ID: "node_new", PublicIP: "198.51.100.189", BackendIP: "100.64.0.4"}
	ctl := core.Node{ID: "node_old", PublicIP: "198.51.100.189", BackendIP: "127.0.0.1", PublicAddress: "panel.example.com"}
	m := New(Config{DataDir: t.TempDir(), Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{},
		Nodes:         func(context.Context) ([]core.Node, error) { return []core.Node{ctl, target}, nil },
		IsControlNode: func(n core.Node) bool { return n.ID == ctl.ID }})
	if got := m.sourceHosts(context.Background(), &target); len(got) != 0 {
		t.Fatalf("source hosts %v", got)
	}
}

// The nodes get the new panel's public address next to its mesh one: the stream runs over the
// mesh, and a node whose only other address is the old machine's has nothing to fall back to
// when the mesh path between regions drops.
func TestEndpointsWithNewPanel(t *testing.T) {
	full := []string{"a:1", "b:1", "c:1", "d:1", "e:1", "f:1", "g:1"}
	tests := []struct {
		name string
		s    State
		want []string
	}{
		{"mesh then public", State{PreviousEndpoints: []string{"203.0.113.96:7001"}, GRPCEndpoint: "100.64.0.4:7001", GRPCPublicEndpoint: "198.51.100.189:7001"},
			[]string{"203.0.113.96:7001", "100.64.0.4:7001", "198.51.100.189:7001"}},
		{"no public address", State{GRPCEndpoint: "100.64.0.4:7001"}, []string{"100.64.0.4:7001"}},
		{"already listed", State{PreviousEndpoints: []string{"198.51.100.189:7001"}, GRPCEndpoint: "100.64.0.4:7001", GRPCPublicEndpoint: "198.51.100.189:7001"},
			[]string{"198.51.100.189:7001", "100.64.0.4:7001"}},
		{"a full list keeps the mesh address", State{PreviousEndpoints: full, GRPCEndpoint: "100.64.0.4:7001", GRPCPublicEndpoint: "198.51.100.189:7001"},
			append(slices.Clone(full), "100.64.0.4:7001")},
	}
	for _, tc := range tests {
		if got := tc.s.endpointsWithNewPanel(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
