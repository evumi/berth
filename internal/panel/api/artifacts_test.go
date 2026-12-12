package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/staticbundle"
)

func TestArtifactPatchDiffFork(t *testing.T) {
	h, w, site := staticFixture(t)
	ctx := t.Context()
	scoped := h.db.Org(w.orgA)
	base := "/orgs/" + w.orgA
	svc := base + "/services/" + site.ID
	path := svc + "/static-files"
	body := map[string]any{"artifact_kind": "doc", "title": "Notes", "tags": []string{"  QA ", "qa", "team"}, "files": []map[string]string{
		{"path": "index.html", "content": "original"}, {"path": "old.txt", "content": "remove"}, {"path": "nested/same.css", "content": "stable"}, {"path": "_redirects", "content": "/guide /index.html 301"},
	}}
	var first, second, fork staticPublishResponse
	w.owner.must(201, "POST", path, body, &first)
	must(t, scoped.UpdateDeploymentStatus(ctx, first.ID, core.DeployQueued, core.DeployLive, "", time.Now()))
	var same staticPublishResponse
	w.owner.must(200, "PATCH", path, map[string]any{"upsert": []map[string]string{{"path": "index.html", "content": "original"}}}, &same)
	if !same.Unchanged || same.ID != first.ID {
		t.Fatalf("unexpected duplicate: %+v", same)
	}
	for _, bad := range []map[string]any{
		{"upsert": []map[string]string{{"path": "../other", "content": "x"}}},
		{"upsert": []map[string]string{{"path": "old.txt", "content": "x"}}, "delete": []string{"old.txt"}},
		{"delete": []string{"old.txt", "index.html", "nested/same.css"}},
	} {
		w.owner.must(422, "PATCH", path, bad, nil)
	}
	input := map[string]any{"base_deployment_id": "dep_stale", "source": "cli", "upsert": []map[string]string{
		{"path": "index.html", "content": "revised"}, {"path": "add.txt", "encoding": "base64", "content": "YQ=="}}, "delete": []string{"old.txt"}}
	if res := w.owner.must(409, "PATCH", path, input, nil); !bytes.Contains(res.body, []byte(first.ID)) {
		t.Fatal(string(res.body))
	}
	input["base_deployment_id"] = first.ID
	w.owner.must(201, "PATCH", path, input, &second)
	if second.DeploymentID != second.ID || second.ServiceID != site.ID || second.Status != core.DeployQueued || second.StaticFileCount != 3 {
		t.Fatal(second)
	}
	w.owner.must(409, "PATCH", path, input, nil)
	var manifest staticSnapshot
	files := base + "/deployments/" + second.ID + "/static-files"
	w.owner.must(200, "GET", files, nil, &manifest)
	if len(manifest.Redirects) != 1 || manifest.Redirects[0].From != "/guide" {
		t.Fatal("patch lost compiled rules")
	}
	if res := w.owner.must(200, "GET", files+"/nested/same.css", nil, nil); string(res.body) != "stable" {
		t.Fatal(string(res.body))
	}
	w.owner.must(404, "GET", files+"/old.txt", nil, nil)
	diffPath := "/static-diff?from=" + first.ID + "&to=" + second.ID
	var changes staticbundle.Diff
	w.owner.must(200, "GET", svc+diffPath, nil, &changes)
	if len(changes.Modified) != 1 || !changes.Modified[0].Text || changes.Modified[0].BeforeSHA == changes.Modified[0].AfterSHA || len(changes.Unchanged) != 1 || len(changes.Added) != 1 || *changes.Added[0].AfterSize != 1 || len(changes.Removed) != 1 {
		t.Fatal(changes)
	}
	w.owner.must(404, "GET", base+"/services/"+w.svc+diffPath, nil, nil)
	log := w.owner.must(200, "GET", base+"/deployments/"+second.ID+"/build-log", nil, nil)
	for _, part := range []string{"==> Patch", "+1 added", "~1 modified", "-1 deleted", "add.txt", "index.html", "old.txt"} {
		if !bytes.Contains(log.body, []byte(part)) {
			t.Fatal(string(log.body))
		}
	}
	events, err := scoped.DeployEvents(ctx, second.ID)
	must(t, err)
	if !slices.ContainsFunc(events, func(ev core.DeployEvent) bool {
		return strings.Contains(ev.Message, "Patch: +1 added / ~1 modified / -1 deleted")
	}) {
		t.Fatalf("missing patch timeline: %v", events)
	}
	checkStaticLogs(t, w, site.ID, second.Deployment)
	var page buildSearchPage
	w.owner.must(200, "GET", svc+"/logs/search?source=build&q=Patch", nil, &page)
	if len(page.Items) == 0 || page.Items[0].DeploymentID != second.ID {
		t.Fatal("missing patch log search result")
	}
	w.owner.must(201, "POST", svc+"/static-fork", map[string]string{"name": "Remix", "deployment_id": second.ID}, &fork)
	if fork.ServiceID == site.ID || fork.Status != core.DeployQueued || fork.StaticBundleSHA256 != second.StaticBundleSHA256 || fork.StaticBundleID == second.ID || fork.URL == "" {
		t.Fatalf("fork %+v", fork)
	}
	f, err := scoped.Service(ctx, fork.ServiceID)
	must(t, err)
	if !f.IsUploadStatic() || f.Static.Title != "Notes" || strings.Join(f.Static.Tags, ",") != "qa,team" {
		t.Fatal(f.Static)
	}
	checkStaticLogs(t, w, fork.ServiceID, fork.Deployment)
	entries, err := scoped.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	audited := false
	for _, e := range entries {
		if e.Action == "service.static_fork" {
			audited = true
		}
	}
	if !audited {
		t.Fatal("no fork audit")
	}
	w.owner.must(404, "POST", svc+"/static-fork", map[string]string{"name": "Invalid", "deployment_id": fork.ID}, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other artifact org"}, &other)
	otherService := "/orgs/" + other.ID + "/services/" + site.ID
	w.owner.must(404, "PATCH", otherService+"/static-files", input, nil)
	w.owner.must(404, "GET", otherService+diffPath, nil, nil)
	w.owner.must(404, "POST", otherService+"/static-fork", map[string]string{"name": "Invalid"}, nil)
}

func TestSandboxPublishStatic(t *testing.T) {
	h, w, site := staticFixture(t)
	h.s.d.Sandboxes = &demoSandboxStub{items: map[string]*core.Sandbox{"sbx_test": {ID: "sbx_test", OrgID: w.orgA, ProjectID: w.project, Status: core.SandboxRunning}}}
	exported := 0
	h.s.d.ExportArtifact = func(ctx context.Context, sb *core.Sandbox, path string, consume func(io.Reader, bool) error) error {
		exported++
		if path == "/home/user/report.html" {
			return consume(strings.NewReader("page"), false)
		}
		if path != "/home/user/site" {
			t.Errorf("bad workspace path %q", path)
		}
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "nested/index.html", Size: 2, Mode: 0600}); err != nil {
			return err
		}
		if _, err := tw.Write([]byte("ok")); err != nil {
			return err
		}
		if err := tw.Close(); err != nil {
			return err
		}
		if err := gz.Close(); err != nil {
			return err
		}
		return consume(&buf, true)
	}
	base := "/orgs/" + w.orgA
	route := "/sandboxes/sbx_test/publish-static"
	for _, bad := range []string{"", "../outside", "/tmp/file", "/home/user/../secret", "/home/user/.git/config"} {
		w.owner.must(422, "POST", base+route, map[string]string{"path": bad, "name": "reject"}, nil)
	}
	var created, update staticPublishResponse
	w.owner.must(201, "POST", base+route, map[string]any{"path": "report.html", "name": "Sandbox Artifact", "ttl_seconds": 3600}, &created)
	if created.ID == "" || created.ServiceID == site.ID || created.URL == "" || created.Trigger != "sandbox" {
		t.Fatal(created)
	}
	checkStaticLogs(t, w, created.ServiceID, created.Deployment)
	w.owner.must(200, "GET", base+"/deployments/"+created.ID+"/static-files/index.html", nil, nil)
	w.owner.must(201, "POST", base+"/projects/"+w.project+route, map[string]string{"service_id": site.ID, "path": "/home/user/site", "env": "production"}, &update)
	w.owner.must(200, "GET", base+"/deployments/"+update.ID+"/static-files/nested/index.html", nil, nil)
	scoped := h.db.Org(w.orgA)
	must(t, scoped.UpdateDeploymentStatus(t.Context(), update.ID, core.DeployQueued, core.DeployLive, "", time.Now()))
	var duplicate staticPublishResponse
	w.owner.must(200, "POST", base+route, map[string]string{"service_id": site.ID, "path": "site"}, &duplicate)
	if !duplicate.Unchanged || duplicate.ID != update.ID {
		t.Fatal(duplicate)
	}
	entries, err := scoped.AuditLog(t.Context(), 100, store.AuditCursor{})
	must(t, err)
	audited := 0
	for _, e := range entries {
		if e.Action == "sandbox.publish_static" && strings.Contains(e.Meta, update.ID) {
			audited++
		}
	}
	if audited != 2 {
		t.Fatalf("expected two audit entries for %s, got %d", update.ID, audited)
	}
	if exported != 3 {
		t.Fatalf("exported %d", exported)
	}
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other sandbox org"}, &other)
	w.owner.must(404, "POST", "/orgs/"+other.ID+route, map[string]string{"path": "report.html"}, nil)
}

