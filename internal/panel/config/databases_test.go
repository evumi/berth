package config

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// fakeDatabases stands in for databases.Manager: only the pull request preview gets an entry.
type fakeDatabases struct {
	mu      sync.Mutex
	backend string
}

func (d *fakeDatabases) EnvDatabases(_ context.Context, org, project, env string) ([]*agentpb.EnvDatabase, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if org != "org1" || env != "env_pr1" {
		return nil, nil
	}
	return []*agentpb.EnvDatabase{{ServiceId: "svc_pg", Port: 7310, ResourceEnvironmentId: "env_resources_" + project,
		Backends: []*agentpb.DatabaseBackend{{Addr: d.backend, NodeId: "nA"}}}}, nil
}

// The gateway entries travel with the preview's config only; a new backend (failover in the
// scope) is a change the periodic sync pushes.
func TestSyncerCarriesDatabases(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	d := &fakeDatabases{backend: "100.64.0.1:32000"}
	f.sync.Databases = d
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org1", "i2", f.prev1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org2", "i3", f.prod2.ID, "nA", core.InstanceHealthy)
	f.sync.NodeConnected("nA", true)
	a := f.send.waitConfigs(t, "nA", 1)[0]
	for _, e := range a.GetUpsert() {
		if (e.GetEnvId() == f.prev1.ID) != (len(e.GetDatabases()) == 1) {
			t.Fatalf("database entries for %s: %v", e.GetEnvId(), e.GetDatabases())
		}
	}
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.send.configs("nA")); n != 1 {
		t.Fatalf("unchanged entries pushed again: %d", n)
	}
	d.mu.Lock()
	d.backend = "100.64.0.2:32001"
	d.mu.Unlock()
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	up := f.send.waitConfigs(t, "nA", 2)[1]
	if ids(up.GetUpsert()) != f.prev1.ID || up.GetUpsert()[0].GetDatabases()[0].GetBackends()[0].GetAddr() != "100.64.0.2:32001" {
		t.Fatalf("backend change: %v", up)
	}
}

// A container started in a preview gets the shared database hostnames; production none.
func TestAgentsSetDatabaseHosts(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.sync.NodeConnected("nA", true)
	f.send.waitConfigs(t, "nA", 1)
	hosts := func(_ context.Context, org, env string) ([]string, error) {
		if org == "org1" && env == "env_pr1" {
			return []string{"svc-pg.env-resources-prj1.berth.internal"}, nil
		}
		return nil, nil
	}
	ag := Agents{Inner: f.send, Service: f.svc, Sync: f.sync, PublicURL: "https://panel.example.com", DatabaseHosts: hosts}
	for _, c := range []struct{ inst, env, want string }{{"i1", f.prev1.ID, "svc-pg.env-resources-prj1.berth.internal"}, {"i2", f.prod1.ID, ""}} {
		f.instance(t, "org1", c.inst, c.env, "nA", core.InstanceStarting)
		run := &agentpb.RunContainer{InstanceId: c.inst, Network: "berth-" + c.env, Labels: map[string]string{"berth.org": "org1", "berth.env": c.env}}
		if _, err := ag.Send(ctx, "nA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}); err != nil {
			t.Fatal(err)
		}
		f.send.mu.Lock()
		sent := f.send.msgs["nA"][len(f.send.msgs["nA"])-1].GetRun()
		f.send.mu.Unlock()
		if got := strings.Join(sent.GetDatabaseHosts(), ","); got != c.want {
			t.Fatalf("%s: database hosts %q", c.env, got)
		}
	}
}
