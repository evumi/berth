package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPackStaticDirTarGzAndBerthIgnore(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".berthignore", "# ignore maps and draft dir\n*.map\n[Dd]rafts/\n!keep.map\n!Drafts/secret.html\nassets/**/*.txt\n**/tmp/**/x.js\n图?.txt\n")
	mustWrite(".git/HEAD", "ref: refs/heads/main\n")
	mustWrite(".DS_Store", "junk")
	mustWrite("index.html", "<h1>hello</h1>")
	mustWrite("assets/app.js", "console.log(1)")
	mustWrite("assets/app.js.map", "sourcemap")
	mustWrite("keep.map", "kept")
	mustWrite("drafts/secret.html", "nope")
	mustWrite("other/Drafts/secret.html", "nope")
	mustWrite("assets/x.txt", "nope")
	mustWrite("assets/a/b/x.txt", "nope")
	mustWrite("tmp/x.js", "nope")
	mustWrite("src/tmp/path/sub/x.js", "nope")
	mustWrite("图𐀀.txt", "nope")

	var buf bytes.Buffer
	count, total, err := packStaticDirTarGz(root, &buf)
	if err != nil {
		t.Fatalf("packStaticDirTarGz: %v", err)
	}
	if count != 3 || total == 0 {
		t.Fatalf("got count=%d total=%d, want 3 files", count, total)
	}

	gz, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		names = append(names, hdr.Name)
	}
	want := []string{"assets/app.js", "index.html", "keep.map"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("archived names = %v, want %v", names, want)
	}
}

func TestPackStaticDirRejectsSymlinkAndReserved(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/passwd", filepath.Join(root, "leak")); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
		var buf bytes.Buffer
		if _, _, err := packStaticDirTarGz(root, &buf); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	})

	t.Run("reserved _berth", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "_berth"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "_berth", "x"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, _, err := packStaticDirTarGz(root, &buf); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved path error, got %v", err)
		}
	})

	t.Run("reserved .__berth_br and .__berth_gz", func(t *testing.T) {
		for _, dirName := range []string{".__berth_br", ".__berth_gz"} {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, dirName), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, dirName, "index.html"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if _, _, err := packStaticDirTarGz(root, &buf); err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("expected reserved path error for %s, got %v", dirName, err)
			}
		}
	})

	t.Run("empty dir", func(t *testing.T) {
		root := t.TempDir()
		var buf bytes.Buffer
		if _, _, err := packStaticDirTarGz(root, &buf); err == nil {
			t.Fatal("expected error for empty directory")
		}
	})
}

func TestDeployStaticDirCommand(t *testing.T) {
	siteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>Hi</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "_redirects"), []byte("/old / 301\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var gotPath, gotEnv, gotMsg, gotCT string
	var gotFiles []string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs/org_test/services/svc_test/static-upload":
			gotPath = r.URL.Path
			gotEnv = r.URL.Query().Get("environment_id")
			gotMsg = r.URL.Query().Get("message")
			gotCT = r.Header.Get("Content-Type")
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer gz.Close()
			tr := tar.NewReader(gz)
			gotFiles = nil
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				gotFiles = append(gotFiles, h.Name)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"dep_static1","status":"queued","static_file_count":2}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/org_test/deployments/dep_static1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: status\ndata: {\"status\":\"staging\",\"message\":\"staging to edge\"}\n\n")
			io.WriteString(w, "event: status\ndata: {\"status\":\"live\",\"message\":\"live\"}\n\n")
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/org_test/deployments/dep_static1/build-log":
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, "uploaded 2 files\n")
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/org_test/deployments/dep_static1":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"dep_static1","status":"live","static_file_count":2}`)
		default:
			http.NotFound(w, r)
		}
	})

	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)

	// 1. Without --env or --wait
	var out, stderr bytes.Buffer
	err := Run(context.Background(), []string{
		"deploy",
		"--org", "org_test",
		"--service", "svc_test",
		"--dir", siteDir,
		"--message", "v1",
		"--panel", server.URL,
		"--config-dir", s.dir,
	}, &out, &stderr, "test")
	if err != nil {
		t.Fatalf("deploy --dir failed: %v (stderr=%s)", err, stderr.String())
	}
	if gotPath != "/api/v1/orgs/org_test/services/svc_test/static-upload" {
		t.Fatalf("path=%q", gotPath)
	}
	if gotEnv != "" || gotMsg != "v1" || gotCT != "application/gzip" {
		t.Fatalf("env=%q msg=%q ct=%q", gotEnv, gotMsg, gotCT)
	}
	if !reflect.DeepEqual(gotFiles, []string{"_redirects", "index.html"}) {
		t.Fatalf("uploaded files=%v", gotFiles)
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("stdout not JSON: %s", out.String())
	}

	// 2. With --env and --wait
	out.Reset()
	stderr.Reset()
	err = Run(context.Background(), []string{
		"deploy",
		"--org", "org_test",
		"--service", "svc_test",
		"--env", "env_prod",
		"--dir", siteDir,
		"--wait",
		"--panel", server.URL,
		"--config-dir", s.dir,
	}, &out, &stderr, "test")
	if err != nil {
		t.Fatalf("deploy --dir --wait failed: %v (stderr=%s)", err, stderr.String())
	}
	if gotEnv != "env_prod" {
		t.Fatalf("env=%q want env_prod", gotEnv)
	}
	if !strings.Contains(out.String(), `"status": "live"`) && !strings.Contains(out.String(), `"status":"live"`) {
		t.Fatalf("expected live deployment JSON, got: %s", out.String())
	}
}
