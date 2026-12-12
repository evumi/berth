package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/staticstore"
)

func staticFixture(t *testing.T) (*harness, *world, core.Service) {
	t.Helper()
	h := newHarness(t)
	w := setupWorld(t, h)
	return h, w, newStaticSite(t, h, w)
}

func newStaticSite(t *testing.T, h *harness, w *world) core.Service {
	t.Helper()
	h.s.d.StaticStore = staticstore.New(staticstore.Config{DataDir: t.TempDir()}, h.db, nil, nil)
	var site core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "Reports", "kind": "static", "source": map[string]string{"type": "static"},
	}, &site)
	if !site.IsUploadStatic() || !site.Public || site.Port != 0 {
		t.Fatalf("direct site: %+v", site)
	}
	domains, err := h.db.Org(w.orgA).Domains(t.Context(), site.ID, w.prod)
	if err != nil || len(domains) != 1 || !domains[0].Generated {
		t.Fatalf("waiting domain: %v %v", domains, err)
	}
	return site
}

func TestStaticPublishBearerSettingsScopes(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	site := newStaticSite(t, h, w)
	deployer := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy)
	editor := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy, oauth.ScopeServicesWrite)
	svc := "/orgs/" + w.orgA + "/services/" + site.ID
	upload := svc + "/static-upload?filename=index.html"
	inline := svc + "/static-files"
	files := []map[string]string{{"path": "index.html", "content": "hello"}}
	var first staticPublishResponse
	deployer.must(201, "POST", upload, []byte("hello"), &first)
	store := h.db.Org(w.orgA)
	must(t, store.UpdateDeploymentStatus(t.Context(), first.ID, core.DeployQueued, core.DeployLive, "", time.Now()))

	// Deploy alone is sufficient for content, including deduplicated publishes.
	deployer.must(200, "POST", inline, map[string]any{"files": files}, nil)
	for _, tc := range []struct {
		path string
		body any
	}{
		{upload + "&directory_listing=true", []byte("hello")},
		{upload + "&clean_urls=false", []byte("changed")},
		{inline, map[string]any{"files": files, "ttl_seconds": 3600}},
		{inline, map[string]any{"files": files, "spa_fallback": false}},
		{inline, map[string]any{"files": files, "auto_viewer": true}},
	} {
		var e errorBody
		deployer.must(403, "POST", tc.path, tc.body, &e)
		if e.Error.RequiredScope != oauth.ScopeServicesWrite {
			t.Fatalf("%s required scope = %q", tc.path, e.Error.RequiredScope)
		}
	}
	updated, err := store.Service(t.Context(), site.ID)
	must(t, err)
	if !reflect.DeepEqual(updated.Static, site.Static) {
		t.Fatal("deploy-only grant changed site settings")
	}
	editor.must(200, "POST", upload+"&directory_listing=true", []byte("hello"), nil)
	editor.must(200, "POST", inline, map[string]any{"files": files, "ttl_seconds": 3600}, nil)
	updated, err = store.Service(t.Context(), site.ID)
	must(t, err)
	if !updated.Static.DirectoryListing || updated.Static.ExpiresAt == nil {
		t.Fatal("authorized settings not applied to unchanged deployment")
	}
}

func checkStaticLogs(t *testing.T, w *world, site string, d *core.Deployment) {
	t.Helper()
	dep := "/orgs/" + w.orgA + "/deployments/" + d.ID
	stored := w.owner.must(200, "GET", dep+"/build-log", nil, nil)
	for _, part := range []string{"==> Upload", "==> Validate & Pack", d.StaticBundleSHA256} {
		if !bytes.Contains(stored.body, []byte(part)) {
			t.Fatalf("missing %q: %s", part, stored.body)
		}
	}
	if bytes.Contains(stored.body, []byte("private-body")) {
		t.Fatal("contents in log")
	}
	res, events := w.owner.sse(dep + "/stream")
	defer res.Body.Close()
	if ev := next(t, events, true); ev[0] != "status" {
		t.Fatalf("initial event %+v", ev)
	}
	if ev := next(t, events, true); ev[0] != "build_log" || !strings.Contains(ev[1], "Validate") {
		t.Fatalf("log replay %+v", ev)
	}
	var search buildSearchPage
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+site+"/logs/search?source=build&q=Validate", nil, &search)
	if len(search.Items) == 0 || search.Items[0].DeploymentID != d.ID {
		t.Fatalf("build hits: %+v", search)
	}
}

