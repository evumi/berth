package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestServiceFilesAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/environments/" + w.prod + "/services/" + w.svc + "/files"
	const content = "basic_auth_users:\n  admin: hunter3-very-secret\n"

	var f serviceFileView
	r := w.owner.must(200, "PUT", base, map[string]any{"path": "/etc/prometheus/web.yml", "content": content}, &f)
	if f.Mode != 0o444 || f.UID != 0 || f.Size != len(content) || f.ID == "" {
		t.Fatalf("defaults %+v", f)
	}
	if strings.Contains(string(r.body), "hunter3") {
		t.Fatal("put response returned the content")
	}
	sum := sha256.Sum256([]byte(content))
	if strings.Contains(strings.ToLower(string(r.body)), "sha256") || strings.Contains(string(r.body), hex.EncodeToString(sum[:])) {
		t.Fatalf("put response carries a digest of the content: %s", r.body)
	}
	// Replace by path: the same row, new size.
	var again serviceFileView
	w.owner.must(200, "PUT", base, map[string]any{"path": "/etc/prometheus/web.yml", "content": "x: 1\n", "mode": 0o600, "uid": 65534, "gid": 65534}, &again)
	if again.ID != f.ID || again.Size != 5 || again.Mode != 0o600 || again.UID != 65534 {
		t.Fatalf("replace %+v", again)
	}
	w.owner.must(200, "PUT", base, map[string]any{"path": "/etc/prometheus/web.yml", "content": content}, nil)

	var l list[serviceFileView]
	r = w.owner.must(200, "GET", base, nil, &l)
	if len(l.Items) != 1 || strings.Contains(string(r.body), "hunter3") || strings.Contains(string(r.body), `"content"`) || strings.Contains(strings.ToLower(string(r.body)), "sha256") {
		t.Fatalf("list %s", r.body)
	}

	// The preview environment of the same service has none: files are not inherited (rule 7).
	var prev list[serviceFileView]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/environments/"+w.preview+"/services/"+w.svc+"/files", nil, &prev)
	if len(prev.Items) != 0 {
		t.Fatalf("preview has %d files", len(prev.Items))
	}

	// The stored file reaches deployment decrypted, and only there.
	got, err := h.box.ResolveServiceFiles(context.Background(), h.db.Org(w.orgA), w.prod, w.svc)
	if err != nil || len(got) != 1 || string(got[0].Content) != content {
		t.Fatalf("resolve: %v %+v", err, got)
	}

	for name, body := range map[string]map[string]any{
		"relative":  {"path": "etc/x", "content": "x"},
		"proc":      {"path": "/proc/self/x", "content": "x"},
		"dev":       {"path": "/dev/x", "content": "x"},
		"unclean":   {"path": "/etc/../x", "content": "x"},
		"no body":   {"path": "/etc/x"},
		"too large": {"path": "/etc/x", "content": strings.Repeat("a", 64<<10+1)},
		"bad mode":  {"path": "/etc/x", "content": "x", "mode": 0o4755},
		"inside":    {"path": "/etc/prometheus/web.yml/x", "content": "x"},
	} {
		if r := w.owner.do("PUT", base, body); r.status != 422 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// A volume hides files under its mount path.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"volumes": []map[string]any{{"name": "data", "mount_path": "/data"}}}, nil)
	if r := w.owner.do("PUT", base, map[string]any{"path": "/data/config.yml", "content": "x"}); r.status != 422 || !strings.Contains(string(r.body), "volume") {
		t.Errorf("under a volume: %d %s", r.status, r.body)
	}

	// Count limit: 16 files.
	for i := 1; i < 16; i++ {
		w.owner.must(200, "PUT", base, map[string]any{"path": "/etc/f" + itoa(i), "content": "x"}, nil)
	}
	if r := w.owner.do("PUT", base, map[string]any{"path": "/etc/f16", "content": "x"}); r.status != 422 {
		t.Errorf("17th file: %d", r.status)
	}

	// Another service's id in the path, an unknown file id: 404.
	w.owner.must(404, "DELETE", "/orgs/"+w.orgA+"/environments/"+w.prod+"/services/"+w.svc2+"/files/"+f.ID, nil, nil)
	w.owner.must(204, "DELETE", base+"/"+f.ID, nil, nil)
	w.owner.must(404, "DELETE", base+"/"+f.ID, nil, nil)

	acts := auditActions(t, w)
	if !strings.Contains(strings.Join(acts, ","), "service_file.set") || !strings.Contains(strings.Join(acts, ","), "service_file.delete") {
		t.Fatalf("audit %v", acts)
	}
	var audit string
	r = w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, nil)
	audit = string(r.body)
	if strings.Contains(audit, "hunter3") || strings.Contains(strings.ToLower(audit), "sha256") || strings.Contains(audit, hex.EncodeToString(sum[:])) {
		t.Fatal("audit holds file content or its digest")
	}
}

