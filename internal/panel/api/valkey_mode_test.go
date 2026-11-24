package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/store"
)

func TestValkeyModeAPI(t *testing.T) {
	ctx := context.Background()
	var mgr *capabilities.Manager
	h := newHarness(t, func(d *Deps) {
		mgr = &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer), Teardown: capTeardown{d.Store}}
		d.Capabilities = mgr
	})
	w := setupWorld(t, h)
	regionNodes(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	path := base + "/capabilities/valkey/mode"
	regional := map[string]any{"mode": "regional", "regions": []string{"hk", "sg"}}

	// No KV store yet, and one that is not ready yet.
	w.owner.must(409, "PUT", path, regional, nil)
	var v capabilities.View
	w.owner.must(200, "PUT", base+"/capabilities/kv", map[string]any{"enabled": true}, &v)
	if v.Valkey.Mode != core.ValkeySingle || len(v.Valkey.Cells) != 1 || !v.Valkey.Cells[0].Home {
		t.Fatalf("a new project is single with one home cell: %+v", v.Valkey)
	}
	w.owner.must(409, "PUT", path, regional, nil)

	// Make the home cell ready on the hk node.
	os := h.db.Org(w.orgA)
	pv, err := os.ProjectValkey(ctx, w.project)
	must(t, err)
	ds, err := os.Deployments(ctx, pv.ServiceID, w.prod, 1)
	must(t, err)
	if len(ds) != 1 {
		t.Fatalf("deployments %+v", ds)
	}
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_home", DeploymentID: ds[0].ID, ServiceID: pv.ServiceID, EnvironmentID: w.prod, NodeID: "nod_hk1",
		ContainerID: "ctr_home", BackendAddr: "100.64.0.9:31000", State: core.InstanceHealthy, CreatedAt: time.Now()}))
	must(t, os.SetProjectValkeyStatus(ctx, w.project, pv.ServiceID, nil, store.ValkeyReady, "", time.Now()))

	member := h.login("member@example.com", "member password")
	member.must(403, "PUT", path, regional, nil)
	nc := *w.owner
	nc.noCSRF = true
	nc.must(403, "PUT", path, regional, nil)
	w.owner.must(404, "PUT", "/orgs/"+w.orgA+"/projects/prj_nope/capabilities/valkey/mode", regional, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	w.owner.must(404, "PUT", "/orgs/"+other.ID+"/projects/"+w.project+"/capabilities/valkey/mode", regional, nil)

	for _, tt := range []struct {
		name  string
		body  map[string]any
		code  int
		field string
	}{
		{"no mode", map[string]any{}, 422, "mode"},
		{"unknown mode", map[string]any{"mode": "global"}, 422, "mode"},
		{"one region", map[string]any{"mode": "regional", "regions": []string{"hk"}}, 422, "regions"},
		{"bad region", map[string]any{"mode": "regional", "regions": []string{"hk", "Mars Base"}}, 422, "regions"},
		{"members", map[string]any{"mode": "regional", "regions": []string{"hk", "sg"}, "members_per_cell": 2}, 422, "members_per_cell"},
		{"home region missing", map[string]any{"mode": "regional", "regions": []string{"sg", "us-west"}}, 409, ""},
		{"a region without nodes", map[string]any{"mode": "regional", "regions": []string{"hk", "mars"}}, 409, ""},
	} {
		var e apiError
		r := w.owner.do("PUT", path, tt.body)
		r.json(t, &e)
		if r.status != tt.code || tt.field != "" && e.Error.Field != tt.field {
			t.Fatalf("%s: %d %s", tt.name, r.status, r.body)
		}
	}
	if cells, _ := os.ProjectValkeyCells(ctx, w.project); len(cells) != 0 {
		t.Fatalf("a refusal created cells: %+v", cells)
	}

	// Regional: the cell is created in sg and the home cell stays what it was.
	w.owner.must(200, "PUT", path, map[string]any{"mode": "regional", "regions": []string{"hk", "sg"}, "members_per_cell": 3}, &v)
	if v.Valkey.Mode != core.ValkeyRegional || v.Valkey.HomeRegion != "hk" || v.Valkey.Status != store.ValkeyReady || len(v.Valkey.Cells) != 2 {
		t.Fatalf("view %+v", v.Valkey)
	}
	if c := v.Valkey.Cells[0]; !c.Home || c.Region != "hk" || c.Status != store.ValkeyReady || c.NodeID != "nod_hk1" {
		t.Fatalf("home cell %+v", c)
	}
	if c := v.Valkey.Cells[1]; c.Home || c.Region != "sg" || c.Status != store.ValkeyProvisioning || c.Members != 3 || c.MemoryLimitMB != v.Valkey.MemoryLimitMB {
		t.Fatalf("sg cell %+v", c)
	}
	var raw map[string]map[string]any
	w.owner.must(200, "GET", base+"/capabilities", nil, &raw)
	cells, _ := raw["valkey"]["cells"].([]any)
	if raw["valkey"]["mode"] != "regional" || raw["valkey"]["home_region"] != "hk" || len(cells) != 2 {
		t.Fatalf("valkey %v", raw["valkey"])
	}
	for _, k := range []string{"region", "home", "status", "error", "memory_limit_mb", "used_bytes", "node_id", "node_ids", "members", "member_status", "updated_at"} {
		if _, ok := cells[1].(map[string]any)[k]; !ok {
			t.Fatalf("cell.%s missing: %v", k, cells[1])
		}
	}
	// The cell's service is as hidden as the home one.
	cell, err := os.ProjectValkeyCell(ctx, w.project, "sg")
	must(t, err)
	var svcs list[map[string]any]
	w.owner.must(200, "GET", base+"/services", nil, &svcs)
	for _, s := range svcs.Items {
		if s["id"] == cell.ServiceID {
			t.Fatalf("a cell service is listed: %v", s)
		}
	}
	w.owner.must(404, "GET", "/orgs/"+w.orgA+"/services/"+cell.ServiceID, nil, nil)
	w.owner.must(404, "DELETE", "/orgs/"+w.orgA+"/services/"+cell.ServiceID, nil, nil)

	// The same call changes nothing and is audited once.
	w.owner.must(200, "PUT", path, map[string]any{"mode": "regional", "regions": []string{"hk", "sg"}}, nil)
	if cells, _ := os.ProjectValkeyCells(ctx, w.project); len(cells) != 1 {
		t.Fatalf("cells %+v", cells)
	}
	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	n := 0
	for _, e := range audit.Items {
		if e.Action == "capability.valkey_mode" {
			n++
			if e.Target != "project:"+w.project || !strings.Contains(e.Meta, `"mode":"regional"`) || !strings.Contains(e.Meta, `"added":["sg"]`) ||
				!strings.Contains(e.Meta, `"home_region":"hk"`) {
				t.Fatalf("audit %+v", e)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d mode audit entries", n)
	}

	// The cell's members are set by region; an unknown region is not found.
	w.owner.must(200, "PUT", base+"/capabilities/valkey/members", map[string]any{"members": 5, "region": "sg"}, &v)
	if v.Valkey.Cells[1].Members != 5 || v.Valkey.Members != 1 {
		t.Fatalf("members %+v", v.Valkey)
	}
	w.owner.must(404, "PUT", base+"/capabilities/valkey/members", map[string]any{"members": 3, "region": "us-west"}, nil)
	w.owner.must(422, "PUT", base+"/capabilities/valkey/members", map[string]any{"members": 3, "region": "No Way"}, nil)
	// The service API's regions endpoint is the single mode's: refused here.
	w.owner.must(409, "PUT", base+"/capabilities/valkey/regions", map[string]any{"deployment_regions": []string{"hk"}}, nil)

	// KV browser: ?region= picks the cell, which is not ready yet; an unknown region is 404 and
	// a malformed one 422.
	kv := base + "/environments/" + w.prod + "/kv"
	w.owner.must(503, "GET", kv+"?region=sg", nil, nil)
	w.owner.must(404, "GET", kv+"?region=us-west", nil, nil)
	w.owner.must(422, "GET", kv+"?region=Bad%20Region", nil, nil)
	w.owner.must(404, "GET", "/orgs/"+other.ID+"/projects/"+w.project+"/environments/"+w.prod+"/kv?region=sg", nil, nil)
	w.owner.must(404, "PUT", kv+"/k?region=us-west", map[string]any{"value": "x"}, nil)
	w.owner.must(404, "DELETE", kv+"/k?region=us-west", nil, nil)

	// Back to single: the project's name first, then the cells go.
	w.owner.must(422, "PUT", path, map[string]any{"mode": "single"}, nil)
	w.owner.must(422, "PUT", path, map[string]any{"mode": "single", "confirm": "nope"}, nil)
	w.owner.must(200, "PUT", path, map[string]any{"mode": "single", "confirm": "Shop"}, &v)
	mgr.Wait()
	if v.Valkey.Mode != core.ValkeySingle {
		t.Fatalf("view %+v", v.Valkey) // the cells may still be going (deleting) in this response
	}
	w.owner.must(200, "GET", base+"/capabilities", nil, &v)
	if v.Valkey.Mode != core.ValkeySingle || len(v.Valkey.Cells) != 1 || v.Valkey.Status != store.ValkeyReady {
		t.Fatalf("after single %+v", v.Valkey)
	}
	if _, err := os.Service(ctx, cell.ServiceID); err == nil {
		t.Fatal("the cell service was not deleted")
	}
	w.owner.must(404, "GET", kv+"?region=sg", nil, nil)
	if !slices.ContainsFunc(auditActions(t, w), func(a string) bool { return a == "capability.valkey_mode" }) {
		t.Fatal("no audit entry")
	}
}

func auditActions(t *testing.T, w *world) []string {
	t.Helper()
	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	var out []string
	for _, e := range audit.Items {
		out = append(out, e.Action)
	}
	return out
}
