package config

import (
	"context"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// fakeQueues stands in for capabilities.Manager.EnvQueues.
type fakeQueues struct {
	mu          sync.Mutex
	concurrency int32
}

func (q *fakeQueues) EnvQueues(_ context.Context, org, project, env string) (*agentpb.EnvQueues, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if env != "env_prj1" {
		return nil, nil // queues off
	}
	return &agentpb.EnvQueues{Backend: "100.64.0.1:31000", User: "env-" + env, Password: "pw", Prefix: "e:" + env + ":",
		MessageKey: make([]byte, 32), SigningSecret: "bsk_x", QueuesEnabled: true,
		Queues: []*agentpb.QueueDef{{Name: "emails", Mode: "pull", Concurrency: q.concurrency}}}, nil
}

// The queues entry travels with the environment's config; a changed definition is a change
// the periodic sync pushes (so agents deliver with the panel down, from what they have).
func TestSyncerCarriesQueues(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	q := &fakeQueues{concurrency: 10}
	f.sync.Queues = q
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org1", "i2", f.prev1.ID, "nA", core.InstanceHealthy)
	f.sync.NodeConnected("nA", true)
	a := f.send.waitConfigs(t, "nA", 1)[0]
	for _, e := range a.GetUpsert() {
		if (e.GetEnvId() == f.prod1.ID) != (e.GetQueues() != nil) {
			t.Fatalf("queues entry for %s: %v", e.GetEnvId(), e.GetQueues())
		}
	}
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.send.configs("nA")); n != 1 {
		t.Fatalf("unchanged queues pushed again: %d", n)
	}
	q.mu.Lock()
	q.concurrency = 3
	q.mu.Unlock()
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	up := f.send.waitConfigs(t, "nA", 2)[1]
	if ids(up.GetUpsert()) != f.prod1.ID || up.GetUpsert()[0].GetQueues().GetQueues()[0].GetConcurrency() != 3 {
		t.Fatalf("definition change: %v", up)
	}
}
