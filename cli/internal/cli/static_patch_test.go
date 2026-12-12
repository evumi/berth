package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStaticPatchUsesBoundVersionAndFollowsSSE(t *testing.T) {
	publishFixture(t, "prj_1")
	if err := os.Remove("page.html"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("content.source", []byte("Hello 世界"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bin", []byte{0, 1, 255}, 0600); err != nil {
		t.Fatal(err)
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "PATCH /api/v1/orgs/org_a/services/svc_old/static-files":
			body, _ := io.ReadAll(r.Body)
			want := `{"source":"cli","base_deployment_id":"dep_old","environment_id":"env_old","message":"refresh","upsert":[{"path":"report.md","content":"Hello 世界"},{"path":"assets/image.png","content":"AAH/","encoding":"base64"}],"delete":["old.txt"]}`
			if !sameJSON(body, []byte(want)) {
				t.Errorf("patch: %s", body)
			}
			io.WriteString(w, `{"id":"dep_new","status":"queued","static_bundle_sha256":"abc","environment_id":"env_old","url":"https://example.test"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_new/stream":
			sseEvents(w, "build_log", `{"chunk":"==> Patch\\n"}`, "status", `{"status":"staging"}`, "status", `{"status":"switching"}`, "status", `{"status":"live"}`)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	}
	out, progress, err := runWith(t, handler, "", "static", "patch", "--file", "report.md=content.source", "--file", "assets/image.png=bin", "--delete", "old.txt", "-m", "refresh")
	if err != nil || out != "https://example.test\n" || !strings.Contains(progress, "==> Patch") || !strings.Contains(progress, "switching") {
		t.Fatalf("patch: %v %s %s", err, out, progress)
	}
	checkPublishBinding(t, "svc_old", "dep_new", "")
	b, err := os.ReadFile(stateName)
	var st staticSiteState
	if err != nil || json.Unmarshal(b, &st) != nil || st.LastSHA != "abc" || st.Input != "page.html" || st.Project != "prj_1" || bytes.Contains(b, []byte("Hello")) {
		t.Fatalf("binding: %s %v", b, err)
	}
}

func TestStaticPatchNoWaitAndConflict(t *testing.T) {
	publishFixture(t, "prj_1")
	var attempts int
	handler := func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || !bytes.Contains(body, []byte(`"base_deployment_id":"dep_old"`)) {
			t.Error(r.Method, string(body))
		}
		if attempts == 1 {
			io.WriteString(w, `{"id":"dep_pending","status":"queued","url":"https://docs.example"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":{"code":"version_conflict","message":"Changed"},"live_deployment_id":"dep_other"}`)
	}
	if out, _, err := runWith(t, handler, "", "static", "patch", "--delete", "one.txt", "--no-wait"); err != nil || !strings.Contains(out, "queued") {
		t.Fatal(err, out)
	}
	checkPublishBinding(t, "svc_old", "dep_old", "dep_pending")
	if _, _, err := runWith(t, handler, "", "static", "patch", "--delete", "two.txt"); err == nil || !strings.Contains(err.Error(), "dep_other") || attempts != 2 {
		t.Fatal(err, attempts)
	}
	checkPublishBinding(t, "svc_old", "dep_old", "dep_pending")
}

func TestStaticPatchFirstBindAndGuardedPendingRetry(t *testing.T) {
	t.Chdir(t.TempDir())
	var attempts int
	handler := func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, _ := io.ReadAll(r.Body)
		switch attempts {
		case 1:
			if bytes.Contains(body, []byte("base_deployment_id")) {
				t.Error("first patch must let the panel pin its initial live snapshot")
			}
			io.WriteString(w, `{"id":"dep_new","status":"queued","url":"https://docs.example"}`)
		case 2:
			if !bytes.Contains(body, []byte(`"base_deployment_id":""`)) {
				t.Error("the pending patch must not silently rebase onto someone else's changes")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":{"code":"version_conflict","message":"Changed"},"live_deployment_id":"dep_new"}`)
		case 3:
			if !bytes.Contains(body, []byte(`"base_deployment_id":"dep_new"`)) {
				t.Error(string(body))
			}
			io.WriteString(w, `{"id":"dep_live","status":"live","unchanged":true,"url":"https://docs.example"}`)
		}
	}
	if _, _, err := runWith(t, handler, "", "static", "patch", "--org", "org_a", "--service", "svc_a", "--delete", "a", "--no-wait"); err != nil {
		t.Fatal(err)
	}
	checkPublishBinding(t, "svc_a", "", "dep_new")
	if out, _, err := runWith(t, handler, "", "static", "patch", "--delete", "b", "--json"); err != nil || !strings.Contains(out, "unchanged") || attempts != 3 {
		t.Fatal(err, out)
	}
	checkPublishBinding(t, "svc_a", "dep_live", "")
	if _, _, err := runWith(t, handler, "", "publish"); err == nil || !strings.Contains(err.Error(), "no full upload path") || attempts != 3 {
		t.Fatal("patch-only binding must not publish the whole working directory", err)
	}
}

func TestStaticPatchRejectsInvalidChanges(t *testing.T) {
	publishFixture(t, "prj")
	if err := os.Symlink("page.html", "link"); err != nil {
		t.Skip(err)
	}
	for _, flags := range [][]string{
		{}, {"--file", "missing-local"}, {"--file", "a=link"}, {"--file", "../x=page.html"}, {"--file", "x=."}, {"--file", "x=.berth/site.json"},
		{"--delete", ".berth/site.json"}, {"--delete", "a", "--delete", "a"}, {"--file", "a=page.html", "--delete", "a"},
		{"--delete", "a", "--force", "--base-deployment-id", "dep_old"}, {"--delete", "a", "--base-deployment-id", "../bad"},
		{"--upsert", `[{"path":"a"}]`}, {"--upsert", "[]"}, {"--upsert", `[{"path":"a","content":"text","encoding":"utf-32"}]`},
	} {
		_, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected request", r.URL)
		}, "", append([]string{"static", "patch"}, flags...)...)
		if err == nil {
			t.Fatalf("accepted %v", flags)
		}
	}
	checkPublishBinding(t, "svc_old", "dep_old", "")
}

func TestPublishArtifactInferenceOnlyOnCreate(t *testing.T) {
	for _, tc := range []struct{ file, kind string }{
		{"README.MD", "doc"}, {"sample.csv", "data"}, {"input.tsv", "data"}, {"data.json", "data"}, {"map.svg", "diagram"}, {"dist/guide.markdown", "doc"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Chdir(t.TempDir())
			src := tc.file
			if strings.HasPrefix(src, "dist/") {
				if err := os.Mkdir("dist", 0700); err != nil {
					t.Fatal(err)
				}
				src = "dist"
			}
			if err := os.WriteFile(filepath.FromSlash(tc.file), []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/orgs/org_a/projects/prj_1/services":
					var in struct {
						Static map[string]any `json:"static"`
					}
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Static["artifact_kind"] != tc.kind || in.Static["auto_viewer"] != true {
						t.Errorf("create %v %v", in, err)
					}
					io.WriteString(w, `{"id":"svc_a"}`)
				case "/api/v1/orgs/org_a/services/svc_a/static-upload":
					if q := r.URL.Query(); q.Has("artifact_kind") || q.Has("auto_viewer") {
						t.Error("changed persistent settings on deploy", q)
					}
					io.WriteString(w, `{"id":"dep_1","status":"live","url":"https://docs.example"}`)
				default:
					t.Error(r.URL)
				}
			}
			if _, _, err := runWith(t, handler, "", "publish", src, "--org", "org_a", "--project", "prj_1"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := runWith(t, handler, "", "publish"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStaticForkAndSandboxWaitKeepBinding(t *testing.T) {
	publishFixture(t, "prj_1")
	for _, args := range [][]string{
		{"static", "fork", "--org", "org_a", "--service", "svc_old", "--name", "New", "--wait"},
		{"sandbox", "publish", "--org", "org_a", "--sandbox", "sbx_1", "--path", "report.md", "--project", "prj_1", "--wait"},
	} {
		out, log, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/orgs/org_a/deployments/dep_new/stream" {
				sseEvents(w, "build_log", `{"chunk":"==> Switching"}`, "status", `{"status":"live"}`)
				return
			}
			io.WriteString(w, `{"service_id":"svc_new","deployment_id":"dep_new","url":"https://copy.example","status":"queued"}`)
		}, "", args...)
		if err != nil || !strings.Contains(log, "Switching") || !strings.Contains(out, "live") || !strings.Contains(out, "https://copy.example") || !strings.Contains(out, "svc_new") {
			t.Fatal(args, err, out, log)
		}
		checkPublishBinding(t, "svc_old", "dep_old", "")
	}
}
