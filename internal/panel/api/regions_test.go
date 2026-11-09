package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/placement"
	"github.com/evumi/berth/internal/panel/store"
)

// regionNodes enrolls online workers hk-1 (hk), us-1 (us-west) and sg-1 (sg).
func regionNodes(t *testing.T, h *harness) {
	t.Helper()
	ctx := context.Background()
	for _, n := range [][3]string{{"nod_hk1", "hk-1", "hk"}, {"nod_us1", "us-1", "us-west"}, {"nod_sg1", "sg-1", "sg"}} {
		must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: n[0], Name: n[1], Status: core.NodeOnline, Worker: true}))
		must(t, h.db.System().SetNodeScheduling(ctx, n[0], store.NodeScheduling{Worker: true}))
		must(t, h.db.System().SetNodeRegion(ctx, n[0], n[2]))
	}
}

func regionsOf(t *testing.T, r resp) []string {
	t.Helper()
	var v struct {
		Regions *[]string `json:"deployment_regions"`
	}
	r.json(t, &v)
	if v.Regions == nil {
		t.Fatalf("deployment_regions missing or null: %s", r.body)
	}
	return *v.Regions
}

type apiError struct {
	Error struct {
		Code      string               `json:"code"`
		Field     string               `json:"field"`
		Message   string               `json:"message"`
		Conflicts []placement.Conflict `json:"conflicts"`
	} `json:"error"`
}

