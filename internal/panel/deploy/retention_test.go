package deploy

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// After a deployment finishes, retention runs for its service and environment: with LogKeep 2
// the third deployment's success prunes the first one's logs, never the live one's.
func TestLogRetentionAfterDeploy(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.LogKeep = 2; c.LogSweep = -1 })
	ctx := context.Background()
	e.service("svc_web", nil)
	var ids []string
	for i := 0; i < 3; i++ {
		d := e.queue("svc_web", nil)
		e.wait(d.ID, core.DeployLive)
		e.settle()
		ids = append(ids, d.ID)
	}
	os := e.st.Org(e.org)
	deadline := time.Now().Add(5 * time.Second)
	for !e.dep(ids[0]).LogsPruned && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !e.dep(ids[0]).LogsPruned {
		t.Fatal("the oldest deployment kept its logs")
	}
	if ev, _ := os.DeployEvents(ctx, ids[0]); len(ev) != 0 {
		t.Fatalf("pruned deployment has %d events", len(ev))
	}
	for _, id := range ids[1:] {
		if d := e.dep(id); d.LogsPruned {
			t.Fatalf("deployment %s (%s) was pruned", id, d.Status)
		}
	}
}

// The sweep prunes across orgs, each through its own org store.
func TestSweepLogs(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.LogSweep = -1 })
	ctx := context.Background()
	e.service("svc_web", nil)
	_ = e.st.System().CreateOrg(ctx, &core.Org{ID: "org2"}, "usr2", nil)
	env2, _ := e.st.Org("org2").CreateProject(ctx, &core.Project{ID: "prj2"})
	_ = e.st.Org("org2").CreateService(ctx, &core.Service{ID: "svc_other", ProjectID: "prj2", Source: core.Source{Type: core.SourceImage, Image: "nginx"}})
	old := time.Now().Add(-6 * 24 * time.Hour)
	mk := func(org, svc, env, id string, st core.DeployStatus) {
		os := e.st.Org(org)
		if err := os.CreateDeployment(ctx, &core.Deployment{ID: id, ServiceID: svc, EnvironmentID: env, Status: st, CreatedAt: old}); err != nil {
			t.Fatal(err)
		}
		_ = os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: id, Message: "x"})
	}
	mk(e.org, "svc_web", e.env, "dep_old1", core.DeployFailed)
	mk("org2", "svc_other", env2.ID, "dep_old2", core.DeploySuperseded)
	mk("org2", "svc_other", env2.ID, "dep_live2", core.DeployLive)
	n, err := e.o.SweepLogs(ctx)
	if err != nil || n != 2 {
		t.Fatalf("sweep = %d, %v", n, err)
	}
	for org, id := range map[string]string{e.org: "dep_old1", "org2": "dep_old2"} {
		d, _ := e.st.Org(org).Deployment(ctx, id)
		if !d.LogsPruned {
			t.Fatalf("%s not pruned", id)
		}
	}
	if d, _ := e.st.Org("org2").Deployment(ctx, "dep_live2"); d.LogsPruned {
		t.Fatal("live deployment pruned")
	}
}
