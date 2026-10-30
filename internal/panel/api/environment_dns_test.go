package api

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"strings"
	"testing"
)

func testServiceHostname(t *testing.T, h *harness, org, service, environment string) string {
	t.Helper()
	e, err := h.db.Org(org).Environment(context.Background(), environment)
	if err != nil {
		t.Fatal(err)
	}
	return e.ServiceHostname(service)
}

func TestDatabaseDNSUpgradeKeepsExistingLinksUsable(t *testing.T) {
	ctx := context.Background()
	h, w, _ := p2Harness(t)
	os := h.db.Org(w.orgA)
	env, err := os.Environment(ctx, w.prod)
	must(t, err)
	var db databaseView
	root := "/orgs/" + w.orgA
	w.owner.must(201, "POST", root+"/projects/"+w.project+"/services", map[string]any{"name": "upgrade-cache", "source": map[string]any{"type": "database", "database_kind": "redis"}}, &db)
	node := &core.Node{ID: "nod_upgrade", Status: core.NodeOnline, Worker: true}
	must(t, h.db.System().UpsertNode(ctx, node))
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	old := &core.Instance{DeploymentID: dep.ID, NodeID: node.ID, State: core.InstanceHealthy, ContainerID: "old"}
	must(t, os.CreateInstance(ctx, old))
	legacy, short := core.ServiceHostname(db.ID, env.ID), env.ServiceHostname(db.ID)
	check := func(want string) {
		t.Helper()
		w.owner.must(200, "POST", root+"/services/"+db.ID+"/links", map[string]string{"service_id": w.svc}, nil)
		vars, _, err := h.box.Resolve(ctx, os, w.prod, w.svc)
		must(t, err)
		if !strings.Contains(vars["REDIS_URL"], "@"+want+":6379/") {
			t.Fatal("link selected an unavailable DNS endpoint")
		}
		var cv connectionView
		w.owner.must(200, "GET", root+"/services/"+db.ID+"/connection", nil, &cv)
		if cv.Internal.Host != want {
			t.Fatalf("connection host %s want %s", cv.Internal.Host, want)
		}
	}
	check(legacy) // panel upgraded, old agent and old database container
	node.ShortEnvironmentDNS = true
	must(t, h.db.System().UpsertNode(ctx, node))
	check(legacy) // upgraded agent does not retroactively change container aliases
	fresh := &core.Instance{DeploymentID: dep.ID, NodeID: node.ID, State: core.InstanceHealthy, ContainerID: "new", DNSCode: env.DNSCode}
	must(t, os.CreateInstance(ctx, fresh))
	check(legacy) // mixed old/new endpoints during rolling database update
	old.State = core.InstanceStopped
	must(t, os.UpdateInstance(ctx, old))
	check(short)
	// A source-node proxy still running the old agent must block short endpoints too.
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_old_source", Worker: true, Status: core.NodeOnline}))
	check(legacy)
}

func TestDatabaseConnectionReadyTracksOnlyHealthyInstancesInEnvironment(t *testing.T) {
	ctx := context.Background()
	h, w, _ := p2Harness(t)
	os := h.db.Org(w.orgA)
	root := "/orgs/" + w.orgA
	var db databaseView
	w.owner.must(201, "POST", root+"/projects/"+w.project+"/services", map[string]any{"name": "ready-cache", "source": map[string]any{"type": "database", "database_kind": "redis"}}, &db)
	check := func(environment string, want bool) {
		t.Helper()
		var cv connectionView
		w.owner.must(200, "GET", root+"/services/"+db.ID+"/connection?environment="+environment, nil, &cv)
		if cv.Internal.Ready != want {
			t.Fatalf("ready = %v, want %v", cv.Internal.Ready, want)
		}
	}
	check(w.prod, false)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Status: core.DeployStarting}
	must(t, os.CreateDeployment(ctx, dep))
	instance := &core.Instance{DeploymentID: dep.ID, NodeID: "nod_ready", State: core.InstanceStarting, ContainerID: "ready-cache"}
	must(t, os.CreateInstance(ctx, instance))
	check(w.prod, false)
	instance.State = core.InstanceHealthy
	must(t, os.UpdateInstance(ctx, instance))
	check(w.prod, false)
	must(t, os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployStarting, core.DeployLive, "", h.s.now()))
	check(w.prod, true)
	check(w.preview, false)
	instance.State = core.InstanceStopped
	must(t, os.UpdateInstance(ctx, instance))
	check(w.prod, false)
}