func TestServiceDeploymentRegionsAPI(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)
	regionNodes(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	svcPath := "/orgs/" + w.orgA + "/services/" + w.svc

	// Create: absent is Auto, a list is deduped and kept in order, bad entries are 422.
	if got := regionsOf(t, c.must(200, "GET", svcPath, nil, nil)); len(got) != 0 {
		t.Fatalf("default %v", got)
	}
	r := c.must(201, "POST", base, map[string]any{"name": "api", "source": map[string]any{"type": "image", "image": "x:1"},
		"deployment_regions": []string{"hk", "us-west", "hk"}}, nil)
	if got := regionsOf(t, r); !slices.Equal(got, []string{"hk", "us-west"}) {
		t.Fatalf("created %v", got)
	}
	for _, tc := range []struct {
		regions []string
		field   string
	}{{[]string{"hk", "HK"}, "deployment_regions[1]"}, {[]string{""}, "deployment_regions[0]"}, {[]string{"hk", "mars"}, "deployment_regions[1]"}} {
		r := c.do("POST", base, map[string]any{"name": "bad", "source": map[string]any{"type": "image", "image": "x:1"}, "deployment_regions": tc.regions})
		var e apiError
		r.json(t, &e)
		if r.status != 422 || e.Error.Code != "invalid" || e.Error.Field != tc.field {
			t.Fatalf("%v: %d %s", tc.regions, r.status, r.body)
		}
	}
	many := make([]string, 17)
	for i := range many {
		many[i] = "r" + string(rune('a'+i))
	}
	if r := c.do("PATCH", svcPath, map[string]any{"deployment_regions": many}); r.status != 422 || !strings.Contains(string(r.body), `"field":"deployment_regions"`) {
		t.Fatalf("17 regions: %d %s", r.status, r.body)
	}
	// The list endpoint carries arrays too.
	var listed list[json.RawMessage]
	c.must(200, "GET", base, nil, &listed)
	for _, s := range listed.Items {
		if !strings.Contains(string(s), `"deployment_regions":[`) {
			t.Fatalf("listed without array: %s", s)
		}
	}

	// A stateless service running in hk: us-west is saved, the plan says redeploy.
	must(t, h.db.Org(w.orgA).CreateInstance(ctx, &core.Instance{DeploymentID: w.dep, ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "nod_hk1", State: core.InstanceHealthy, Weight: 1}))
	if got := regionsOf(t, c.must(200, "PATCH", svcPath, map[string]any{"deployment_regions": []string{"us-west", "us-west"}}, nil)); !slices.Equal(got, []string{"us-west"}) {
		t.Fatalf("patched %v", got)
	}
	if got := regionsOf(t, c.must(200, "PATCH", svcPath, map[string]any{"name": "Web Frontend"}, nil)); !slices.Equal(got, []string{"us-west"}) {
		t.Fatalf("omitted field changed the list: %v", got)
	}
	var plan placement.Plan
	c.must(200, "GET", svcPath+"/placement", nil, &plan)
	if plan.Requirement != placement.Redeploy || plan.Mode != "selected" || plan.EnvironmentID != w.prod || len(plan.Instances) != 1 ||
		plan.Instances[0].NodeName != "hk-1" || plan.Instances[0].InSelection {
		t.Fatalf("plan %+v", plan)
	}
	if len(plan.Regions) != 2 || plan.Regions[0] != (placement.RegionView{Region: "us-west", Selected: true, Available: true}) ||
		plan.Regions[1] != (placement.RegionView{Region: "hk", Available: true, Instances: 1}) {
		t.Fatalf("regions %+v", plan.Regions)
	}
	c.must(200, "GET", svcPath+"/placement?environment="+w.preview, nil, &plan)
	if plan.EnvironmentID != w.preview || len(plan.Instances) != 0 || plan.Requirement != placement.Redeploy {
		t.Fatalf("preview plan %+v", plan)
	}
	// A saved region whose nodes were relabelled stays valid; a new one must exist.
	must(t, h.db.System().SetNodeRegion(ctx, "nod_us1", "us-east"))
	c.must(200, "PATCH", svcPath, map[string]any{"deployment_regions": []string{"us-west", "hk"}}, nil)
	if r := c.do("PATCH", svcPath, map[string]any{"deployment_regions": []string{"us-west", "eu"}}); r.status != 422 || !strings.Contains(string(r.body), `deployment_regions[1]`) {
		t.Fatalf("unknown region: %d %s", r.status, r.body)
	}
	must(t, h.db.System().SetNodeRegion(ctx, "nod_us1", "us-west"))
	if got := regionsOf(t, c.must(200, "PATCH", svcPath, map[string]any{"deployment_regions": []string{}}, nil)); len(got) != 0 {
		t.Fatalf("auto %v", got)
	}
	c.must(200, "GET", svcPath+"/placement", nil, &plan)
	if plan.Mode != "auto" || plan.Requirement != placement.None || plan.DeploymentRegions == nil {
		t.Fatalf("auto plan %+v", plan)
	}

	// The audit records old and new.
	var audit list[core.AuditEntry]
	c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	if !slices.ContainsFunc(audit.Items, func(e core.AuditEntry) bool {
		return e.Action == "service.update" && strings.Contains(e.Meta, `"deployment_regions":{"new":["us-west"],"old":[]}`)
	}) {
		t.Fatalf("no deployment_regions audit: %+v", audit.Items)
	}

	// A stateful service whose volume is on hk-1: switching to us-west is 409 and saves nothing.
	var st core.Service
	c.must(201, "POST", base, map[string]any{"name": "files", "source": map[string]any{"type": "image", "image": "x:1"},
		"volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}}, &st)
	must(t, h.db.Org(w.orgA).SetVolumeNode(ctx, st.ID, w.prod, "nod_hk1"))
	stPath := "/orgs/" + w.orgA + "/services/" + st.ID
	r = c.do("PATCH", stPath, map[string]any{"deployment_regions": []string{"us-west"}, "name": "renamed"})
	var e apiError
	r.json(t, &e)
	if r.status != 409 || e.Error.Code != "data_migration_required" || e.Error.Field != "deployment_regions" || len(e.Error.Conflicts) != 1 {
		t.Fatalf("stateful: %d %s", r.status, r.body)
	}
	if cf := e.Error.Conflicts[0]; cf != (placement.Conflict{EnvironmentID: w.prod, EnvironmentName: "production", Kind: "volume", NodeName: "hk-1", Region: "hk",
		Message: "volumes are on node hk-1 (region hk)"}) {
		t.Fatalf("conflict %+v", cf)
	}
	var after core.Service
	c.must(200, "GET", stPath, nil, &after)
	if len(after.DeploymentRegions) != 0 || after.Name != "files" {
		t.Fatalf("saved after 409: %+v", after)
	}
	// The check endpoint answers the plan without saving; hk alone is fine.
	c.must(200, "POST", stPath+"/placement/check", map[string]any{"deployment_regions": []string{"us-west"}}, &plan)
	if plan.Requirement != placement.DataMigrationRequired || len(plan.Conflicts) != 1 || plan.Volume == nil || plan.Volume.NodeName != "hk-1" {
		t.Fatalf("check %+v", plan)
	}
	c.must(200, "POST", stPath+"/placement/check", map[string]any{"deployment_regions": []string{"hk", "sg"}, "environment_id": w.prod}, &plan)
	if plan.Requirement != placement.None || !slices.ContainsFunc(plan.Warnings, func(w placement.Warning) bool { return w.Code == "volume_single_region" }) {
		t.Fatalf("check hk,sg %+v", plan)
	}
	if r := c.do("POST", stPath+"/placement/check", map[string]any{"deployment_regions": []string{"Nope"}}); r.status != 422 {
		t.Fatalf("check invalid: %d %s", r.status, r.body)
	}
	c.must(200, "GET", stPath, nil, &after)
	if len(after.DeploymentRegions) != 0 {
		t.Fatalf("check saved: %v", after.DeploymentRegions)
	}
	c.must(200, "PATCH", stPath, map[string]any{"deployment_regions": []string{"hk"}}, nil)

	// Another org: the service, its placement and check are not found; another org's
	// environment is not found either.
	var other core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	var otherProj struct {
		Env core.Environment `json:"production_environment"`
	}
	c.must(201, "POST", "/orgs/"+other.ID+"/projects", map[string]string{"name": "Other app"}, &otherProj)
	op := "/orgs/" + other.ID + "/services/" + w.svc
	c.must(404, "GET", op+"/placement", nil, nil)
	c.must(404, "POST", op+"/placement/check", map[string]any{"deployment_regions": []string{"hk"}}, nil)
	c.must(404, "PATCH", op, map[string]any{"deployment_regions": []string{"hk"}}, nil)
	c.must(404, "GET", svcPath+"/placement?environment="+otherProj.Env.ID, nil, nil)
	c.must(404, "POST", svcPath+"/placement/check", map[string]any{"deployment_regions": []string{"hk"}, "environment_id": otherProj.Env.ID}, nil)

	// Viewers read regions and plans; they cannot check or change.
	h.createUser("viewer@example.com", "viewer password")
	c.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")
	var regions list[map[string]any]
	r = viewer.must(200, "GET", "/orgs/"+w.orgA+"/regions", nil, &regions)
	if len(regions.Items) != 3 || regions.Items[0]["region"] != "hk" || regions.Items[0]["workers"] != float64(1) || regions.Items[0]["available"] != true {
		t.Fatalf("regions %s", r.body)
	}
	if strings.Contains(string(r.body), "nod_") || strings.Contains(string(r.body), "hk-1") || !strings.Contains(string(r.body), `"next":""`) {
		t.Fatalf("regions leak nodes: %s", r.body)
	}
	viewer.must(200, "GET", svcPath+"/placement", nil, nil)
	viewer.must(403, "POST", svcPath+"/placement/check", map[string]any{"deployment_regions": []string{"hk"}}, nil)
	viewer.must(403, "PATCH", svcPath, map[string]any{"deployment_regions": []string{"hk"}}, nil)
	nc := *c
	nc.noCSRF = true
	nc.must(403, "POST", svcPath+"/placement/check", map[string]any{"deployment_regions": []string{"hk"}}, nil)
}

func TestValkeyRegionsAPI(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)
	regionNodes(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	path := base + "/capabilities/valkey/regions"
	if r := w.owner.do("PUT", path, map[string]any{"deployment_regions": []string{"hk"}}); r.status != 409 {
		t.Fatalf("no Valkey yet: %d %s", r.status, r.body)
	}
	var v capabilities.View
	w.owner.must(200, "PUT", base+"/capabilities/kv", map[string]any{"enabled": true}, &v)
	if v.Valkey.DeploymentRegions == nil || len(v.Valkey.DeploymentRegions) != 0 {
		t.Fatalf("view %+v", v.Valkey)
	}
	pv, err := h.db.Org(w.orgA).ProjectValkey(ctx, w.project)
	must(t, err)
	deployments := func() []core.Deployment {
		ds, err := h.db.Org(w.orgA).Deployments(ctx, pv.ServiceID, w.prod, 20)
		must(t, err)
		return ds
	}
	n0 := len(deployments())

	if r := h.login("member@example.com", "member password").do("PUT", path, map[string]any{"deployment_regions": []string{"hk"}}); r.status != 403 {
		t.Fatalf("member: %d", r.status)
	}
	if r := w.owner.do("PUT", path, map[string]any{}); r.status != 422 {
		t.Fatalf("missing list: %d %s", r.status, r.body)
	}
	if r := w.owner.do("PUT", path, map[string]any{"deployment_regions": []string{"hk", "mars"}}); r.status != 422 || !strings.Contains(string(r.body), "deployment_regions[1]") {
		t.Fatalf("unknown region: %d %s", r.status, r.body)
	}
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	w.owner.must(404, "PUT", "/orgs/"+other.ID+"/projects/"+w.project+"/capabilities/valkey/regions", map[string]any{"deployment_regions": []string{"hk"}}, nil)

	// One member with its volume on hk-1: hk is saved without a deployment, us-west refused.
	must(t, h.db.Org(w.orgA).SetVolumeNode(ctx, pv.ServiceID, w.prod, "nod_hk1"))
	w.owner.must(200, "PUT", path, map[string]any{"deployment_regions": []string{"hk", "hk"}}, &v)
	if !slices.Equal(v.Valkey.DeploymentRegions, []string{"hk"}) || len(deployments()) != n0 {
		t.Fatalf("hk: %+v, %d deployments", v.Valkey, len(deployments()))
	}
	r := w.owner.do("PUT", path, map[string]any{"deployment_regions": []string{"us-west"}})
	var e apiError
	r.json(t, &e)
	if r.status != 409 || e.Error.Code != "data_migration_required" || len(e.Error.Conflicts) != 1 || e.Error.Conflicts[0].Kind != "volume" {
		t.Fatalf("us-west: %d %s", r.status, r.body)
	}
	w.owner.must(200, "GET", base+"/capabilities", nil, &v)
	if !slices.Equal(v.Valkey.DeploymentRegions, []string{"hk"}) {
		t.Fatalf("saved after 409: %v", v.Valkey.DeploymentRegions)
	}

	// Three members on hk and sg: us-west moves them by replication, so a deployment is queued.
	w.owner.must(200, "PUT", base+"/capabilities/valkey/members", map[string]any{"members": 3}, nil)
	for i, n := range []string{"nod_hk1", "nod_sg1", "nod_hk1"} {
		role := core.DBReplica
		if i == 0 {
			role = core.DBPrimary
		}
		must(t, h.db.Org(w.orgA).PutDBMember(ctx, &core.DBMember{ServiceID: pv.ServiceID, EnvironmentID: w.prod, Ordinal: i, NodeID: n, Role: role, CreatedAt: time.Now()}))
	}
	n1 := len(deployments())
	w.owner.must(200, "PUT", path, map[string]any{"deployment_regions": []string{"us-west"}}, &v)
	ds := deployments()
	if !slices.Equal(v.Valkey.DeploymentRegions, []string{"us-west"}) || len(ds) != n1+1 || ds[0].Status != core.DeployQueued {
		t.Fatalf("replication: %+v, deployments %+v", v.Valkey, ds)
	}
	// The same list again changes nothing.
	w.owner.must(200, "PUT", path, map[string]any{"deployment_regions": []string{"us-west"}}, nil)
	if len(deployments()) != n1+1 {
		t.Fatal("an unchanged list queued a deployment")
	}
	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	n := 0
	for _, e := range audit.Items {
		if e.Action == "capability.valkey_regions" {
			n++
		}
	}
	if n != 2 || !slices.ContainsFunc(audit.Items, func(e core.AuditEntry) bool {
		return e.Action == "capability.valkey_regions" && strings.Contains(e.Meta, `"deployment_regions":["us-west"]`) && strings.Contains(e.Meta, `"previous":["hk"]`)
	}) {
		t.Fatalf("audit %+v", audit.Items)
	}
}

// Turning external access on reserves the port where the database runs; outside the saved
// deployment regions that is the state PATCH refuses (data migration required), so it is
// refused here too and nothing is saved.
func TestExternalAccessPinOutsideRegionsRefused(t *testing.T) {
	ctx := context.Background()
	h, w, _ := p2Harness(t)
	regionNodes(t, h)
	c := w.owner
	o := "/orgs/" + w.orgA
	db := createDatabase(t, c, o+"/projects/"+w.project+"/services", "pg", "postgres")
	dep := &core.Deployment{ProjectID: w.project, ServiceID: db.ID, EnvironmentID: w.prod, Status: core.DeployLive, Trigger: "manual"}
	must(t, h.db.Org(w.orgA).CreateDeployment(ctx, dep))
	must(t, h.db.Org(w.orgA).CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, NodeID: "nod_hk1",
		ContainerID: "ctr1", State: core.InstanceHealthy, Weight: 1}))
	svc, err := h.db.Org(w.orgA).Service(ctx, db.ID)
	must(t, err)
	svc.DeploymentRegions = []string{"us-west"}
	must(t, h.db.Org(w.orgA).UpdateService(ctx, svc))
	route := o + "/services/" + db.ID + "/external-access"
	body := map[string]any{"enabled": true, "port": 25001, "allow_cidrs": []string{"203.0.113.0/24"}}
	r := c.do("PUT", route, body)
	var e apiError
	r.json(t, &e)
	if r.status != 409 || e.Error.Code != "data_migration_required" || len(e.Error.Conflicts) != 1 ||
		e.Error.Conflicts[0].Kind != placement.ConflictExternalAccess || e.Error.Conflicts[0].NodeName != "hk-1" {
		t.Fatalf("pin outside the regions: %d %s", r.status, r.body)
	}
	if a, err := h.db.Org(w.orgA).ExternalAccess(ctx, db.ID); err == nil && a.Enabled {
		t.Fatalf("saved after 409: %+v", a)
	}
	// Inside the regions the region rule does not refuse it (the fake node then cannot enforce
	// the allowlist, which is another refusal).
	svc.DeploymentRegions = []string{"hk"}
	must(t, h.db.Org(w.orgA).UpdateService(ctx, svc))
	if r := c.do("PUT", route, body); strings.Contains(string(r.body), "data_migration_required") {
		t.Fatalf("pin inside the regions: %d %s", r.status, r.body)
	}
}
