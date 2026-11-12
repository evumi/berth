package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type orgVariableResp struct {
	Variable orgVariableView     `json:"variable"`
	Affected []orgVariableTarget `json:"affected"`
}

const orgSecret = "org-shared-secret-value-0123"

func TestOrgVariablesAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/org-variables"
	member := h.login("member@example.com", "member "+"pass"+"word")

	var created orgVariableResp
	r := member.must(201, "POST", base, map[string]any{"key": "SHARED_TOKEN", "value": orgSecret}, &created)
	v := created.Variable
	if strings.Contains(string(r.body), orgSecret) || v.Last4 != "0123" || !v.Production || v.Previews || len(v.ProjectIDs) != 0 {
		t.Fatalf("create response %s", r.body)
	}
	// Production by default: both services of the project, never the preview (rule 7).
	if len(created.Affected) != 2 {
		t.Fatalf("affected %+v", created.Affected)
	}
	for _, a := range created.Affected {
		if a.EnvironmentID != w.prod {
			t.Fatalf("a production-only variable targets %s", a.EnvironmentID)
		}
	}

	// Inherited below environment and service variables; explicit references resolve too.
	member.must(200, "PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", map[string]any{"items": []map[string]any{
		{"key": "AUTH_HEADER", "value": "Bearer ${{ org.SHARED_TOKEN }}", "service_id": w.svc2},
	}}, nil)
	env, red, err := h.box.Resolve(ctx, h.db.Org(w.orgA), w.prod, w.svc2)
	must(t, err)
	if env["SHARED_TOKEN"] != orgSecret || env["AUTH_HEADER"] != "Bearer "+orgSecret || env["STRIPE_KEY"] != secretA {
		t.Fatal("org variable not inherited or referenced")
	}
	if !containsString(red, orgSecret) {
		t.Fatal("org value missing from the redaction list")
	}
	env, _, err = h.box.Resolve(ctx, h.db.Org(w.orgA), w.preview, w.svc2)
	must(t, err)
	if _, ok := env["SHARED_TOKEN"]; ok {
		t.Fatal("preview inherited a production-only org variable")
	}

	// Metadata on the service's variables page, with the level that overrides it.
	member.must(201, "POST", base, map[string]any{"key": "DATABASE_URL", "value": "postgres://org-wide"}, nil)
	var inherited list[inheritedVariable]
	r = member.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/inherited-variables?environment="+w.prod, nil, &inherited)
	if strings.Contains(string(r.body), orgSecret) || strings.Contains(string(r.body), "postgres://org-wide") || len(inherited.Items) != 2 {
		t.Fatalf("inherited %s", r.body)
	}
	for _, it := range inherited.Items {
		if it.Key == "DATABASE_URL" && it.OverriddenBy != "service" {
			t.Fatalf("DATABASE_URL overridden by %q", it.OverriddenBy)
		}
	}
	member.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/inherited-variables?environment="+w.preview, nil, &inherited)
	if len(inherited.Items) != 0 {
		t.Fatal("preview lists production-only org variables")
	}

	// Scope change without a value keeps the value; previews only when asked for.
	var patched orgVariableResp
	member.must(200, "PATCH", base+"/"+v.ID, map[string]any{"previews": true, "service_ids": []string{w.svc2}}, &patched)
	// Affected: jobs in production and the preview (new scope) plus web, which loses it.
	if !patched.Variable.Previews || len(patched.Affected) != 3 {
		t.Fatalf("patched %+v", patched)
	}
	var lost bool
	for _, a := range patched.Affected {
		lost = lost || a.ServiceID == w.svc && a.EnvironmentID == w.prod
		if a.ServiceID == w.svc && a.EnvironmentID == w.preview {
			t.Fatal("service scope ignored")
		}
	}
	if !lost {
		t.Fatal("the service that lost the variable is not offered a redeploy")
	}
	env, _, err = h.box.Resolve(ctx, h.db.Org(w.orgA), w.preview, w.svc2)
	must(t, err)
	if env["SHARED_TOKEN"] != orgSecret {
		t.Fatal("previews-allowed variable missing in the preview")
	}
	env, _, err = h.box.Resolve(ctx, h.db.Org(w.orgA), w.prod, w.svc)
	must(t, err)
	if _, ok := env["SHARED_TOKEN"]; ok {
		t.Fatal("service scope leaked to another service")
	}
	member.must(422, "PATCH", base+"/"+v.ID, map[string]any{"key": "RENAMED"}, nil)
	member.must(422, "PATCH", base+"/"+v.ID, map[string]any{"production": false, "previews": false}, nil)
	member.must(422, "POST", base, map[string]any{"key": "BERTH_X", "value": "x"}, nil)
	member.must(422, "POST", base, map[string]any{"key": "NO_VALUE"}, nil)

	// Another org's projects and services cannot be scoped, and its ids are not found.
	other := &core.Org{}
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, other)
	var op struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects", map[string]string{"name": "Elsewhere"}, &op)
	member.must(404, "PATCH", base+"/"+v.ID, map[string]any{"project_ids": []string{op.Project.ID}}, nil)
	ob := "/orgs/" + other.ID + "/org-variables/" + v.ID
	w.owner.must(404, "POST", ob+"/reveal", nil, nil)
	w.owner.must(404, "PATCH", ob, map[string]any{"previews": false}, nil)
	w.owner.must(404, "GET", ob+"/affected", nil, nil)
	w.owner.must(404, "DELETE", ob, nil, nil)
	var otherList list[orgVariableView]
	w.owner.must(200, "GET", "/orgs/"+other.ID+"/org-variables", nil, &otherList)
	if len(otherList.Items) != 0 {
		t.Fatal("another org lists A's org variables")
	}

	// Viewers read metadata only.
	h.createUser("viewer@example.com", "viewer passphrase")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer passphrase")
	var listed list[orgVariableView]
	r = viewer.must(200, "GET", base, nil, &listed)
	if len(listed.Items) != 2 || strings.Contains(string(r.body), orgSecret) {
		t.Fatalf("viewer list %s", r.body)
	}
	viewer.must(403, "POST", base+"/"+v.ID+"/reveal", nil, nil)
	viewer.must(403, "POST", base, map[string]any{"key": "X", "value": "y"}, nil)
	viewer.must(403, "PATCH", base+"/"+v.ID, map[string]any{"previews": false}, nil)
	viewer.must(403, "DELETE", base+"/"+v.ID, nil, nil)

	// Reveal: CSRF, no-store, audit without the value.
	member.noCSRF = true
	member.must(403, "POST", base+"/"+v.ID+"/reveal", nil, nil)
	member.noCSRF = false
	var revealed struct{ ID, Value string }
	r = member.must(200, "POST", base+"/"+v.ID+"/reveal", nil, &revealed)
	if revealed.ID != v.ID || revealed.Value != orgSecret || r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("incorrect reveal or cache policy")
	}
	entries, err := h.db.Org(w.orgA).AuditLog(ctx, 200, store.AuditCursor{})
	must(t, err)
	actions := map[string]bool{}
	for _, e := range entries {
		if strings.Contains(e.Meta, orgSecret) || strings.Contains(e.Meta, "postgres://org-wide") {
			t.Fatal("audit leaked a value")
		}
		actions[e.Action] = true
	}
	if !actions["org_variable.set"] || !actions["org_variable.revealed"] {
		t.Fatalf("audit actions %v", actions)
	}

	// Delete answers with the services that should be redeployed.
	var deleted struct {
		Affected []orgVariableTarget `json:"affected"`
	}
	member.must(200, "DELETE", base+"/"+v.ID, nil, &deleted)
	if len(deleted.Affected) != 2 {
		t.Fatalf("delete affected %+v", deleted.Affected)
	}
	member.must(404, "GET", base+"/"+v.ID+"/affected", nil, nil)
	env, _, err = h.box.Resolve(ctx, h.db.Org(w.orgA), w.prod, w.svc2)
	must(t, err)
	if _, ok := env["SHARED_TOKEN"]; ok || env["AUTH_HEADER"] != "Bearer ${{ org.SHARED_TOKEN }}" {
		t.Fatal("deleted org variable still resolves")
	}
}