func TestStaticInlinePublishIsolationHistoryAndConflict(t *testing.T) {
	h, w, site := staticFixture(t)
	base := "/orgs/" + w.orgA
	svc := base + "/services/" + site.ID
	post := svc + "/static-files"
	body := map[string]any{"source": "mcp", "ttl_seconds": 3600, "auto_viewer": true, "directory_listing": true, "files": []map[string]string{
		{"path": "index.html", "content": "private-body"},
		{"path": "assets/文 档.txt", "content": "aGVsbG8=", "encoding": "base64"},
	}}
	var first staticPublishResponse
	w.owner.must(201, "POST", post, body, &first)
	if first.Unchanged || first.Trigger != "mcp" || first.StaticFileCount != 2 || !strings.HasPrefix(first.URL, "https://") {
		t.Fatalf("publish result %+v", first)
	}
	checkStaticLogs(t, w, site.ID, first.Deployment)
	var siteAfter core.Service
	w.owner.must(200, "GET", svc, nil, &siteAfter)
	if !siteAfter.Static.AutoViewer || !siteAfter.Static.DirectoryListing || siteAfter.Static.ExpiresAt == nil {
		t.Fatalf("config %+v", siteAfter.Static)
	}
	depPath := "/deployments/" + first.ID + "/static-files"
	var snapshot staticSnapshot
	w.owner.must(200, "GET", base+depPath, nil, &snapshot)
	if snapshot.FileCount != 2 || len(snapshot.Files) != 2 || snapshot.Files[0].Path != "assets/文 档.txt" || snapshot.RawBytes != 17 {
		t.Fatalf("manifest %+v", snapshot)
	}
	file := w.owner.must(200, "GET", base+depPath+"/assets/"+url.PathEscape("文 档.txt"), nil, nil)
	if string(file.body) != "hello" || file.header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(file.header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("file %+v", file)
	}
	w.owner.must(404, "GET", base+depPath+"/_berth_manifest.json", nil, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	otherBase := "/orgs/" + other.ID
	w.owner.must(404, "POST", otherBase+"/services/"+site.ID+"/static-files", body, nil)
	w.owner.must(404, "GET", otherBase+depPath, nil, nil)
	w.owner.must(404, "GET", otherBase+depPath+"/index.html", nil, nil)
	os := h.db.Org(w.orgA)
	if err := os.UpdateDeploymentStatus(t.Context(), first.ID, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	checkStaticLogs(t, w, site.ID, first.Deployment)
	body["base_deployment_id"] = "dep_old"
	var info map[string]any
	conflict := w.owner.must(409, "POST", post, body, &info)
	if !bytes.Contains(conflict.body, []byte("version_conflict")) || info["live_deployment_id"] != first.ID || info["live_trigger"] != "mcp" {
		t.Fatalf("conflict %s", conflict.body)
	}
	body["base_deployment_id"] = first.ID
	body["ttl_seconds"] = 0
	var dup staticPublishResponse
	w.owner.must(200, "POST", post, body, &dup)
	if !dup.Unchanged || dup.ID != first.ID {
		t.Fatalf("duplicate %+v", dup)
	}
	updated, err := os.Service(t.Context(), site.ID)
	if err != nil || updated.Static.ExpiresAt != nil {
		t.Fatalf("expiry not cleared %v %+v", err, updated)
	}
	body["force"] = true
	var forced core.Deployment
	w.owner.must(201, "POST", post, body, &forced)
	if forced.ID == first.ID {
		t.Fatal("force ignored")
	}
	var rb core.Deployment
	w.owner.must(201, "POST", base+"/deployments/"+first.ID+"/rollback", nil, &rb)
	w.owner.must(200, "GET", base+"/deployments/"+rb.ID+"/static-files", nil, &snapshot)
	if snapshot.DeploymentID != rb.ID || snapshot.SHA256 != first.StaticBundleSHA256 {
		t.Fatalf("rollback manifest %+v", snapshot)
	}
	if err := os.DeleteStaticBundle(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	w.owner.must(404, "GET", base+depPath, nil, nil)
}

func TestStaticUploadZipSingleFileAndValidation(t *testing.T) {
	_, w, site := staticFixture(t)
	svc := "/orgs/" + w.orgA + "/services/" + site.ID
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("private-body"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		source string
		status int
	}{
		{"bundle.zip", buf.Bytes(), "cli", 201},
		{"report.html", []byte("private-body"), "web", 201},
		{"bogus.zip", []byte("bad data"), "web", 422},
		{"_berth_manifest.json", []byte("bad"), "cli", 422},
	} {
		res := w.owner.must(tc.status, "POST", svc+"/static-upload?source="+tc.source+"&filename="+tc.name, tc.data, nil)
		if tc.status != 201 {
			continue
		}
		var d core.Deployment
		if err := json.Unmarshal(res.body, &d); err != nil {
			t.Fatal(err)
		}
		if d.StaticFileCount != 1 || d.Trigger != map[string]string{"web": "upload", "cli": "cli"}[tc.source] {
			t.Fatalf("%+v", d)
		}
		checkStaticLogs(t, w, site.ID, &d)
		w.owner.must(200, "GET", "/orgs/"+w.orgA+"/deployments/"+d.ID+"/static-files/index.html", nil, nil)
	}
	for _, at := range []time.Time{time.Now().Add(-time.Hour), time.Now().Add(366 * 24 * time.Hour)} {
		w.owner.must(422, "PATCH", svc, map[string]any{"static": map[string]any{"expires_at": at}}, nil)
	}
	for _, file := range []map[string]string{
		{"path": "../a", "content": "bad"}, {"path": ".git/config", "content": "bad"}, {"path": "a", "encoding": "base64", "content": "bad!"}, {"path": "a"},
	} {
		w.owner.must(422, "POST", svc+"/static-files", map[string]any{"files": []any{file}}, nil)
	}
	w.owner.must(422, "POST", svc+"/static-files", map[string]any{"ttl_seconds": 31536001}, nil)
}

func TestStaticRulesReplaceAndPendingPublishConflict(t *testing.T) {
	h, w, site := staticFixture(t)
	svc := "/orgs/" + w.orgA + "/services/" + site.ID
	patch := func(settings map[string]any) *core.StaticConfig {
		var updated core.Service
		w.owner.must(200, "PATCH", svc, map[string]any{"static": settings}, &updated)
		return updated.Static
	}
	patch(map[string]any{
		"headers":   []core.StaticHeader{{Path: "/*", Headers: map[string]string{"X-Old": "remove", "X-Site": "v1"}}},
		"redirects": []core.StaticRedirect{{From: "/old", To: "/one", Status: 301, Force: true}},
	})
	changed := patch(map[string]any{
		"headers":   []core.StaticHeader{{Path: "/*", Headers: map[string]string{"X-Site": "v2"}}},
		"redirects": []core.StaticRedirect{{From: "/old", To: "/two", Status: 302}},
	})
	if len(changed.Headers) != 1 || len(changed.Headers[0].Headers) != 1 || changed.Headers[0].Headers["X-Site"] != "v2" || len(changed.Redirects) != 1 || changed.Redirects[0].Force {
		t.Fatalf("stale rule fields: %+v", changed)
	}
	body := map[string]any{"base_deployment_id": "", "files": []map[string]string{{"path": "index.html", "content": "hello"}}}
	var first, second staticPublishResponse
	w.owner.must(201, "POST", svc+"/static-files", body, &first)
	w.owner.must(409, "POST", svc+"/static-files", body, nil)
	if err := h.db.Org(w.orgA).UpdateDeploymentStatus(t.Context(), first.ID, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	partial := patch(map[string]any{"redirects": []core.StaticRedirect{}})
	if len(partial.Headers) != 1 || len(partial.Redirects) != 0 {
		t.Fatalf("partial patch: %+v", partial)
	}
	if len(patch(map[string]any{"headers": []core.StaticHeader{}}).Headers) != 0 {
		t.Fatal("header not cleared")
	}
	body["base_deployment_id"] = first.ID
	w.owner.must(201, "POST", svc+"/static-files", body, &second)
	if second.Unchanged || first.ID == second.ID {
		t.Fatal("changed rules must trigger publish")
	}
}

func TestStaticSnapshotReadBounds(t *testing.T) {
	h, w, site := staticFixture(t)
	base := "/orgs/" + w.orgA
	var d core.Deployment
	w.owner.must(201, "POST", base+"/services/"+site.ID+"/static-upload?filename=book.txt", bytes.Repeat([]byte{'x'}, (4<<20)+1), &d)
	read := base + "/deployments/" + d.ID + "/static-files"
	w.owner.must(413, "GET", read+"/book.txt", nil, nil)
	h.s.staticReads.limit = 1
	w.owner.must(429, "GET", read, nil, nil)
}

func TestStaticPublishRespectsReleaseFreeze(t *testing.T) {
	_, w, site := staticFixture(t)
	base := "/orgs/" + w.orgA
	w.owner.must(200, "PUT", base+"/release-policy", map[string]any{"freezes": []any{onceFreeze(-time.Hour, time.Hour)}}, nil)
	for _, source := range []string{"web", "cli", "mcp"} {
		svc := base + "/services/" + site.ID
		files := map[string]any{"source": source, "force": true, "files": []map[string]string{{"path": "index.html", "content": "hello"}}}
		for _, res := range [][]byte{
			w.owner.must(409, "POST", svc+"/static-files", files, nil).body,
			w.owner.must(409, "POST", svc+"/static-upload?filename=report.html&force=true&source="+source, []byte("hello"), nil).body,
		} {
			if !bytes.Contains(res, []byte("release_frozen")) {
				t.Fatalf("%s publish: %s", source, res)
			}
		}
	}
}
