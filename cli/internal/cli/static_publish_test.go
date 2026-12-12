package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/cli/catalog"
)

func staticTestArchive(t *testing.T, r *http.Request, path string) {
	t.Helper()
	q := r.URL.Query()
	if q.Get("strip_root") != "false" || q.Get("promote_single_html") != "false" {
		t.Errorf("packed directory must preserve paths: %v", q)
	}
	gz, err := gzip.NewReader(r.Body)
	if err != nil {
		t.Error(err)
		return
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil || h.Name != path {
		t.Errorf("archive header %v %v", h, err)
		return
	}
	if b, err := io.ReadAll(tr); err != nil || string(b) != "test-content" {
		t.Errorf("archive contents: %v", err)
	}
	if h, err := tr.Next(); err != io.EOF {
		t.Errorf("unexpected additional entry: %v %v", h, err)
	}
}

func TestPublishCreateUpdateVersionConflictAndForce(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_SERVICE", "BERTH_PROJECT", "BERTH_ENV", "BERTH_TOKEN"} {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	t.Chdir(root)
	if err := os.Mkdir("dist", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("dist/index.html", []byte("test-content"), 0600); err != nil {
		t.Fatal(err)
	}
	var created, uploaded, followed int
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/orgs/org_1/projects/prj_1/services":
			created++
			var in struct {
				Kind, Name string
				Source     struct{ Type string }
				Public     bool
				Port       *int
				Static     struct {
					ExpiresAt time.Time `json:"expires_at"`
					AutoEvumi *bool     `json:"auto_evumi"`
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Kind != "static" || in.Name != "Docs" || in.Source.Type != "static" || !in.Public || in.Port == nil || *in.Port != 0 {
				t.Errorf("unexpected create: %+v (%v)", in, err)
			}
			if ttl := time.Until(in.Static.ExpiresAt); ttl > 7*24*time.Hour || ttl < 7*24*time.Hour-time.Minute || in.Static.AutoEvumi != nil {
				t.Errorf("wrong expiry or explicit analytics setting: %+v", in.Static)
			}
			io.WriteString(w, `{"id":"svc_docs"}`)
		case "POST /api/v1/orgs/org_1/services/svc_docs/static-upload":
			uploaded++
			staticTestArchive(t, r, "index.html")
			q := r.URL.Query()
			if q.Get("source") != "cli" {
				t.Error(q)
			}
			switch uploaded {
			case 1:
				if !q.Has("base_deployment_id") || q.Get("base_deployment_id") != "" {
					t.Errorf("new sites must require an empty base: %v", q)
				}
				for k, v := range map[string]string{"ttl_seconds": "604800", "message": "v1", "auto_viewer": "true", "spa_fallback": "false", "directory_listing": "true", "clean_urls": "false"} {
					if q.Get(k) != v {
						t.Errorf("wanted %s=%s in %v", k, v, q)
					}
				}
				io.WriteString(w, `{"id":"dep_1","environment_id":"env_1","static_bundle_sha256":"sha1","status":"queued","url":"https://docs.example.test"}`)
			case 2:
				if q.Get("base_deployment_id") != "dep_1" || q.Get("environment_id") != "env_1" || q.Has("ttl_seconds") || q.Has("auto_viewer") {
					t.Error(q)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"error":{"code":"version_conflict","message":"The live deployment changed."},"live_deployment_id":"dep_live"}`)
			case 3:
				if q.Has("base_deployment_id") || q.Get("force") != "true" {
					t.Error(q)
				}
				io.WriteString(w, `{"id":"dep_3","environment_id":"env_1","static_bundle_sha256":"sha3","status":"live","url":"https://docs.example.test"}`)
			case 4:
				if q.Get("base_deployment_id") != "dep_3" {
					t.Error(q)
				}
				io.WriteString(w, `{"id":"dep_4","environment_id":"env_1","status":"queued","url":"https://docs.example.test"}`)
			}
		case "GET /api/v1/orgs/org_1/deployments/dep_1/stream":
			followed++
			sseEvents(w, "status", `{"status":"staging"}`, "build_log", `{"chunk":"==> Staging\n"}`, "status", `{"status":"live"}`)
		default:
			t.Errorf("request %v", r.URL)
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	t.Setenv("BERTH_PANEL", server.URL)
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	var out, progress bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		progress.Reset()
		return Run(t.Context(), args, &out, &progress, "test")
	}
	err := run("publish", "./dist", "--org", "org_1", "--project", "prj_1", "--name", "Docs", "-m", "v1", "--spa=false", "--directory-listing", "--auto-viewer", "--clean-urls=false", "--ttl", "7d")
	if err != nil || out.String() != "https://docs.example.test\n" || !strings.Contains(progress.String(), "==> Staging") {
		t.Fatalf("initial: %v, %s, %s", err, out.String(), progress.String())
	}
	checkState := func(id, sha string) {
		t.Helper()
		var st staticSiteState
		b, err := os.ReadFile(stateName)
		if err != nil || json.Unmarshal(b, &st) != nil || st.LastID != id || st.LastSHA != sha || st.Service != "svc_docs" || st.Project != "prj_1" || st.Input != "dist" || bytes.Contains(b, []byte("secret")) {
			t.Fatalf("state: %s %v", b, err)
		}
	}
	checkState("dep_1", "sha1")
	if err := run("publish"); err == nil || !strings.Contains(err.Error(), "berth static files --deployment dep_live") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("conflict %v", err)
	}
	checkState("dep_1", "sha1")
	if err := run("static", "publish", "--force", "--json"); err != nil || !json.Valid(out.Bytes()) {
		t.Fatalf("force %v %s", err, out.String())
	}
	checkState("dep_3", "sha3")
	if err := run("publish", "--no-wait"); err != nil || !strings.Contains(out.String(), "queued") {
		t.Fatalf("no-wait %v %s", err, out.String())
	}
	if created != 1 || uploaded != 4 || followed != 1 {
		t.Fatalf("calls %d %d %d", created, uploaded, followed)
	}
}

func TestPublishBindExistingSite(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("page.html", []byte("page"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, base string
		flags      []string
		conflict   bool
	}{
		{"first bind requires no live deployment", "", []string{"page.html", "--service", "svc_a"}, true},
		{"reviewed live ID", "dep_live", []string{"page.html", "--service", "svc_a", "--base-deployment-id", "dep_live"}, false},
		{"newer ID overrides saved binding", "dep_reviewed", []string{"--base-deployment-id", "dep_reviewed"}, false},
		{"another environment", "", []string{"--env", "env_b"}, true},
		{"another service", "", []string{"--service", "svc_b"}, true},
	} {
		t.Log(tt.name)
		handler := func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if !q.Has("base_deployment_id") || q.Get("base_deployment_id") != tt.base || q.Has("force") {
				t.Errorf("wanted explicit base %q in %v", tt.base, q)
			}
			if tt.conflict {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"error":{"code":"version_conflict","message":"Changed"},"live_deployment_id":"dep_live"}`)
				return
			}
			io.WriteString(w, `{"id":"dep_new","status":"live","environment_id":"env_a","url":"https://docs.example.test"}`)
		}
		_, _, err := runWith(t, handler, "", append([]string{"publish", "--org", "org_a"}, tt.flags...)...)
		if tt.conflict {
			if err == nil || !strings.Contains(err.Error(), "--base-deployment-id dep_live") {
				t.Fatalf("missing conflict recovery: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublishRejectsInvalidBase(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"--service", "svc", "--base-deployment-id", "../dep_1"},
		{"--service", "svc", "--base-deployment-id="},
		{"--service", "svc", "--base-deployment-id", "dep_1", "--force"},
		{"--project", "prj", "--base-deployment-id", "dep_1"},
	} {
		_, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected request", r.URL)
		}, "", append([]string{"publish", "--org", "org_a"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "base-deployment-id") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestPublishDirectoryPreservesOnlyNestedFile(t *testing.T) {
	for _, path := range []string{"assets/app.js", "docs/page.html"} {
		t.Run(path, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("test-content"), 0600); err != nil {
				t.Fatal(err)
			}
			handler := func(w http.ResponseWriter, r *http.Request) {
				staticTestArchive(t, r, path)
				io.WriteString(w, `{"id":"dep_1","status":"live","url":"https://example.test"}`)
			}
			if _, _, err := runWith(t, handler, "", "publish", "--org", "o", "--service", "s", root); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublishSingleFileAndArchives(t *testing.T) {
	for _, name := range []string{"one.html", "a file.pdf", "dist.zip", "site.tgz", "site.tar.gz", "build.tar"} {
		t.Run(name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(input, []byte("payload"), 0600); err != nil {
				t.Fatal(err)
			}
			handler := func(expectBase bool) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					q := r.URL.Query()
					if q.Get("filename") != name || string(b) != "payload" || r.ContentLength != 7 {
						t.Errorf("file %v %d", r.URL, r.ContentLength)
					}
					if q.Has("strip_root") || q.Has("promote_single_html") || q.Has("base_deployment_id") != expectBase {
						t.Errorf("raw file expectBase=%t: %v", expectBase, q)
					}
					io.WriteString(w, `{"id":"dep_1","status":"live","unchanged":true,"url":"https://example.test"}`)
				}
			}
			out, _, err := runWith(t, handler(true), "", "publish", "--org", "o", "--service", "s", input, "--json")
			if err != nil || !strings.Contains(out, "unchanged") {
				t.Fatalf("publish: %v %s", err, out)
			}
			if _, _, err = runWith(t, handler(false), "", "deploy", "--org", "o", "--service", "s", "--dir", input); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublishRejectsUnsafeInputAndInvalidTTL(t *testing.T) {
	for _, tt := range []string{"-1h", "1ms", "1.23s", "366d", "30", "nonsense"} {
		if _, err := catalog.StaticTTL(tt); err == nil {
			t.Errorf("accepted %q", tt)
		}
	}
	for ttl, want := range map[string]int{"365d": 31536000, "24h": 86400, "7d": 604800, "0": 0, "1h30m": 5400} {
		if got, err := catalog.StaticTTL(ttl); err != nil || got != want {
			t.Errorf("ttl=%q: %d %v", ttl, got, err)
		}
	}
	root := t.TempDir()
	src := filepath.Join(root, "page.html")
	if err := os.WriteFile(src, []byte("sensitive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, filepath.Join(root, ".berthignore")); err != nil {
		t.Skip(err)
	}
	if _, err := openStaticInput(t.Context(), root); err == nil {
		t.Fatal("accepted linked ignore file")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".berth")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := staticBinding(root); err == nil {
		t.Fatal("accepted linked state directory")
	}
}

func TestPublishAutoEvumi(t *testing.T) {
	for _, tc := range []struct {
		flag string
		want bool
	}{
		{"--auto-evumi", true}, {"--auto-evumi=false", false},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("page.html", []byte("hello"), 0600); err != nil {
				t.Fatal(err)
			}
			for i, args := range [][]string{
				{"publish", "page.html", "--org", "org_1", "--project", "prj_1", tc.flag},
				{"publish", tc.flag},
				{"publish"},
			} {
				_, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/orgs/org_1/projects/prj_1/services":
						var in struct {
							Static map[string]any `json:"static"`
						}
						if err := json.NewDecoder(r.Body).Decode(&in); err != nil || i != 0 || in.Static["auto_evumi"] != tc.want {
							t.Errorf("unexpected service creation: %v (%v)", in, err)
						}
						io.WriteString(w, `{"id":"svc_1"}`)
					case "/api/v1/orgs/org_1/services/svc_1/static-upload":
						q := r.URL.Query()
						if q.Has("auto_evumi") != (i == 1) || i == 1 && q.Get("auto_evumi") != strconv.FormatBool(tc.want) {
							t.Errorf("upload %d: %v", i, q)
						}
						io.WriteString(w, `{"id":"dep_1","status":"live","url":"https://docs.example"}`)
					default:
						t.Error(r.URL)
					}
				}, "", args...)
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestMCPPublishStaticLocalDir(t *testing.T) {
	t.Setenv("BERTH_ORG", "org_1")
	t.Setenv("BERTH_ENV", "")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("test-content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".berth"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, stateName), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-secret" || !strings.Contains(r.UserAgent(), "mcp") {
			t.Errorf("unexpected headers")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/orgs/org_1/services/svc_1/static-upload":
			q := r.URL.Query()
			if q.Get("auto_evumi") != "false" {
				t.Errorf("missing explicit Evumi opt-out: %v", q)
			}
			if q.Get("source") != "mcp" || q.Get("artifact_kind") != "slides" || q.Get("title") != "Demo" || q.Get("tags") != "eng,team" || !q.Has("description") || q.Get("ttl_seconds") != "86400" || q.Get("spa_fallback") != "false" || q.Get("base_deployment_id") != "dep_0" || r.ContentLength <= 0 || r.Header.Get("Content-Type") != "application/gzip" {
				t.Error(q)
			}
			staticTestArchive(t, r, "index.html")
			io.WriteString(w, `{"id":"dep_1","status":"queued","url":"https://docs.example.test","static_file_count":1,"static_bundle_size":402}`)
		case "GET /api/v1/orgs/org_1/deployments/dep_1/stream":
			sseEvents(w, "status", `{"status":"staging"}`, "build_log", `{"chunk":"==> Live\n"}`, "status", `{"status":"live"}`)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	var stderr bytes.Buffer
	cs := serveMCP(t, &stderr, "--panel", server.URL, "--config-dir", s.dir)
	bad, text := mcpCall(t, cs, "berth_publish_static", map[string]any{"service": "svc_1", "dir": root, "artifact_kind": "slides", "title": "Demo", "tags": []string{"eng", "team"}, "description": "", "base_deployment_id": "dep_0", "ttl_seconds": 86400, "spa_fallback": false, "auto_evumi": false})
	if bad || !strings.Contains(text, "https://docs.example.test") || !strings.Contains(text, `"file_count":1`) || !strings.Contains(text, "Live") || strings.Contains(text, "test-content") || strings.Contains(stderr.String(), "test-content") {
		t.Fatalf("%v %s", bad, text)
	}
}

func TestPublishRejectsHardLinksAndReservedEntries(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "index.html")
	if err := os.WriteFile(file, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(dir, "another.html")); err != nil {
		t.Skip(err)
	}
	for _, name := range []string{file, dir} {
		if in, err := openStaticInput(t.Context(), name); err == nil {
			in.Close()
			t.Fatal("accepted a hardlinked input")
		}
	}
	for _, name := range []string{"_berth_manifest.json", "._berth_br", "._berth_gz", "nested/._berth_br/file", "nested/.git/config", "nested/.berth/site.json"} {
		if !isReservedStaticPath(name) {
			t.Errorf("%q is reserved", name)
		}
	}
}

func publishFixture(t *testing.T, project string) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile("page.html", []byte("page"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	state := staticSiteState{Org: "org_a", Project: project, Service: "svc_old", Environment: "env_old",
		LastID: "dep_old", LastSHA: "sha_old", Input: "page.html"}
	if err := state.save(root); err != nil {
		t.Fatal(err)
	}
}

func checkPublishBinding(t *testing.T, service, live, pending string) {
	t.Helper()
	var st staticSiteState
	b, err := os.ReadFile(stateName)
	if err != nil || json.Unmarshal(b, &st) != nil || st.Service != service || st.LastID != live || st.PendingID != pending {
		t.Fatalf("unexpected binding: %s %v", b, err)
	}
}

func TestPublishExplicitCreateDoesNotReuseBinding(t *testing.T) {
	for _, tc := range []struct{ name, project string }{
		{"same project, new name", "prj_new"},
		{"different project", "prj_old"},
		{"previous --service without a project", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publishFixture(t, tc.project)
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/orgs/org_a/projects/prj_new/services":
					io.WriteString(w, `{"id":"svc_new"}`)
				case "/api/v1/orgs/org_a/services/svc_new/static-upload":
					q := r.URL.Query()
					if !q.Has("base_deployment_id") || q.Get("base_deployment_id") != "" || q.Has("environment_id") {
						t.Errorf("inherited old target: %v", q)
					}
					io.WriteString(w, `{"id":"dep_new","status":"live","environment_id":"env_new","url":"https://new.example.test"}`)
				default:
					t.Error("unexpected target", r.URL)
					http.NotFound(w, r)
				}
			}
			if _, _, err := runWith(t, handler, "", "publish", "page.html", "--project", "prj_new", "--name", "new"); err != nil {
				t.Fatal(err)
			}
			checkPublishBinding(t, "svc_new", "dep_new", "")
		})
	}
	t.Run("conflicting explicit targets", func(t *testing.T) {
		publishFixture(t, "prj_old")
		_, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected request", r.URL)
		}, "", "publish", "--service", "svc_old", "--name", "new")
		if err == nil || !strings.Contains(err.Error(), "--name") {
			t.Fatal(err)
		}
		checkPublishBinding(t, "svc_old", "dep_old", "")
	})
}

func TestPublishPendingBinding(t *testing.T) {
	for _, tc := range []struct {
		name, live       string
		noLogs, conflict bool
	}{
		{"failed or cancelled", "dep_old", false, false},
		{"went live", "dep_pending", false, false},
		{"other editor published", "dep_other", false, true},
		{"deployment-only token", "dep_pending", true, false},
		{"no logs and failed", "dep_old", true, false},
		{"no logs and external change", "dep_other", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publishFixture(t, "prj_old")
			attempt := 0
			handler := func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/orgs/org_a/deployments/dep_pending/stream" && tc.noLogs {
					w.WriteHeader(http.StatusForbidden)
					io.WriteString(w, `{"error":{"code":"forbidden","required_scope":"logs:read","message":"permission missing"}}`)
					return
				}
				if r.Method != "POST" || r.URL.Path != "/api/v1/orgs/org_a/services/svc_old/static-upload" {
					t.Errorf("unexpected request %v", r.URL)
					http.NotFound(w, r)
					return
				}
				attempt++
				q := r.URL.Query()
				base := q.Get("base_deployment_id")
				body, _ := io.ReadAll(r.Body)
				if q.Has("force") || q.Get("environment_id") != "env_old" || string(body) != "page" {
					t.Errorf("bad guarded request %s %q", r.URL, body)
				}
				if attempt == 1 {
					if base != "dep_old" {
						t.Error(base)
					}
					io.WriteString(w, `{"id":"dep_pending","status":"queued","environment_id":"env_old","url":"https://example.test"}`)
					return
				}
				if base != tc.live {
					w.WriteHeader(http.StatusConflict)
					io.WriteString(w, `{"error":{"code":"version_conflict","message":"changed"},"live_deployment_id":"`+tc.live+`"}`)
					return
				}
				io.WriteString(w, `{"id":"dep_next","environment_id":"env_old","status":"live","url":"https://example.test"}`)
			}
			args := []string{"publish"}
			if !tc.noLogs {
				args = append(args, "--no-wait")
			}
			out, progress, err := runWith(t, handler, "", args...)
			if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, "queued") || tc.noLogs && !strings.Contains(progress, "logs:read") {
				t.Fatalf("accepted response: %q %q %v", out, progress, err)
			}
			checkPublishBinding(t, "svc_old", "dep_old", "dep_pending")
			_, _, err = runWith(t, handler, "", "publish")
			if tc.conflict {
				if err == nil || !strings.Contains(err.Error(), "version_conflict") || attempt != 2 {
					t.Fatalf("expected conflict, got %v (%d calls)", err, attempt)
				}
				checkPublishBinding(t, "svc_old", "dep_old", "dep_pending")
			} else {
				if err != nil {
					t.Fatal(err)
				}
				checkPublishBinding(t, "svc_old", "dep_next", "")
			}
		})
	}
}

func TestPublishFailedStreamDoesNotAdvanceLive(t *testing.T) {
	for _, status := range []string{"failed", "cancelled", "unrelated denial"} {
		t.Run(status, func(t *testing.T) {
			publishFixture(t, "prj_old")
			_, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					io.WriteString(w, `{"id":"dep_new","status":"queued","environment_id":"env_old"}`)
					return
				}
				if status == "unrelated denial" {
					w.WriteHeader(http.StatusForbidden)
					io.WriteString(w, `{"error":{"code":"forbidden","message":"project access denied"}}`)
					return
				}
				sseEvents(w, "status", `{"status":"staging"}`, "build_log", `{"chunk":"staging"}`, "status", `{"status":"`+status+`"}`)
			}, "", "publish")
			if err == nil {
				t.Fatal("expected an error")
			}
			pending := ""
			if status == "unrelated denial" {
				pending = "dep_new"
			}
			checkPublishBinding(t, "svc_old", "dep_old", pending)
		})
	}
}
