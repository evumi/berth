package config

import (
	"context"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// fakeKV stands in for capabilities.Manager.EnvKV.
type fakeKV struct {
	mu      sync.Mutex
	backend string
}

func (k *fakeKV) EnvKV(_ context.Context, org, project, env string) (*agentpb.EnvKV, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if env != "env_prj1" {
		return nil, nil // kv off
	}
	return &agentpb.EnvKV{Backend: k.backend, User: "env-" + env, Password: "pw", Prefix: "e:" + env + ":"}, nil
}

// The kv entry travels with the environment's config; a new Valkey address is a change the
// periodic sync pushes.
func TestSyncerCarriesKV(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	kv := &fakeKV{backend: "100.64.0.1:31000"}
	f.sync.KV = kv
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org1", "i2", f.prev1.ID, "nA", core.InstanceHealthy)
	f.sync.NodeConnected("nA", true)
	a := f.send.waitConfigs(t, "nA", 1)[0]
	for _, e := range a.GetUpsert() {
		switch e.GetEnvId() {
		case f.prod1.ID:
			if e.GetKv().GetBackend() != "100.64.0.1:31000" || e.GetKv().GetPrefix() != "e:env_prj1:" {
				t.Fatalf("kv entry %v", e.GetKv())
			}
		default:
			if e.GetKv() != nil {
				t.Fatalf("kv entry for %s: %v", e.GetEnvId(), e.GetKv())
			}
		}
	}
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.send.configs("nA")); n != 1 {
		t.Fatalf("unchanged kv pushed again: %d", n)
	}
	kv.mu.Lock()
	kv.backend = "100.64.0.2:32000"
	kv.mu.Unlock()
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	up := f.send.waitConfigs(t, "nA", 2)[1]
	if ids(up.GetUpsert()) != f.prod1.ID || up.GetUpsert()[0].GetKv().GetBackend() != "100.64.0.2:32000" {
		t.Fatalf("backend change: %v", up)
	}
}
