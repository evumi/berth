package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/placement"
)

type fakeMigrator struct {
	fakeNodeOffline
	calls []string
	err   error
}

type fakeNodeOffline struct{}

func (fakeNodeOffline) TakeNodeOffline(context.Context, string) error { return nil }
func (fakeNodeOffline) BringNodeOnline(context.Context, string) error { return nil }

func (f *fakeMigrator) MigrateService(_ context.Context, org, svc, env, node, by string) (*core.ServiceMigration, error) {
	f.calls = append(f.calls, strings.Join([]string{org, svc, env, node}, "|"))
	if f.err != nil {
		return nil, f.err
	}
	return &core.ServiceMigration{ID: "mig_1", OrgID: org, ServiceID: svc, EnvironmentID: env, FromNodeID: "nod_hk1", ToNodeID: node,
		State: core.MigrationMoving, CreatedBy: by, Volumes: []string{}}, nil
}

func TestServiceNodeMigrationAPI(t *testing.T) {
	ctx := context.Background()
	mig := &fakeMigrator{}
	h := newHarness(t, func(d *Deps) { d.NodeOffline = mig })
	w := setupWorld(t, h)
	regionNodes(t, h)
	path := "/orgs/" + w.orgA + "/services/" + w.svc + "/node-migrations"
	svc, err := h.db.Org(w.orgA).Service(ctx, w.svc)
	must(t, err)
	svc.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	must(t, h.db.Org(w.orgA).UpdateService(ctx, svc))
	must(t, h.db.Org(w.orgA).SetVolumeNode(ctx, w.svc, w.prod, "nod_hk1"))

	// Members never see the platform's nodes or move a service between them.
	member := h.login("member@example.com", "member password")
	member.must(403, "GET", path, nil, nil)
	member.must(403, "POST", path, map[string]any{"node_id": "nod_us1", "confirm": svc.Name}, nil)

	var v serviceMigrationsView
	w.owner.must(200, "GET", path, nil, &v)
	if v.EnvironmentID != w.prod || !v.HasVolumes || v.VolumeNodeID != "nod_hk1" || v.RetentionHours != 72 || len(v.Migrations) != 0 || len(v.Nodes) != 3 {
		t.Fatalf("%+v", v)
	}
	for _, n := range v.Nodes {
		if n.Current != (n.ID == "nod_hk1") || n.Eligible == n.Current {
			t.Fatalf("node %+v", n)
		}
	}

	// The service stops for the copy: the request must repeat its name and choose a node.
	w.owner.must(422, "POST", path, map[string]any{"node_id": "nod_us1"}, nil)
	w.owner.must(422, "POST", path, map[string]any{"node_id": "nod_us1", "confirm": "something else"}, nil)
	w.owner.must(422, "POST", path, map[string]any{"confirm": svc.Name}, nil)
	w.owner.must(404, "POST", path, map[string]any{"node_id": "nod_us1", "confirm": svc.Name, "environment_id": "env_none"}, nil)
	if len(mig.calls) != 0 {
		t.Fatalf("a refused request reached the orchestrator: %v", mig.calls)
	}

	var m core.ServiceMigration
	w.owner.must(202, "POST", path, map[string]any{"node_id": "nod_us1", "confirm": svc.Name}, &m)
	if m.ID != "mig_1" || m.ToNodeID != "nod_us1" || m.CreatedBy == "" || len(mig.calls) != 1 || mig.calls[0] != w.orgA+"|"+w.svc+"|"+w.prod+"|nod_us1" {
		t.Fatalf("%+v calls %v", m, mig.calls)
	}

	// The orchestrator's reason reaches the admin instead of a generic conflict.
	mig.err = fmt.Errorf("node us-1 is cordoned: %w", core.ErrConflict)
	r := w.owner.do("POST", path, map[string]any{"node_id": "nod_us1", "confirm": svc.Name})
	var e apiError
	r.json(t, &e)
	if r.status != 409 || e.Error.Message != "node us-1 is cordoned" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	mig.err = errors.New("boom")
	w.owner.must(500, "POST", path, map[string]any{"node_id": "nod_us1", "confirm": svc.Name}, nil)

	// The list shows this environment's migrations, newest first.
	os := h.db.Org(w.orgA)
	at := time.Now().UTC()
	must(t, os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_a", ServiceID: w.svc, EnvironmentID: w.prod, FromNodeID: "nod_sg1", ToNodeID: "nod_hk1",
		State: core.MigrationDone, CreatedAt: at.Add(-time.Hour), FinishedAt: at.Add(-time.Hour), SourceCleanupAt: at.Add(71 * time.Hour), Volumes: []string{"berth-x"}}))
	must(t, os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_b", ServiceID: w.svc, EnvironmentID: w.preview, FromNodeID: "nod_sg1", ToNodeID: "nod_hk1",
		State: core.MigrationFailed, CreatedAt: at}))
	w.owner.must(200, "GET", path, nil, &v)
	if len(v.Migrations) != 1 || v.Migrations[0].ID != "mig_a" || v.Migrations[0].SourceCleanupAt.IsZero() {
		t.Fatalf("%+v", v.Migrations)
	}
}

