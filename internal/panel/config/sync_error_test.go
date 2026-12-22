package config

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// brokenKV fails for one environment.
type brokenKV struct{ env string }

func (k *brokenKV) EnvKV(_ context.Context, _, _, env string) (*agentpb.EnvKV, error) {
	if env == k.env {
		return nil, errors.New("cannot open the KV password")
	}
	return nil, nil
}

// One environment whose entry cannot be built must not hold back the others of its node,
// nor be dropped from the agent's cache.
func TestSyncNodeIsolatesAFailingEnvironment(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	kv := &brokenKV{env: f.prod1.ID}
	f.sync.KV = kv
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org2", "i2", f.prod2.ID, "nA", core.InstanceHealthy)
	f.sync.mu.Lock()
	f.sync.init()
	f.sync.supported["nA"] = true
	f.sync.mu.Unlock()

	if err := f.sync.SyncNode(ctx, "nA"); err == nil {
		t.Fatal("the failure was not reported")
	}
	msgs := f.send.configs("nA")
	if len(msgs) != 1 || ids(msgs[0].GetUpsert()) != f.prod2.ID {
		t.Fatalf("full sync: %v", msgs)
	}
	if !msgs[0].GetPrune() || !slices.Contains(msgs[0].GetKeepEnvIds(), f.prod1.ID) {
		t.Fatalf("the failing environment is pruned: keep %v", msgs[0].GetKeepEnvIds())
	}

	// It is pushed once it builds again, and the healthy one is not sent twice.
	kv.env = ""
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	msgs = f.send.configs("nA")
	if len(msgs) != 2 || ids(msgs[1].GetUpsert()) != f.prod1.ID {
		t.Fatalf("recovered: %v", msgs)
	}

	// A later failure leaves what the agent has.
	kv.env = f.prod1.ID
	_ = f.sync.SyncNode(ctx, "nA")
	if n := len(f.send.configs("nA")); n != 2 {
		t.Fatalf("a failing entry changed the agent's cache: %v", f.send.configs("nA")[2:])
	}
}