func TestServiceFilesOtherOrgAndViewer(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/environments/" + w.prod + "/services/" + w.svc + "/files"
	w.owner.must(200, "PUT", base, map[string]any{"path": "/etc/x", "content": "x"}, nil)

	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	if r := b.do("GET", base, nil); r.status != 404 {
		t.Fatalf("other org list: %d", r.status)
	}
	if r := b.do("PUT", base, map[string]any{"path": "/etc/x", "content": "y"}); r.status != 404 {
		t.Fatalf("other org put: %d", r.status)
	}

	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	if r := viewer.do("PUT", base, map[string]any{"path": "/etc/y", "content": "y"}); r.status != 403 {
		t.Fatalf("viewer put: %d", r.status)
	}
	if r := viewer.do("GET", base, nil); r.status != 200 {
		t.Fatalf("viewer list: %d", r.status)
	}
}

// A compose import with inline configs stores the files encrypted in production, never shows
// their content, and a file: source is refused with a message that says what to do.
func TestComposeImportConfigsAndEntrypoint(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/compose"
	doc := `
services:
  prom:
    image: prom/prometheus:v3.0.0
    entrypoint: ["/bin/prometheus"]
    command: ["--config.file=/etc/prometheus/prometheus.yml"]
    configs:
      - source: prom
        target: /etc/prometheus/prometheus.yml
configs:
  prom:
    content: "basic_auth: {password: import-file-secret-value}\n"
`
	var res importResult
	r := c.must(201, "POST", path, map[string]string{"compose_yaml": doc}, &res)
	if strings.Contains(string(r.body), "import-file-secret") || len(res.Services) != 1 {
		t.Fatalf("import %s", r.body)
	}
	svc := res.Services[0]
	if len(svc.Entrypoint) != 1 || svc.Entrypoint[0] != "/bin/prometheus" {
		t.Fatalf("entrypoint %v", svc.Entrypoint)
	}
	var l list[serviceFileView]
	r = c.must(200, "GET", "/orgs/"+w.orgA+"/environments/"+w.prod+"/services/"+svc.ID+"/files", nil, &l)
	if len(l.Items) != 1 || l.Items[0].Path != "/etc/prometheus/prometheus.yml" || strings.Contains(string(r.body), "import-file-secret") {
		t.Fatalf("files %s", r.body)
	}
	files, err := h.box.ResolveServiceFiles(context.Background(), h.db.Org(w.orgA), w.prod, svc.ID)
	if err != nil || len(files) != 1 || !strings.Contains(string(files[0].Content), "import-file-secret-value") {
		t.Fatalf("resolve %v", err)
	}
	if strings.Contains(string(h.rawDB()), "import-file-secret-value") {
		t.Fatal("file content stored in plain text")
	}
	if r := c.do("POST", path, map[string]string{"compose_yaml": "services:\n  x:\n    image: a:1\n    configs: [c]\nconfigs:\n  c: {file: ./c.yml}\n"}); r.status != 422 || !strings.Contains(string(r.body), "content:") {
		t.Fatalf("file source: %d %s", r.status, r.body)
	}
}

