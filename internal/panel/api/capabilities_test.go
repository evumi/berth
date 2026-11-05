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
	"github.com/evumi/berth/internal/panel/store"
)

type capTeardown struct{ st store.Store }

func (c capTeardown) DeleteService(ctx context.Context, orgID, serviceID string) (*core.TeardownReport, error) {
	return &core.TeardownReport{}, c.st.Org(orgID).DeleteService(ctx, serviceID)
}

func TestCapabilitiesAPI(t *testing.T) {
	var mgr *capabilities.Manager
	h := newHarness(t, func(d *Deps) {
		mgr = &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer), Teardown: capTeardown{d.Store}}
		d.Capabilities = mgr
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	var v capabilities.View
	w.owner.must(200, "GET", base+"/capabilities", nil, &v)
	if v.KV.Enabled || v.Cron.Enabled || v.Valkey.Status != "none" || v.Valkey.MemoryLimitMB != 64 || v.Valkey.UpdatedAt != nil {
		t.Fatalf("initial %+v", v)
	}
	// The raw shape the web client reads.
	var raw map[string]map[string]any
	w.owner.must(200, "GET", base+"/capabilities", nil, &raw)
	for _, k := range []string{"cron", "kv", "queues", "alarms"} {
		if _, ok := raw[k]["enabled"]; !ok {
			t.Fatalf("%s: %v", k, raw)
		}
	}
	for _, k := range []string{"status", "error", "memory_limit_mb", "used_bytes", "node_id", "updated_at"} {
		if _, ok := raw["valkey"][k]; !ok {
			t.Fatalf("valkey.%s missing: %v", k, raw["valkey"])
		}
	}

	if r := w.owner.do("PUT", base+"/capabilities/kv", map[string]any{}); r.status != 422 {
		t.Fatalf("no enabled: %d %s", r.status, r.body)
	}
	if r := w.owner.do("PUT", base+"/capabilities/workers", map[string]any{"enabled": true}); r.status != 404 {
		t.Fatalf("unknown capability: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", base+"/capabilities/kv", map[string]any{"enabled": true}, &v)
	if !v.KV.Enabled || v.Valkey.Status != store.ValkeyProvisioning || v.Valkey.UpdatedAt == nil {
		t.Fatalf("enabled %+v", v)
	}

	pv, err := h.db.Org(w.orgA).ProjectValkey(context.Background(), w.project)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.Org(w.orgA).SetVariable(context.Background(), &core.Variable{ID: "var_vk", OrgID: w.orgA, ProjectID: w.project,
		EnvironmentID: w.prod, ServiceID: pv.ServiceID, Key: "REDIS_PASSWORD", Ciphertext: []byte{1}, Nonce: []byte{1}, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var svcs list[json.RawMessage]
	w.owner.must(200, "GET", base+"/services", nil, &svcs)
	for _, s := range svcs.Items {
		if strings.Contains(string(s), pv.ServiceID) || strings.Contains(string(s), "platform") {
			t.Fatalf("the Valkey is listed: %s", s)
		}
	}
	if len(svcs.Items) != 2 {
		t.Fatalf("%d services", len(svcs.Items))
	}
	for _, p := range []string{"/services/" + pv.ServiceID, "/services/" + pv.ServiceID + "/deployments", "/services/" + pv.ServiceID + "/connection"} {
		if r := w.owner.do("GET", "/orgs/"+w.orgA+p, nil); r.status != 404 {
			t.Fatalf("GET %s: %d", p, r.status)
		}
	}
	for _, m := range []string{"PATCH", "DELETE"} {
		if r := w.owner.do(m, "/orgs/"+w.orgA+"/services/"+pv.ServiceID, map[string]any{"name": "x"}); r.status != 404 {
			t.Fatalf("%s the Valkey: %d", m, r.status)
		}
	}
	if r := w.owner.do("POST", "/orgs/"+w.orgA+"/services/"+pv.ServiceID+"/deployments", map[string]string{"environment_id": w.prod}); r.status != 404 {
		t.Fatalf("deploy the Valkey: %d", r.status)
	}
	ds, _ := h.db.Org(w.orgA).Deployments(context.Background(), pv.ServiceID, w.prod, 5)
	if len(ds) != 1 {
		t.Fatalf("%d valkey deployments", len(ds))
	}
	if r := w.owner.do("GET", "/orgs/"+w.orgA+"/deployments/"+ds[0].ID, nil); r.status != 404 {
		t.Fatalf("valkey deployment: %d", r.status)
	}

	// Valkey members: owners only, odd counts, never back to one.
	members := base + "/capabilities/valkey/members"
	if r := h.login("member@example.com", "member password").do("PUT", members, map[string]any{"members": 3}); r.status != 403 {
		t.Fatalf("member: %d", r.status)
	}
	if r := w.owner.do("PUT", members, map[string]any{"members": 2}); r.status != 422 || r.errCode() != "invalid" {
		t.Fatalf("two members: %d %s", r.status, r.body)
	}
	if r := w.owner.do("PUT", "/orgs/"+w.orgA+"/projects/prj_nope/capabilities/valkey/members", map[string]any{"members": 3}); r.status != 404 {
		t.Fatalf("unknown project: %d", r.status)
	}
	w.owner.must(200, "PUT", members, map[string]any{"members": 3}, &v)
	if v.Valkey.Members != 3 || v.Valkey.MemberStatus == nil {
		t.Fatalf("members %+v", v.Valkey)
	}
	if r := w.owner.do("PUT", members, map[string]any{"members": 1}); r.status != 409 {
		t.Fatalf("back to one: %d %s", r.status, r.body)
	}
	var membersAudit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &membersAudit)
	if !slices.ContainsFunc(membersAudit.Items, func(e core.AuditEntry) bool {
		return e.Action == "capability.valkey_members" && strings.Contains(e.Meta, `"previous":1`)
	}) {
		t.Fatal("no members audit entry")
	}

	// The Valkey is not the service API's: not listed, not addressable, its credentials not
	// among the variables, its deployment not readable.
	var vars list[variableView]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", nil, &vars)
	for _, x := range vars.Items {
		if x.ServiceID == pv.ServiceID {
			t.Fatalf("the Valkey's variable is listed: %+v", x)
		}
	}
	if r := w.owner.do("PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", map[string]any{"items": []map[string]any{
		{"key": "REDIS_PASSWORD", "value": "mine", "service_id": pv.ServiceID}}}); r.status != 404 {
		t.Fatalf("set a Valkey variable: %d %s", r.status, r.body)
	}

	// KV browser: kv on, Valkey not running yet.
	if r := w.owner.do("GET", base+"/environments/"+w.prod+"/kv", nil); r.status != 503 {
		t.Fatalf("list while provisioning: %d %s", r.status, r.body)
	}
	if r := w.owner.do("GET", base+"/environments/"+w.preview+"/kv/a%2Fb", nil); r.status != 503 {
		t.Fatalf("get while provisioning: %d %s", r.status, r.body)
	}

	// Members may switch; disabling the last Valkey-backed capability needs the project name.
	member := h.login("member@example.com", "member password")
	if r := member.do("PUT", base+"/capabilities/kv", map[string]any{"enabled": false}); r.status != 422 || r.errCode() != "confirm_required" {
		t.Fatalf("no confirm: %d %s", r.status, r.body)
	}
	if r := member.do("PUT", base+"/capabilities/kv", map[string]any{"enabled": false, "confirm": "shop"}); r.status != 422 || r.errCode() != "confirm_required" {
		t.Fatalf("wrong confirm: %d %s", r.status, r.body)
	}
	member.must(200, "PUT", base+"/capabilities/kv", map[string]any{"enabled": false, "confirm": "Shop"}, &v)
	mgr.Wait()
	w.owner.must(200, "GET", base+"/capabilities", nil, &v)
	if v.KV.Enabled || v.Valkey.Status != "none" {
		t.Fatalf("after disable %+v", v)
	}
	if _, err := h.db.Org(w.orgA).Service(context.Background(), pv.ServiceID); err == nil {
		t.Fatal("the Valkey service was not deleted")
	}
	if r := w.owner.do("GET", base+"/environments/"+w.prod+"/kv", nil); r.status != 404 || r.errCode() != "capability_disabled" {
		t.Fatalf("kv off: %d %s", r.status, r.body)
	}
	// Audited without anything secret.
	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	n := 0
	for _, e := range audit.Items {
		if e.Action == "project.capability" {
			n++
			if e.Target != "project:"+w.project || !strings.Contains(e.Meta, `"name":"kv"`) {
				t.Fatalf("audit %+v", e)
			}
		}
	}
	if n != 2 {
		t.Fatalf("%d capability audit entries", n)
	}
	// Viewers see the state only.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	viewer.must(200, "GET", base+"/capabilities", nil, nil)
	if r := viewer.do("PUT", base+"/capabilities/cron", map[string]any{"enabled": true}); r.status != 403 {
		t.Fatalf("viewer: %d", r.status)
	}
	// Writes need the CSRF token like every other write.
	nc := *w.owner
	nc.noCSRF = true
	if r := nc.do("PUT", base+"/capabilities/cron", map[string]any{"enabled": true}); r.status != 403 {
		t.Fatalf("no CSRF: %d", r.status)
	}
}