// Narrowing a scope still reports the targets that lose the value; a deleted scoped service
// never blocks a rotation; a PATCH after a delete is not found.
func TestOrgVariableScopeChanges(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/org-variables"
	member := h.login("member@example.com", "member "+"pass"+"word")

	var created orgVariableResp
	member.must(201, "POST", base, map[string]any{"key": "SCOPED", "value": orgSecret, "previews": true, "service_ids": []string{w.svc2}}, &created)
	id := created.Variable.ID
	hasPreview := func(l []orgVariableTarget) bool {
		for _, a := range l {
			if a.EnvironmentID == w.preview {
				return true
			}
		}
		return false
	}
	if !hasPreview(created.Affected) {
		t.Fatal("previews-allowed variable does not target the preview")
	}
	var narrowed orgVariableResp
	member.must(200, "PATCH", base+"/"+id, map[string]any{"previews": false}, &narrowed)
	if !hasPreview(narrowed.Affected) {
		t.Fatal("narrowing to production dropped the preview that still runs with the value")
	}

	must(t, h.db.Org(w.orgA).DeleteService(ctx, w.svc2))
	var rotated orgVariableResp
	member.must(200, "PATCH", base+"/"+id, map[string]any{"value": "rotated-after-service-deletion"}, &rotated)
	if len(rotated.Variable.ServiceIDs) != 1 || rotated.Variable.ServiceIDs[0] != w.svc2 {
		t.Fatalf("stale scope id was dropped or widened: %+v", rotated.Variable)
	}
	got, err := h.box.RevealOrgVariable(ctx, h.db.Org(w.orgA), id)
	must(t, err)
	if got != "rotated-after-service-deletion" {
		t.Fatal("rotation not stored")
	}
	// Resubmitting the stale id is fine; adding an unknown one is not.
	member.must(200, "PATCH", base+"/"+id, map[string]any{"service_ids": []string{w.svc2}}, nil)
	member.must(404, "PATCH", base+"/"+id, map[string]any{"service_ids": []string{w.svc2, "svc_missing"}}, nil)

	member.must(200, "DELETE", base+"/"+id, nil, nil)
	member.must(404, "PATCH", base+"/"+id, map[string]any{"value": "x"}, nil)
	var listed list[orgVariableView]
	member.must(200, "GET", base, nil, &listed)
	if len(listed.Items) != 0 {
		t.Fatal("PATCH after delete re-inserted the variable")
	}
}

func containsString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