// Databases that start as cluster members are never given config files, so storing one is
// refused; a database that starts like any container (a single libSQL) takes them.
func TestServiceFilesRefusedOnClusterDatabases(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	for kind, want := range map[string]int{"postgres": 422, "mysql": 422, "redis": 422, "mongodb": 422, "libsql": 200} {
		db := &core.Service{ProjectID: w.project, Slug: "db-" + kind, Name: "db-" + kind, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
		db.Defaults()
		must(t, h.db.Org(w.orgA).CreateService(ctx, db))
		r := w.owner.do("PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/services/"+db.ID+"/files", map[string]any{"path": "/etc/x.conf", "content": "x"})
		if r.status != want {
			t.Errorf("%s: %d %s", kind, r.status, r.body)
		}
		if want == 422 && !strings.Contains(string(r.body), "cluster members") {
			t.Errorf("%s: message %s", kind, r.body)
		}
	}
}

func TestServiceFilesBidirectionalOverlapStaticWorkerAndPlatform(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()

	// 1. Bidirectional volume overlap on PUT (file above volume mount) and on PATCH (new volume overlapping existing file).
	filesURL := "/orgs/" + w.orgA + "/environments/" + w.prod + "/services/" + w.svc + "/files"
	svcURL := "/orgs/" + w.orgA + "/services/" + w.svc
	w.owner.must(200, "PATCH", svcURL, map[string]any{"volumes": []map[string]any{{"name": "sub", "mount_path": "/data/sub"}}}, nil)
	if r := w.owner.do("PUT", filesURL, map[string]any{"path": "/data", "content": "x"}); r.status != 422 || !strings.Contains(string(r.body), "overlaps") {
		t.Fatalf("file above volume mount: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", filesURL, map[string]any{"path": "/app/conf/settings.yml", "content": "x"}, nil)
	// Adding a volume at /app (ancestor of file) must be refused.
	if r := w.owner.do("PATCH", svcURL, map[string]any{"volumes": []map[string]any{{"name": "sub", "mount_path": "/data/sub"}, {"name": "app", "mount_path": "/app"}}}); r.status != 422 || !strings.Contains(string(r.body), "overlaps") {
		t.Fatalf("patch volume above config file: %d %s", r.status, r.body)
	}
	// Adding a volume at /app/conf/settings.yml/child (descendant of file) must be refused.
	if r := w.owner.do("PATCH", svcURL, map[string]any{"volumes": []map[string]any{{"name": "sub", "mount_path": "/data/sub"}, {"name": "child", "mount_path": "/app/conf/settings.yml/child"}}}); r.status != 422 || !strings.Contains(string(r.body), "overlaps") {
		t.Fatalf("patch volume below config file: %d %s", r.status, r.body)
	}

	// 2. Static site and Worker services refuse config files.
	staticSvc := &core.Service{ProjectID: w.project, Slug: "site", Name: "site", Kind: core.ServiceKindStatic, Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/site"}}
	staticSvc.Defaults()
	must(t, h.db.Org(w.orgA).CreateService(ctx, staticSvc))
	if r := w.owner.do("PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/services/"+staticSvc.ID+"/files", map[string]any{"path": "/etc/x", "content": "x"}); r.status != 422 || !strings.Contains(string(r.body), "static") {
		t.Fatalf("static site put file: %d %s", r.status, r.body)
	}

	workerSvc := &core.Service{ProjectID: w.project, Slug: "wk", Name: "wk", Source: core.Source{Type: core.SourceWorker}}
	workerSvc.Defaults()
	must(t, h.db.Org(w.orgA).CreateService(ctx, workerSvc))
	if r := w.owner.do("PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/services/"+workerSvc.ID+"/files", map[string]any{"path": "/etc/x", "content": "x"}); r.status != 422 || !strings.Contains(string(r.body), "Worker") {
		t.Fatalf("worker put file: %d %s", r.status, r.body)
	}

	// 3. userOrg hides platform service config files across all 4 store methods.
	plat := &core.Service{ProjectID: w.project, Slug: "plat-valkey", Name: "plat-valkey", Platform: core.PlatformValkey, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "valkey"}}
	plat.Defaults()
	must(t, h.db.Org(w.orgA).CreateService(ctx, plat))
	pf := &core.ServiceFile{OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, ServiceID: plat.ID, Path: "/etc/valkey.conf", Mode: 0o444}
	must(t, h.box.EncryptServiceFile(ctx, pf, []byte("secret")))
	must(t, h.db.Org(w.orgA).SetServiceFile(ctx, pf))

	uo := userStore{h.db}.Org(w.orgA)
	if _, err := uo.ServiceFile(ctx, pf.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("userOrg.ServiceFile(platform): got %v, want ErrNotFound", err)
	}
	if _, err := uo.ServiceFiles(ctx, w.prod, plat.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("userOrg.ServiceFiles(platform): got %v, want ErrNotFound", err)
	}
	if err := uo.SetServiceFile(ctx, pf); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("userOrg.SetServiceFile(platform): got %v, want ErrNotFound", err)
	}
	if err := uo.DeleteServiceFile(ctx, pf.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("userOrg.DeleteServiceFile(platform): got %v, want ErrNotFound", err)
	}
}
