package traefik

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type fakeTraefik struct {
	srv      *httptest.Server
	services atomic.Value // []string
}

func newFakeTraefik(t *testing.T) *fakeTraefik {
	f := &fakeTraefik{}
	f.services.Store([]string{"api@internal"})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/http/services" {
			w.WriteHeader(404)
			return
		}
		var out []map[string]string
		for _, s := range f.services.Load().([]string) {
			out = append(out, map[string]string{"name": s})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// Init drops temp files a crash left in the staging dir (they are never renamed into place).
func TestInitSweepsStaleStagingFiles(t *testing.T) {
	w := newWriter(t, "")
	stale := filepath.Join(w.Dir, stagingDir, ".tmp-berth.yaml-123")
	keep := filepath.Join(w.Dir, stagingDir, "other")
	for _, p := range []string{stale, keep} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp file kept: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unrelated file removed: %v", err)
	}
}

func newWriter(t *testing.T, api string) *Writer {
	base := t.TempDir()
	w := &Writer{
		Dir:            filepath.Join(base, "dynamic"),
		StateFile:      filepath.Join(base, "routes-state.json"),
		APIURL:         api,
		ConfirmTimeout: 300 * time.Millisecond,
		PollInterval:   10 * time.Millisecond,
	}
	if err := w.Init(); err != nil {
		t.Fatal(err)
	}
	return w
}

func mode(t *testing.T, p string) os.FileMode {
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestApplyWritesAndConfirms(t *testing.T) {
	ft := newFakeTraefik(t)
	w := newWriter(t, ft.srv.URL)
	// Traefik "loads" the service shortly after the write
	go func() {
		time.Sleep(50 * time.Millisecond)
		ft.services.Store([]string{"api@internal", "svc-a@file"})
	}()
	yaml := "tls:\n  certificates:\n    - certFile: ${BERTH_CERT_DIR}/c1.crt\n"
	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version:        "5",
		TraefikYaml:    []byte(yaml),
		Certs:          []*agentpb.CertFile{{Name: "c1", CertPem: []byte("CERT"), KeyPem: []byte("KEY")}},
		ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.Confirmed || res.Version != "5" {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
	got, _ := os.ReadFile(filepath.Join(w.Dir, "berth.yaml"))
	abs, _ := filepath.Abs(filepath.Join(w.Dir, "certs"))
	if !strings.Contains(string(got), abs+"/c1.crt") {
		t.Fatalf("token not replaced: %s", got)
	}
	for _, p := range []string{"berth.yaml", "certs/c1.crt", "certs/c1.key"} {
		if m := mode(t, filepath.Join(w.Dir, p)); m != 0o600 {
			t.Fatalf("%s mode %v", p, m)
		}
	}
	// no temp files left behind
	entries, _ := os.ReadDir(w.Dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}

	// next version drops the cert: file removed; older version ignored
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "6", TraefikYaml: []byte("http: {}\n")})
	if err != nil || !res.Confirmed || warn != "" {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
	if _, err := os.Stat(filepath.Join(w.Dir, "certs", "c1.key")); !os.IsNotExist(err) {
		t.Fatalf("stale key not removed: %v", err)
	}
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "10", TraefikYaml: []byte("x")})
	if err != nil || res.Version != "10" {
		t.Fatal(err)
	}
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "9", TraefikYaml: []byte("old")})
	if err != nil || res.Version != "10" || res.Confirmed || !strings.Contains(warn, "stale") {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
	got, _ = os.ReadFile(filepath.Join(w.Dir, "berth.yaml"))
	if string(got) != "x" {
		t.Fatalf("old version overwrote config: %q", got)
	}

	// the version survives a restart (new Writer, same state file)
	w2 := &Writer{Dir: w.Dir, StateFile: w.StateFile, APIURL: ft.srv.URL}
	_, warn, _ = w2.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "8", TraefikYaml: []byte("old")})
	if !strings.Contains(warn, "stale") {
		t.Fatalf("version not persisted: %q", warn)
	}
}

func TestApplyNotConfirmed(t *testing.T) {
	ft := newFakeTraefik(t)
	w := newWriter(t, ft.srv.URL)
	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "1", TraefikYaml: []byte("a"), ExpectServices: []string{"never", "other@docker"},
	})
	if err != nil || res.Confirmed || !strings.Contains(warn, "never@file") || !strings.Contains(warn, "other@docker") {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
	// Traefik API down
	w.APIURL = "http://127.0.0.1:1"
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "2", TraefikYaml: []byte("a"), ExpectServices: []string{"x"}})
	if err != nil || res.Confirmed || warn == "" {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
}

// A node without an edge still applies a document that routes to it: those routers point at a
// closed port (fail closed), everything else applies.
func TestApplyWithoutEdgeFailsClosed(t *testing.T) {
	ft := newFakeTraefik(t)
	w := newWriter(t, ft.srv.URL)
	doc := "http:\n  services:\n    berth-edge:\n      loadBalancer:\n        servers:\n          - url: " + EdgeURLToken + "\n    svc-a:\n      loadBalancer: {}\n"
	if _, _, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "1", TraefikYaml: []byte(doc)}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(w.Dir, configFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), EdgeURLToken) || !strings.Contains(string(b), "url: "+EdgeClosedURL) || !strings.Contains(string(b), "svc-a") {
		t.Fatalf("written:\n%s", b)
	}
	w.EdgeURL = "http://127.0.0.1:18090"
	if _, _, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: "2", TraefikYaml: []byte(doc)}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(w.Dir, configFile))
	if !strings.Contains(string(b), "url: http://127.0.0.1:18090") {
		t.Fatalf("written:\n%s", b)
	}
}

func TestApplyRejectsBadCertNames(t *testing.T) {
	w := newWriter(t, "http://127.0.0.1:1")
	for _, name := range []string{"../x", "a/b", "", ".hidden", "a..b"} {
		_, _, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
			Version: "1", Certs: []*agentpb.CertFile{{Name: name, CertPem: []byte("c"), KeyPem: []byte("k")}},
		})
		if err == nil {
			t.Fatalf("name %q accepted", name)
		}
	}
}

func TestVersionLess(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"9", "10", true},
		{"10", "9", false},
		{"2026-01-02T00:00:00Z", "2026-01-03T00:00:00Z", true},
		{"5", "5", false},
	}
	for _, tt := range tests {
		if got := versionLess(tt.a, tt.b); got != tt.want {
			t.Errorf("%s<%s = %v", tt.a, tt.b, got)
		}
	}
}

func TestWriteFileIfChangedLstatAndSymlink(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cert.pem")
	content := []byte("CERT-DATA")

	if err := writeFileIfChanged(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	// Identical regular file + matching mode skips rewrite.
	if err := writeFileIfChanged(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(past) {
		t.Fatalf("unchanged file was rewritten: modtime=%v want=%v", st.ModTime(), past)
	}

	// Wrong permissions trigger rewrite even with identical content.
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeFileIfChanged(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, p); got != 0o600 {
		t.Fatalf("mode = %v, want 0600", got)
	}

	// Symlink with matching target content & mode must NOT be kept as a symlink; it is replaced.
	target := filepath.Join(dir, "outside.pem")
	if err := os.WriteFile(target, content, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.pem")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	if err := writeFileIfChanged(link, content, 0o600); err != nil {
		t.Fatal(err)
	}
	lst, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !lst.Mode().IsRegular() || lst.Mode().Perm() != 0o600 {
		t.Fatalf("symlink was not replaced with regular 0600 file: mode=%v", lst.Mode())
	}
}
