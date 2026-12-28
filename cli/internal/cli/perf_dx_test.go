package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestDefaultPanelLockFreeFastPath(t *testing.T) {
	s := store{dir: t.TempDir()}
	if err := os.Chmod(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.savePanel("https://panel.example"); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(s.dir, "config.json.lock")
	_ = os.Remove(lockPath)

	got, err := s.defaultPanel(context.Background())
	if err != nil || got != "https://panel.example" {
		t.Fatalf("defaultPanel = %q, %v", got, err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock-free fast path created %s unexpectedly", lockPath)
	}
}

func TestTokenCacheAndPersistedEndpointsSkipDiscovery(t *testing.T) {
	var discoveryCalls, refreshCalls, revokeCalls atomic.Int32
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			refreshCalls.Add(1)
			io.WriteString(w, `{"access_token":"fresh-access","refresh_token":"fresh-refresh","token_type":"Bearer","expires_in":3600}`)
		case "/oauth/revoke":
			revokeCalls.Add(1)
			w.WriteHeader(200)
		case "/api/v1/me":
			io.WriteString(w, `{"user":{"id":"usr_1"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	// Wrap server to count discovery calls too.
	counting := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			refreshCalls.Add(1)
			io.WriteString(w, `{"access_token":"fresh-access","refresh_token":"fresh-refresh","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if r.URL.Path == "/oauth/revoke" {
			revokeCalls.Add(1)
			w.WriteHeader(200)
			return
		}
		http.NotFound(w, r)
	})
	_ = server

	s := store{dir: t.TempDir()}
	if err := os.Chmod(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed expired token WITH persisted endpoints -> refresh must skip OIDC discovery!
	if err := s.save(&credentials{
		Panel:              counting.URL,
		Token:              &oauth2.Token{AccessToken: "old", RefreshToken: "ref", TokenType: "Bearer", Expiry: time.Now().Add(-time.Minute)},
		TokenEndpoint:      counting.URL + "/oauth/token",
		RevocationEndpoint: counting.URL + "/oauth/revoke",
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := accessToken(context.Background(), s, counting.URL, transport())
	if err != nil || tok != "fresh-access" {
		t.Fatalf("refresh: tok=%q err=%v", tok, err)
	}
	if refreshCalls.Load() != 1 || discoveryCalls.Load() != 0 {
		t.Fatalf("refreshCalls=%d discoveryCalls=%d", refreshCalls.Load(), discoveryCalls.Load())
	}

	// Second call must hit in-memory token cache without creating or acquiring .lock.
	lockPath := s.path(counting.URL) + ".lock"
	_ = os.Remove(lockPath)
	tok2, err := accessToken(context.Background(), s, counting.URL, transport())
	if err != nil || tok2 != "fresh-access" {
		t.Fatalf("cached accessToken = %q, %v", tok2, err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("cached accessToken acquired lock file %s", lockPath)
	}

	// Logout uses persisted revocation endpoint without discovery.
	if err := logout(context.Background(), s, counting.URL, transport()); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if revokeCalls.Load() != 1 {
		t.Fatalf("revokeCalls = %d, want 1", revokeCalls.Load())
	}
}

func TestIdempotentRetryOnTransientStatus(t *testing.T) {
	oldBase := httpRetryBase
	httpRetryBase = time.Millisecond
	t.Cleanup(func() { httpRetryBase = oldBase })

	var getAttempts, postAttempts atomic.Int32
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			n := getAttempts.Add(1)
			if n < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"ok":true}`)
			return
		}
		postAttempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)

	var out bytes.Buffer
	if err := request(context.Background(), s, server.URL, transport(), http.MethodGet, "/me", nil, &out); err != nil {
		t.Fatalf("GET retry failed: %v", err)
	}
	if getAttempts.Load() != 3 {
		t.Fatalf("GET attempts = %d, want 3", getAttempts.Load())
	}
	// Non-idempotent POST must never retry.
	if err := request(context.Background(), s, server.URL, transport(), http.MethodPost, "/me", []byte(`{}`), &out); err == nil {
		t.Fatal("POST expected 503 error")
	}
	if postAttempts.Load() != 1 {
		t.Fatalf("POST attempts = %d, want 1", postAttempts.Load())
	}
}

func TestPublishAutomaticDeltaPatchFastPath(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_SERVICE", "BERTH_PROJECT", "BERTH_ENV", "BERTH_TOKEN"} {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	t.Chdir(root)
	if err := os.Mkdir("dist", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct{ name, body string }{
		{"index.html", "<h1>v1</h1>"},
		{"app.js", "console.log('unchanged')"},
		{"style.css", "body{color:black}"},
		{"old.txt", "remove me"},
	} {
		if err := os.WriteFile(filepath.Join("dist", f.name), []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var uploads, patches atomic.Int32
	var patchPayload map[string]any
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/orgs/org_1/projects/prj_1/services":
			io.WriteString(w, `{"id":"svc_site"}`)
		case "POST /api/v1/orgs/org_1/services/svc_site/static-upload":
			uploads.Add(1)
			io.WriteString(w, `{"id":"dep_1","environment_id":"env_1","static_bundle_sha256":"sha1","status":"live","url":"https://site.example.test"}`)
		case "PATCH /api/v1/orgs/org_1/services/svc_site/static-files":
			patches.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&patchPayload)
			io.WriteString(w, `{"id":"dep_2","environment_id":"env_1","static_bundle_sha256":"sha2","status":"live","url":"https://site.example.test"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	t.Setenv("BERTH_PANEL", server.URL)
	t.Setenv("BERTH_CONFIG_DIR", s.dir)

	var out, errOut bytes.Buffer
	if err := Run(t.Context(), []string{"publish", "./dist", "--org", "org_1", "--project", "prj_1", "--name", "Site"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("first publish: %v (%s)", err, errOut.String())
	}
	if uploads.Load() != 1 || patches.Load() != 0 {
		t.Fatalf("after first publish: uploads=%d patches=%d", uploads.Load(), patches.Load())
	}

	// Edit 1 file and delete 1 file; keep 2 files unchanged -> automatic delta PATCH!
	if err := os.WriteFile("dist/index.html", []byte("<h1>v2</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove("dist/old.txt"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := Run(t.Context(), []string{"publish"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("second publish: %v (%s)", err, errOut.String())
	}
	if uploads.Load() != 1 || patches.Load() != 1 {
		t.Fatalf("expected delta patch fast path: uploads=%d patches=%d", uploads.Load(), patches.Load())
	}
	if patchPayload["base_deployment_id"] != "dep_1" {
		t.Fatalf("base_deployment_id = %v, want dep_1", patchPayload["base_deployment_id"])
	}
	upserts, _ := patchPayload["upsert"].([]any)
	deletes, _ := patchPayload["delete"].([]any)
	if len(upserts) != 1 || len(deletes) != 1 || deletes[0] != "old.txt" {
		t.Fatalf("unexpected delta patch: upserts=%v deletes=%v", upserts, deletes)
	}
	if !strings.Contains(errOut.String(), "2 unchanged skipped") {
		t.Fatalf("expected delta progress note, got %q", errOut.String())
	}
}

func TestLinkPrecedenceCompletionStatusAndTTY(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV", "BERTH_PANEL", "BERTH_TOKEN"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "packages", "web")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	// 1. berth link writes .berth/project.json with zero secrets.
	var out, errOut bytes.Buffer
	if err := Run(t.Context(), []string{"link", "--org", "org_linked", "--project", "prj_linked", "--service", "svc_linked", "--env", "env_linked"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("berth link: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, projectLinkRelPath))
	if err != nil || !strings.Contains(string(raw), `"org": "org_linked"`) || strings.Contains(string(raw), "secret") {
		t.Fatalf("project.json = %q err=%v", raw, err)
	}

	// Child subdirectory inherits parent .berth/project.json!
	t.Chdir(sub)

	// 2. berth status fetches service + instances + deployments + domains in parallel using linked defaults.
	var calls atomic.Int32
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v1/orgs/org_linked/services/svc_linked":
			io.WriteString(w, `{"id":"svc_linked","name":"web","kind":"app","replicas":2}`)
		case "/api/v1/orgs/org_linked/services/svc_linked/instances":
			io.WriteString(w, `{"items":[{"id":"ins_1","status":"healthy","node_id":"nod_1"}]}`)
		case "/api/v1/orgs/org_linked/services/svc_linked/deployments":
			io.WriteString(w, `{"items":[{"id":"dep_1","status":"live","created_at":"2026-12-01T00:00:00Z"}]}`)
		case "/api/v1/orgs/org_linked/services/svc_linked/domains":
			io.WriteString(w, `{"items":[{"hostname":"web.example.com"}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	t.Setenv("BERTH_PANEL", server.URL)
	t.Setenv("BERTH_CONFIG_DIR", s.dir)

	out.Reset()
	errOut.Reset()
	if err := Run(t.Context(), []string{"status"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("berth status: %v", err)
	}
	if calls.Load() != 4 {
		t.Fatalf("berth status calls = %d, want 4", calls.Load())
	}
	for _, want := range []string{"Service: web (svc_linked)", "https://web.example.com", "ins_1", "dep_1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status output missing %q:\n%s", want, out.String())
		}
	}

	// JSON mode.
	out.Reset()
	if err := Run(t.Context(), []string{"status", "--json"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("berth status --json: %v", err)
	}
	if !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"svc_linked"`) {
		t.Fatalf("status --json invalid: %s", out.String())
	}

	// Precedence: BERTH_ORG overrides .berth/project.json, and flag overrides BERTH_ORG.
	t.Setenv("BERTH_ORG", "org_env")
	var gotPath string
	server2 := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, `{"id":"svc_linked"}`)
	})
	seed(t, s, server2.URL, false)
	t.Setenv("BERTH_PANEL", server2.URL)
	if err := Run(t.Context(), []string{"service", "get"}, io.Discard, io.Discard, "test"); err != nil {
		t.Fatalf("env override: %v", err)
	}
	if gotPath != "/api/v1/orgs/org_env/services/svc_linked" {
		t.Fatalf("env precedence path = %q", gotPath)
	}
	if err := Run(t.Context(), []string{"service", "get", "--org", "org_flag"}, io.Discard, io.Discard, "test"); err != nil {
		t.Fatalf("flag override: %v", err)
	}
	if gotPath != "/api/v1/orgs/org_flag/services/svc_linked" {
		t.Fatalf("flag precedence path = %q", gotPath)
	}

	// 3. berth completion bash|zsh|fish
	for _, sh := range []struct{ name, want string }{
		{"bash", "_berth_completions"},
		{"zsh", "#compdef berth"},
		{"fish", "complete -c berth"},
	} {
		out.Reset()
		if err := Run(t.Context(), []string{"completion", sh.name}, &out, &errOut, "test"); err != nil {
			t.Fatalf("completion %s: %v", sh.name, err)
		}
		if !strings.Contains(out.String(), sh.want) || !strings.Contains(out.String(), "service") || !strings.Contains(out.String(), "status") {
			t.Fatalf("completion %s missing expected content", sh.name)
		}
	}

	// 4. TTY stage duration timers & clickable URL vs piped silence.
	t.Chdir(dir)
	if err := Run(t.Context(), []string{"link", "--unlink"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("unlink: %v", err)
	}

	deploySrv := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/orgs/org_a/services/svc_a/deployments":
			io.WriteString(w, `{"id":"dep_tty","status":"queued"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_tty/stream":
			sseEvents(w, "status", `{"status":"building"}`, "build_log", `{"chunk":"ok\n"}`, "status", `{"status":"live"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_tty/build-log":
			io.WriteString(w, "ok\n")
		case "GET /api/v1/orgs/org_a/deployments/dep_tty":
			io.WriteString(w, `{"id":"dep_tty","status":"live","url":"https://app.example.test"}`)
		default:
			http.NotFound(w, r)
		}
	})
	seed(t, s, deploySrv.URL, false)
	t.Setenv("BERTH_PANEL", deploySrv.URL)

	// Piped (non-TTY): NO ANSI escape codes!
	out.Reset()
	errOut.Reset()
	if err := Run(t.Context(), []string{"deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a", "--wait"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("piped deploy: %v", err)
	}
	if strings.Contains(errOut.String(), "\x1b") || strings.Contains(out.String(), "\x1b") {
		t.Fatalf("piped output contained ANSI escapes: err=%q out=%q", errOut.String(), out.String())
	}

	// Simulated TTY on stderr: stage durations and OSC 8 clickable link emitted on errOut, stdout stays clean JSON!
	oldTTY := isTTYFunc
	isTTYFunc = func(w io.Writer) bool { return w == &errOut }
	t.Cleanup(func() { isTTYFunc = oldTTY })

	out.Reset()
	errOut.Reset()
	if err := Run(t.Context(), []string{"deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a", "--wait"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("tty deploy: %v", err)
	}
	if !strings.Contains(errOut.String(), "✓ building") || !strings.Contains(errOut.String(), "\x1b]8;;https://app.example.test\x1b\\") {
		t.Fatalf("tty stderr missing stage timer or OSC 8 link: %q", errOut.String())
	}
	if !json.Valid(out.Bytes()) || strings.Contains(out.String(), "\x1b") {
		t.Fatalf("tty stdout must stay clean JSON: %q", out.String())
	}
}

func TestLinkUnlinkInChildAndUnlinkedDirs(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "packages", "web")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	var out, errOut bytes.Buffer

	// Unlinking when nothing is linked anywhere must not claim a file was removed.
	if err := Run(t.Context(), []string{"link", "--unlink"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("unlink unlinked dir: %v", err)
	}
	if strings.Contains(out.String(), "removed") || !strings.Contains(out.String(), "Not linked") {
		t.Fatalf("unlinked message = %q, want Not linked without removed", out.String())
	}

	// Link parent, then try --unlink from child: must fail and leave parent link intact.
	out.Reset()
	if err := Run(t.Context(), []string{"link", "--org", "org_parent"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("link parent: %v", err)
	}
	t.Chdir(child)
	out.Reset()
	errOut.Reset()
	err := Run(t.Context(), []string{"link", "--unlink"}, &out, &errOut, "test")
	if err == nil {
		t.Fatalf("unlink in child directory falsely succeeded: out=%q", out.String())
	}
	if !strings.Contains(err.Error(), "active link") {
		t.Fatalf("unexpected child unlink error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(parent, projectLinkRelPath)); statErr != nil {
		t.Fatalf("parent link was removed from child unlink: %v", statErr)
	}

	// Link child too, then --unlink in child removes only child link and notes parent still applies.
	out.Reset()
	if err := Run(t.Context(), []string{"link", "--org", "org_child"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("link child: %v", err)
	}
	out.Reset()
	if err := Run(t.Context(), []string{"link", "--unlink"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("unlink child own link: %v", err)
	}
	if !strings.Contains(out.String(), "parent link") {
		t.Fatalf("expected parent link notice, got %q", out.String())
	}
	if _, statErr := os.Stat(filepath.Join(child, projectLinkRelPath)); !os.IsNotExist(statErr) {
		t.Fatalf("child link should have been removed: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(parent, projectLinkRelPath)); statErr != nil {
		t.Fatalf("parent link should remain intact: %v", statErr)
	}

	// Unlink in parent removes parent link cleanly.
	t.Chdir(parent)
	out.Reset()
	if err := Run(t.Context(), []string{"link", "--unlink"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("unlink parent: %v", err)
	}
	if !strings.Contains(out.String(), "removed") {
		t.Fatalf("expected removed message, got %q", out.String())
	}
	if _, statErr := os.Stat(filepath.Join(parent, projectLinkRelPath)); !os.IsNotExist(statErr) {
		t.Fatalf("parent link should have been removed: %v", statErr)
	}
}

func TestLinkPrecedenceForMCPAndPublish(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV", "BERTH_PANEL", "BERTH_TOKEN"} {
		t.Setenv(k, "")
	}

	type panelRec struct {
		url      string
		hits     atomic.Int32
		lastPath atomic.Value
		lastEnv  atomic.Value
	}
	makePanel := func(label string) *panelRec {
		rec := &panelRec{}
		srv := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
			rec.hits.Add(1)
			rec.lastPath.Store(r.Method + " " + r.URL.Path)
			rec.lastEnv.Store(r.URL.Query().Get("environment_id"))
			switch {
			case r.URL.Path == "/api/v1/me":
				io.WriteString(w, `{"user":{"id":"usr_1"}}`)
			case strings.HasSuffix(r.URL.Path, "/static-upload"):
				io.WriteString(w, `{"id":"dep_1","environment_id":"env_link","static_bundle_sha256":"sha1","status":"live","url":"https://`+label+`.example.test"}`)
			case strings.Contains(r.URL.Path, "/services/"):
				io.WriteString(w, `{"id":"svc_ok","panel":"`+label+`"}`)
			default:
				http.NotFound(w, r)
			}
		})
		rec.url = srv.URL
		return rec
	}

	savedP := makePanel("saved")
	linkP := makePanel("link")
	envP := makePanel("env")
	flagP := makePanel("flag")

	s := store{dir: t.TempDir()}
	for _, p := range []*panelRec{savedP, linkP, envP, flagP} {
		seed(t, s, p.url, false)
	}
	// Make savedP the saved default panel in config.json.
	if err := s.savePanel(savedP.url); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BERTH_CONFIG_DIR", s.dir)

	root := t.TempDir()
	sub := filepath.Join(root, "app")
	distDir := filepath.Join(sub, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<h1>hi</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	if err := Run(t.Context(), []string{
		"link", "--panel", linkP.url, "--org", "org_link", "--project", "prj_link", "--service", "svc_link", "--env", "env_link",
	}, io.Discard, io.Discard, "test"); err != nil {
		t.Fatalf("berth link: %v", err)
	}
	// Run from child directory to also verify upward discovery.
	t.Chdir(sub)

	// --- 1. berth mcp precedence: Flags > BERTH_* > .berth/project.json > saved defaults ---
	t.Run("mcp_link_beats_saved_default", func(t *testing.T) {
		var errOut bytes.Buffer
		cs := serveMCP(t, &errOut, "--config-dir", s.dir)
		isErr, text := mcpCall(t, cs, "berth_read", map[string]any{"command": "service get", "args": map[string]any{}})
		if isErr || !strings.Contains(text, `"panel":"link"`) {
			t.Fatalf("expected link panel + linked org/service, got isErr=%v text=%s err=%s", isErr, text, errOut.String())
		}
		if got, _ := linkP.lastPath.Load().(string); got != "GET /api/v1/orgs/org_link/services/svc_link" {
			t.Fatalf("linkP path = %q", got)
		}
		if savedP.hits.Load() != 0 {
			t.Fatalf("saved panel should not be called when .berth/project.json sets panel")
		}
	})

	t.Run("mcp_env_beats_link", func(t *testing.T) {
		t.Setenv("BERTH_PANEL", envP.url)
		t.Setenv("BERTH_ORG", "org_env")
		t.Setenv("BERTH_SERVICE", "svc_env")
		cs := serveMCP(t, io.Discard, "--config-dir", s.dir)
		isErr, text := mcpCall(t, cs, "berth_read", map[string]any{"command": "service get", "args": map[string]any{}})
		if isErr || !strings.Contains(text, `"panel":"env"`) {
			t.Fatalf("expected env panel, got isErr=%v text=%s", isErr, text)
		}
		if got, _ := envP.lastPath.Load().(string); got != "GET /api/v1/orgs/org_env/services/svc_env" {
			t.Fatalf("envP path = %q", got)
		}
		// Overriding BERTH_ORG/BERTH_SERVICE must not leak link.Environment into mcp defaults.
		isErr, text = mcpCall(t, cs, "berth_context", nil)
		if isErr || strings.Contains(text, `"env_link"`) {
			t.Fatalf("mcp context leaked link env across BERTH_ORG/BERTH_SERVICE: %s", text)
		}
	})

	t.Run("mcp_flag_beats_env", func(t *testing.T) {
		t.Setenv("BERTH_PANEL", envP.url)
		t.Setenv("BERTH_ORG", "org_env")
		cs := serveMCP(t, io.Discard, "--panel", flagP.url, "--config-dir", s.dir)
		isErr, text := mcpCall(t, cs, "berth_read", map[string]any{"command": "service get", "args": map[string]any{"org": "org_flag", "service": "svc_flag"}})
		if isErr || !strings.Contains(text, `"panel":"flag"`) {
			t.Fatalf("expected flag panel, got isErr=%v text=%s", isErr, text)
		}
		if got, _ := flagP.lastPath.Load().(string); got != "GET /api/v1/orgs/org_flag/services/svc_flag" {
			t.Fatalf("flagP path = %q", got)
		}
	})

	// --- 2. berth publish precedence: Flags > BERTH_* > .berth/project.json > saved defaults (.berth/site.json & default panel) ---
	// Seed a stale .berth/site.json pointing at saved org/service to verify .berth/project.json beats it.
	if err := os.MkdirAll(filepath.Join(sub, ".berth"), 0o700); err != nil {
		t.Fatal(err)
	}
	staleSite := `{"org":"org_site","project":"prj_site","service":"svc_site","environment":"env_site","input":"dist"}`
	if err := os.WriteFile(filepath.Join(sub, stateName), []byte(staleSite), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2a. .berth/project.json beats saved default panel and .berth/site.json.
	var out, errOut bytes.Buffer
	if err := Run(t.Context(), []string{"publish", "./dist", "--force"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("publish with link: %v (%s)", err, errOut.String())
	}
	if got, _ := linkP.lastPath.Load().(string); got != "POST /api/v1/orgs/org_link/services/svc_link/static-upload" {
		t.Fatalf("publish link path = %q", got)
	}
	if gotEnv, _ := linkP.lastEnv.Load().(string); gotEnv != "env_link" {
		t.Fatalf("publish link env = %q, want env_link", gotEnv)
	}
	if savedP.hits.Load() != 0 {
		t.Fatalf("saved panel hit unexpectedly")
	}

	// 2b. BERTH_* env overrides .berth/project.json without leaking link.Environment across org/service.
	t.Setenv("BERTH_PANEL", envP.url)
	t.Setenv("BERTH_ORG", "org_env")
	t.Setenv("BERTH_SERVICE", "svc_env")
	out.Reset()
	errOut.Reset()
	if err := Run(t.Context(), []string{"publish", "./dist", "--force"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("publish with env override: %v (%s)", err, errOut.String())
	}
	if got, _ := envP.lastPath.Load().(string); got != "POST /api/v1/orgs/org_env/services/svc_env/static-upload" {
		t.Fatalf("publish env path = %q", got)
	}
	if gotEnv, _ := envP.lastEnv.Load().(string); gotEnv != "" {
		t.Fatalf("publish env override leaked link env = %q, want empty", gotEnv)
	}

	// 2c. CLI flags override BERTH_* env and .berth/project.json.
	out.Reset()
	errOut.Reset()
	if err := Run(t.Context(), []string{"publish", "./dist", "--panel", flagP.url, "--org", "org_flag", "--service", "svc_flag", "--env", "env_flag", "--force"}, &out, &errOut, "test"); err != nil {
		t.Fatalf("publish with flag override: %v (%s)", err, errOut.String())
	}
	if got, _ := flagP.lastPath.Load().(string); got != "POST /api/v1/orgs/org_flag/services/svc_flag/static-upload" {
		t.Fatalf("publish flag path = %q", got)
	}
	if gotEnv, _ := flagP.lastEnv.Load().(string); gotEnv != "env_flag" {
		t.Fatalf("publish flag env = %q, want env_flag", gotEnv)
	}
}
