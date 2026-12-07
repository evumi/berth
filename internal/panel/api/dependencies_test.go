package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

func TestProjectDependenciesDiscoveryAndDeclaredLinks(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	c := w.owner
	os := h.db.Org(w.orgA)
	svcBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	depPath := "/orgs/" + w.orgA + "/projects/" + w.project + "/dependencies"

	// Create an unlinked Postgres database (like sluice-postgres-lax) and an upstream app (like magpie-us).
	var pg databaseView
	c.must(201, "POST", svcBase, map[string]any{
		"name":   "sluice-postgres-lax",
		"source": map[string]any{"type": "database", "database_kind": "postgres"},
	}, &pg)
	var magpie core.Service
	c.must(201, "POST", svcBase, map[string]any{
		"name":   "magpie-us",
		"port":   3430,
		"source": map[string]any{"type": "image", "image": "ghcr.io/acme/upstream:latest"},
	}, &magpie)

	env, err := os.Environment(ctx, w.prod)
	if err != nil {
		t.Fatal(err)
	}
	pgSvc, err := os.Service(ctx, pg.ID)
	if err != nil {
		t.Fatal(err)
	}
	pgHost := pgSvc.ServiceHostname(*env)
	magpieHost := magpie.ServiceHostname(*env)
	pgSecret := "super-secret-pg-password-9999"

	// Manually configure custom env vars on w.svc (without calling POST /services/{db}/links):
	// SLUICE_DB points to the Postgres internal hostname, SLUICE_UPSTREAM_BASE_URL points to magpie-us:3430.
	c.must(200, "PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", map[string]any{
		"items": []map[string]any{
			{"service_id": w.svc, "key": "SLUICE_DB", "value": "postgres://postgres:" + pgSecret + "@" + pgHost + ":5432/sluice?sslmode=disable"},
			{"service_id": w.svc, "key": "SLUICE_UPSTREAM_BASE_URL", "value": "http://" + magpieHost + ":3430"},
		},
	}, nil)

	// GET /dependencies auto-discovers BOTH sluice -> sluice-postgres-lax and sluice -> magpie-us
	// without leaking any variable values!
	var view projectDependenciesView
	r := c.must(200, "GET", depPath+"?environment_id="+w.prod, nil, &view)
	if got := r.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if strings.Contains(string(r.body), pgSecret) || strings.Contains(string(r.body), "postgres://") {
		t.Fatalf("secret leaked in dependencies response: %s", r.body)
	}
	if view.EnvironmentID != w.prod || len(view.Declared) != 0 || len(view.Inferred) != 2 {
		t.Fatalf("unexpected dependencies view: %+v", view)
	}
	foundPG, foundMagpie := false, false
	for _, inf := range view.Inferred {
		if inf.SourceServiceID == w.svc && inf.TargetServiceID == pg.ID && len(inf.ViaKeys) == 1 && inf.ViaKeys[0] == "SLUICE_DB" {
			foundPG = true
		}
		if inf.SourceServiceID == w.svc && inf.TargetServiceID == magpie.ID && len(inf.ViaKeys) == 1 && inf.ViaKeys[0] == "SLUICE_UPSTREAM_BASE_URL" {
			foundMagpie = true
		}
	}
	if !foundPG || !foundMagpie {
		t.Fatalf("missing expected inferred edges: %+v", view.Inferred)
	}

	// Declare an explicit app-to-app dependency (w.svc2 -> magpie-us) WITH optional env_key injection.
	var dep store.ServiceDependency
	c.must(200, "POST", depPath, map[string]any{
		"source_service_id": w.svc2,
		"target_service_id": magpie.ID,
		"env_key":           "MAGPIE_US_URL",
	}, &dep)
	if dep.SourceServiceID != w.svc2 || dep.TargetServiceID != magpie.ID || dep.EnvKey != "MAGPIE_US_URL" {
		t.Fatalf("created dependency = %+v", dep)
	}

	// Verify MAGPIE_US_URL was encrypted & stored with the target's serviceaddress hostname in production.
	resolved, _, err := h.box.Resolve(ctx, os, w.prod, w.svc2)
	if err != nil {
		t.Fatal(err)
	}
	wantHost, err := serviceaddress.Hostname(ctx, os, h.db.System(), magpie.ID, env)
	if err != nil {
		t.Fatal(err)
	}
	wantURL := "http://" + wantHost + ":3430"
	if resolved["MAGPIE_US_URL"] != wantURL {
		t.Fatalf("MAGPIE_US_URL = %q, want %q", resolved["MAGPIE_US_URL"], wantURL)
	}

	// Default GET (no environment_id query) resolves production and includes both declared and inferred.
	var view2 projectDependenciesView
	c.must(200, "GET", depPath, nil, &view2)
	if len(view2.Declared) != 1 || view2.Declared[0].SourceServiceID != w.svc2 || view2.Declared[0].TargetServiceID != magpie.ID {
		t.Fatalf("declared = %+v", view2.Declared)
	}

	// Validation errors: self-dependency, database as source or target, invalid env_key.
	c.must(422, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": w.svc}, nil)
	c.must(422, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": pg.ID}, nil)
	c.must(422, "POST", depPath, map[string]any{"source_service_id": pg.ID, "target_service_id": w.svc}, nil)
	c.must(422, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": magpie.ID, "env_key": "BERTH_BAD"}, nil)

	// Delete removes the declared dependency while keeping any injected variable intact.
	c.must(204, "DELETE", depPath+"/"+w.svc2+"/"+magpie.ID, nil, nil)
	resolvedAfter, _, err := h.box.Resolve(ctx, os, w.prod, w.svc2)
	if err != nil {
		t.Fatal(err)
	}
	if resolvedAfter["MAGPIE_US_URL"] != wantURL {
		t.Fatalf("deleting dependency should preserve env var, got %q", resolvedAfter["MAGPIE_US_URL"])
	}

	// RBAC & cross-tenant isolation:
	// - Viewer can read GET /dependencies (metadata only), gets 403 on POST/DELETE.
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	var vView projectDependenciesView
	vr := viewer.must(200, "GET", depPath, nil, &vView)
	if strings.Contains(string(vr.body), pgSecret) {
		t.Fatal("viewer response leaked secret")
	}
	viewer.must(403, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": magpie.ID}, nil)
	viewer.must(403, "DELETE", depPath+"/"+w.svc+"/"+magpie.ID, nil, nil)

	// - Another org gets 404 on every endpoint.
	h.createUser("other@example.com", "other password!")
	other := h.login("other@example.com", "other password!")
	var orgB core.Org
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other Org"}, &orgB)
	other.must(404, "GET", "/orgs/"+orgB.ID+"/projects/"+w.project+"/dependencies", nil, nil)
	other.must(404, "POST", "/orgs/"+orgB.ID+"/projects/"+w.project+"/dependencies", map[string]any{"source_service_id": w.svc, "target_service_id": magpie.ID}, nil)
	other.must(404, "DELETE", "/orgs/"+orgB.ID+"/projects/"+w.project+"/dependencies/"+w.svc+"/"+magpie.ID, nil, nil)

	// Audit log recorded dependency actions without leaking any variable values.
	ar := c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, nil)
	if !strings.Contains(string(ar.body), "service.dependency.add") || !strings.Contains(string(ar.body), "service.dependency.delete") {
		t.Fatalf("missing dependency audit entries: %s", ar.body)
	}
	if strings.Contains(string(ar.body), pgSecret) || strings.Contains(string(ar.body), wantURL) {
		t.Fatalf("audit leaked secret/url value: %s", ar.body)
	}
}

func TestProjectDependenciesSecurityAndEdgeCases(t *testing.T) {
	h, _ := oauthHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	depPath := "/orgs/" + w.orgA + "/projects/" + w.project + "/dependencies"
	svcBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"

	// Create a static target service and a D2 database service directly in store.
	staticSvc := &core.Service{
		ID:        "svc_static_site",
		ProjectID: w.project,
		Slug:      "docs",
		Name:      "docs",
		Kind:      core.ServiceKindStatic,
		Source:    core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
	}
	staticSvc.Defaults()
	if err := os.CreateService(ctx, staticSvc); err != nil {
		t.Fatal(err)
	}
	d2Svc := &core.Service{
		ID:        "svc_d2_db",
		ProjectID: w.project,
		Slug:      "app-d2",
		Name:      "app-d2",
		Platform:  core.PlatformD2,
		Source:    core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"},
	}
	d2Svc.Defaults()
	if err := os.CreateService(ctx, d2Svc); err != nil {
		t.Fatal(err)
	}

	// Unverified custom domain (waiting_dns) vs verified custom domain (issued) on w.svc2.
	unverified := &core.Domain{
		ServiceID:     w.svc2,
		EnvironmentID: w.prod,
		Hostname:      "unverified.example.com",
		Generated:     false,
		CertStatus:    "waiting_dns",
	}
	verified := &core.Domain{
		ServiceID:     staticSvc.ID,
		EnvironmentID: w.prod,
		Hostname:      "docs.example.com",
		Generated:     false,
		CertStatus:    "issued",
	}
	if err := os.CreateDomain(ctx, unverified); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, verified); err != nil {
		t.Fatal(err)
	}

	env, err := os.Environment(ctx, w.prod)
	if err != nil {
		t.Fatal(err)
	}
	// w.svc points at unverified domain (must NOT infer), verified domain (MUST infer), and D2 internal host (MUST infer).
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", map[string]any{
		"items": []map[string]any{
			{"service_id": w.svc, "key": "SECRET_PARTNER_URL", "value": "https://unverified.example.com/hook"},
			{"service_id": w.svc, "key": "DOCS_URL", "value": "https://docs.example.com"},
			{"service_id": w.svc, "key": "D2_URL", "value": "libsql://" + d2Svc.ServiceHostname(*env) + ":8080"},
		},
	}, nil)

	var view projectDependenciesView
	w.owner.must(200, "GET", depPath+"?environment_id="+w.prod, nil, &view)
	inferredTargets := map[string]bool{}
	for _, ref := range view.Inferred {
		inferredTargets[ref.TargetServiceID] = true
	}
	if inferredTargets[w.svc2] {
		t.Fatalf("unverified custom domain should not be matched: %+v", view.Inferred)
	}
	if !inferredTargets[staticSvc.ID] {
		t.Fatalf("issued custom domain should be matched: %+v", view.Inferred)
	}
	if !inferredTargets[d2Svc.ID] {
		t.Fatalf("D2 internal hostname should be matched: %+v", view.Inferred)
	}

	// Static service rejects env_key (422) but allows topology-only link (200); D2 target returns 422 (not 404).
	w.owner.must(422, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": staticSvc.ID, "env_key": "DOCS_INTERNAL"}, nil)
	var staticDep store.ServiceDependency
	w.owner.must(200, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": staticSvc.ID}, &staticDep)
	w.owner.must(422, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": d2Svc.ID}, nil)

	// Idempotent re-add by a different user preserves original created_by.
	memberClient := h.login("member@example.com", "member password")
	var readded store.ServiceDependency
	memberClient.must(200, "POST", depPath, map[string]any{"source_service_id": w.svc, "target_service_id": staticSvc.ID}, &readded)
	if readded.CreatedBy != staticDep.CreatedBy || readded.CreatedBy == "" {
		t.Fatalf("created_by changed on idempotent re-add: got %q, want %q", readded.CreatedBy, staticDep.CreatedBy)
	}

	// GET on a preview environment must remain strictly read-only (never lazily creating env_resources_<project>).
	prev := &core.Environment{
		ID:        "env_prev_ro",
		ProjectID: w.project,
		Name:      "pr-99",
		Kind:      core.EnvPreview,
		Status:    core.EnvActive,
	}
	if err := os.CreateEnvironment(ctx, prev); err != nil {
		t.Fatal(err)
	}
	var prevView projectDependenciesView
	w.owner.must(200, "GET", depPath+"?environment_id="+prev.ID, nil, &prevView)
	if _, err := os.Environment(ctx, "env_resources_"+w.project); err == nil {
		t.Fatal("GET /dependencies on preview must not create env_resources_<project>")
	}

	// Bearer token scope gating:
	// 1) projects:read without variables:read returns declared only (no inferred variable scan).
	// 2) projects:read + variables:read returns both declared and inferred.
	// 3) projects:write without variables:write can declare without env_key, but gets 403 variables:write when env_key is set.
	token := func(scopes ...string) *client {
		tok, _ := mintGrantToken(t, h, w.member, "", []string{w.orgA}, scopes)
		c := h.client()
		c.bearer = tok
		return c
	}
	var noVarView projectDependenciesView
	token(oauth.ScopeProjectsRead).must(200, "GET", depPath, nil, &noVarView)
	if len(noVarView.Declared) != 1 || len(noVarView.Inferred) != 0 {
		t.Fatalf("projects:read-only token got %+v, want 1 declared and 0 inferred", noVarView)
	}
	var withVarView projectDependenciesView
	token(oauth.ScopeProjectsRead, oauth.ScopeVariablesRead).must(200, "GET", depPath, nil, &withVarView)
	if len(withVarView.Inferred) < 2 {
		t.Fatalf("projects:read + variables:read token got %+v, want inferred refs", withVarView)
	}

	// Create an app target to test env_key scope check.
	var upstream core.Service
	w.owner.must(201, "POST", svcBase, map[string]any{
		"name":   "upstream-app",
		"port":   4000,
		"source": map[string]any{"type": "image", "image": "alpine:3"},
	}, &upstream)

	var errBody errorBody
	token(oauth.ScopeServicesWrite).must(403, "POST", depPath, map[string]any{
		"source_service_id": w.svc,
		"target_service_id": upstream.ID,
		"env_key":           "UPSTREAM_URL",
	}, &errBody)
	if errBody.Error.RequiredScope != oauth.ScopeVariablesWrite {
		t.Fatalf("required_scope = %q, want %q", errBody.Error.RequiredScope, oauth.ScopeVariablesWrite)
	}
	token(oauth.ScopeServicesWrite).must(200, "POST", depPath, map[string]any{
		"source_service_id": w.svc,
		"target_service_id": upstream.ID,
	}, nil)
	token(oauth.ScopeServicesWrite, oauth.ScopeVariablesWrite).must(200, "POST", depPath, map[string]any{
		"source_service_id": w.svc,
		"target_service_id": upstream.ID,
		"env_key":           "UPSTREAM_URL",
	}, nil)

	// Container port 443 stays plaintext http://<host>:443 (internal DNS bypasses ingress TLS).
	if got := formatInternalURL("svc.berth.internal", 443); got != "http://svc.berth.internal:443" {
		t.Fatalf("formatInternalURL(443) = %q, want http://svc.berth.internal:443", got)
	}
	if got := formatInternalURL("svc.berth.internal", 80); got != "http://svc.berth.internal" {
		t.Fatalf("formatInternalURL(80) = %q, want http://svc.berth.internal", got)
	}
	if got := formatInternalURL("svc.berth.internal", 0); got != "svc.berth.internal" {
		t.Fatalf("formatInternalURL(0) = %q, want svc.berth.internal", got)
	}
}