func TestArtifactConfiguration(t *testing.T) {
	h, w, site := staticFixture(t)
	base := "/orgs/" + w.orgA
	svc := base + "/services/" + site.ID
	proxy := func(prefix, id string) any {
		return []core.StaticProxyRoute{{Prefix: prefix, ServiceID: id, StripPrefix: true}}
	}
	for _, cfg := range []map[string]any{
		{"title": strings.Repeat("字", 121)}, {"tags": make([]string, 11)}, {"description": strings.Repeat("X", 501)}, {"artifact_kind": "executable"},
		{"proxy_routes": proxy("/api/", site.ID)}, {"proxy_routes": proxy("/_berth/", w.svc)}, {"proxy_routes": proxy("https://example.org/", w.svc)},
		{"state_enabled": true}, {"state_public_write": true},
	} {
		w.owner.must(422, "PATCH", svc, map[string]any{"static": cfg}, nil)
	}
	w.owner.must(404, "PATCH", svc, map[string]any{"static": map[string]any{"proxy_routes": proxy("/api/", "https://external.example.org/")}}, nil)
	must(t, h.db.Org(w.orgA).SetProjectCapability(t.Context(), w.project, core.CapabilityKV, true, "", time.Now()))
	var saved core.Service
	w.owner.must(200, "PATCH", svc, map[string]any{"static": map[string]any{"proxy_routes": proxy("/api/", w.svc), "state_enabled": true, "artifact_kind": "data", "tags": []string{"BI", "bi"}}}, &saved)
	if !saved.Static.StateEnabled || len(saved.Static.ProxyRoutes) != 1 || len(saved.Static.Tags) != 1 {
		t.Fatal(saved.Static)
	}
	w.owner.must(200, "PATCH", svc, map[string]any{"static": map[string]any{"proxy_routes": []map[string]string{{"prefix": "/api/", "service_id": w.svc}}}}, &saved)
	if saved.Static.ProxyRoutes[0].StripPrefix {
		t.Fatal("route replacement reused stale field")
	}
}

func TestArtifactScopes(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	site := newStaticSite(t, h, w)
	base := "/orgs/" + w.orgA
	svc := base + "/services/" + site.ID
	for _, scope := range []string{oauth.ScopeServicesWrite, oauth.ScopeSandboxesWrite} {
		grant, _ := cliLoginWithPassword(t, h, op, w.owner, "correct horse battery", []string{w.orgA}, scope)
		route := svc + "/static-fork"
		if scope == oauth.ScopeSandboxesWrite {
			route = base + "/sandboxes/sbx_test/publish-static"
		}
		var e errorBody
		grant.must(403, "POST", route, map[string]string{"name": "copy"}, &e)
		if e.Error.RequiredScope != "deploy" {
			t.Fatal(e)
		}
	}
	grant := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy)
	grant.must(403, "PATCH", svc+"/static-files", map[string]any{"tags": []string{"tag"}, "delete": []string{"one"}}, nil)
}
