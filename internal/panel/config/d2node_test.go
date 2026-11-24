package config

import (
	"context"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// fakeNodeD2 is a D2Source that routes per node (d2.Manager.EnvD2On).
type fakeNodeD2 struct {
	mu      sync.Mutex
	backend map[string]string // node -> backend ("" key: the node-less default)
}

func (d *fakeNodeD2) EnvD2(ctx context.Context, org, project, env string) (*agentpb.EnvD2, error) {
	return d.EnvD2On(ctx, org, project, env, "")
}

func (d *fakeNodeD2) EnvD2On(_ context.Context, _, _, env, node string) (*agentpb.EnvD2, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if env != "env_prj1" {
		return nil, nil
	}
	b := d.backend[node]
	if b == "" {
		b = d.backend[""]
	}
	return &agentpb.EnvD2{Backend: b, NodeId: "n", ResourceEnvironmentId: env}, nil
}

// Two nodes of one environment get the D2 backend nearest each of them, and a change of that
// choice (a replica coming up on a node) is pushed to that node only.
func TestSyncerPushesTheNearestD2BackendPerNode(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	d2 := &fakeNodeD2{backend: map[string]string{"": "10.0.0.1:20000", "nB": "10.0.0.2:20001"}}
	f.sync.D2 = d2
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org1", "i2", f.prod1.ID, "nB", core.InstanceHealthy)
	f.sync.NodeConnected("nA", true)
	f.sync.NodeConnected("nB", true)
	backend := func(node string, n int) string {
		t.Helper()
		ups := f.send.waitConfigs(t, node, n)[n-1].GetUpsert()
		if len(ups) != 1 {
			t.Fatalf("%s pushed %v", node, ups)
		}
		return ups[0].GetD2().GetBackend()
	}
	if a, b := backend("nA", 1), backend("nB", 1); a != "10.0.0.1:20000" || b != "10.0.0.2:20001" {
		t.Fatalf("nA got %s, nB got %s: each node needs its own nearest backend", a, b)
	}
	d2.mu.Lock()
	d2.backend["nA"] = "10.0.0.3:20002" // a replica came up near nA
	d2.mu.Unlock()
	for _, n := range []string{"nA", "nB"} {
		if err := f.sync.SyncNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if got := backend("nA", 2); got != "10.0.0.3:20002" {
		t.Fatalf("nA after the change: %s", got)
	}
	if n := len(f.send.configs("nB")); n != 1 {
		t.Fatalf("nB was pushed again (%d) for a change that is not its own", n)
	}
}