// Where a service's hostnames point matters once it runs somewhere else: the move's node list
// says which hostnames would be served across regions from each node, and the domain's DNS
// targets put the ingress nearest to the service first.
func TestMoveAndTargetsSayWhereDNSPoints(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(d *Deps) { d.NodeOffline = &fakeMigrator{} })
	w := setupWorld(t, h)
	regionNodes(t, h)
	// Ingress nodes in hk and us-west; sg has none.
	for id, ip := range map[string]string{"nod_hk1": "203.0.113.2", "nod_us1": "203.0.113.1"} {
		n, err := h.db.System().Node(ctx, id)
		must(t, err)
		n.Ingress, n.PublicIP = true, ip
		must(t, h.db.System().UpsertNode(ctx, n))
	}
	os := h.db.Org(w.orgA)
	svc, err := os.Service(ctx, w.svc)
	must(t, err)
	svc.Public, svc.Volumes = true, []core.Volume{{Name: "data", MountPath: "/data"}}
	must(t, os.UpdateService(ctx, svc))
	must(t, os.SetVolumeNode(ctx, w.svc, w.prod, "nod_hk1"))
	// The hostname points to the hk ingress, where the service runs now.
	must(t, os.(interface {
		UpdateDomainDNS(context.Context, string, *core.DomainDNS) error
	}).UpdateDomainDNS(ctx, w.domain, &core.DomainDNS{Status: core.DomainDNSValid, CheckedAt: time.Now().UTC(),
		Expected: []core.DomainDNSRecord{}, Found: []core.DomainDNSRecord{{Type: "A", Value: "203.0.113.2"}}}))
	must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: w.dep, ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "nod_hk1", State: core.InstanceHealthy, Weight: 1}))

	var v serviceMigrationsView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/node-migrations", nil, &v)
	by := map[string]migrationNode{}
	for _, n := range v.Nodes {
		by[n.ID] = n
		if n.DNSCrossRegion == nil || n.DNSRecommended == nil {
			t.Fatalf("%s: null DNS lists", n.ID)
		}
	}
	// To us-west: the hostname would be served from hk across regions; point it to us-1.
	if us := by["nod_us1"]; len(us.DNSCrossRegion) != 1 || us.DNSCrossRegion[0] != "shop.example.com" || len(us.DNSRecommended) != 1 || us.DNSRecommended[0] != "us-1" {
		t.Fatalf("to us-1: %+v", us)
	}
	// Staying in hk, or to sg where no ingress is near anyway: nothing to change.
	if len(by["nod_hk1"].DNSCrossRegion) != 0 || len(by["nod_sg1"].DNSCrossRegion) != 0 {
		t.Fatalf("hk %+v sg %+v", by["nod_hk1"], by["nod_sg1"])
	}

	// The domain's targets: the ingress where the service runs first, marked.
	var targets list[core.DomainDNSRecord]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/domain-dns-targets", nil, &targets)
	var addrs []core.DomainDNSRecord
	for _, r := range targets.Items {
		if r.Type == "A" {
			addrs = append(addrs, r)
		}
	}
	if len(addrs) != 2 || addrs[0].Value != "203.0.113.2" || addrs[0].Placement != "local" || addrs[0].Region != "hk" ||
		addrs[1].Value != "203.0.113.1" || addrs[1].Placement != "remote" || addrs[1].Region != "us-west" {
		t.Fatalf("targets %+v", addrs)
	}
	// No such environment: 404, as for anything not in reach.
	for _, env := range []string{"env_nope"} {
		w.owner.must(404, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/domain-dns-targets?environment="+env, nil, nil)
	}
	// The region plan of the service says the same from the other side: limited to us-west,
	// its hostname still points to hk.
	var plan placement.Plan
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/placement/check", map[string]any{"deployment_regions": []string{"hk", "us-west"}}, &plan)
	if len(plan.DNS) != 0 {
		t.Fatalf("both regions selected: %+v", plan.DNS)
	}
}

// A node of another architecture than the service's image cannot start it: the node list
// marks it, with the reason. An unknown architecture on either side excludes nothing.
func TestMigrationNodesSayWhichArchitectureFits(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(d *Deps) { d.NodeOffline = &fakeMigrator{} })
	w := setupWorld(t, h)
	regionNodes(t, h)
	os := h.db.Org(w.orgA)
	svc, err := os.Service(ctx, w.svc)
	must(t, err)
	svc.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	must(t, os.UpdateService(ctx, svc))
	must(t, os.SetVolumeNode(ctx, w.svc, w.prod, "nod_hk1"))
	for id, arch := range map[string]string{"nod_hk1": "amd64", "nod_sg1": "arm64", "nod_us1": ""} {
		n, err := h.db.System().Node(ctx, id)
		must(t, err)
		n.Arch = arch
		must(t, h.db.System().UpsertNode(ctx, n))
	}
	path := "/orgs/" + w.orgA + "/services/" + w.svc + "/node-migrations"
	nodes := func() (string, map[string]migrationNode) {
		var v serviceMigrationsView
		w.owner.must(200, "GET", path, nil, &v)
		by := map[string]migrationNode{}
		for _, n := range v.Nodes {
			by[n.ID] = n
		}
		return v.ImageArch, by
	}
	// The image's architecture is unknown (a registry image): nothing is excluded.
	arch, by := nodes()
	if arch != "" || !by["nod_sg1"].Eligible || !by["nod_us1"].Eligible || by["nod_sg1"].Reason != "" {
		t.Fatalf("unknown image arch %q: %+v", arch, by)
	}
	must(t, os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployStarting, "", h.s.now()))
	must(t, os.UpdateDeploymentStatus(ctx, w.dep, core.DeployStarting, core.DeployLive, "", h.s.now()))
	must(t, os.SetDeploymentArch(ctx, w.dep, "amd64"))
	arch, by = nodes()
	if arch != "amd64" {
		t.Fatalf("image arch %q", arch)
	}
	if sg := by["nod_sg1"]; sg.Eligible || sg.Reason != "arch_mismatch" || sg.Arch != "arm64" {
		t.Fatalf("arm64 node for an amd64 image: %+v", sg)
	}
	// The node's architecture is unknown (an older agent): not excluded.
	if us := by["nod_us1"]; !us.Eligible || us.Reason != "" {
		t.Fatalf("node of unknown arch: %+v", us)
	}
}
