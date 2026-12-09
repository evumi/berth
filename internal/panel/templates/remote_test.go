package templates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

// entry is a built-in catalog file turned into a remote catalog entry with a new id.
func entry(t *testing.T, file, id string, edit func(map[string]any)) json.RawMessage {
	t.Helper()
	b, err := catalogFS.ReadFile("catalog/" + file + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["id"] = id
	if edit != nil {
		edit(m)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func catalogBody(t *testing.T, entries ...json.RawMessage) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"schema": 1, "templates": entries})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func pointerFor(body []byte) map[string]any {
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	return map[string]any{"schema": 1, "sha256": sha, "size": len(body), "path": "v1/catalog/" + sha + ".json",
		"commit": testCommit, "published_at": "2026-10-31T00:00:00Z"}
}

// catalogServer serves <base>/cat/v1/latest.json and the catalog files it was given.
type catalogServer struct {
	*httptest.Server
	mu      sync.Mutex
	pointer []byte
	files   map[string][]byte
	fail    bool
}

func newCatalogServer(t *testing.T) *catalogServer {
	cs := &catalogServer{files: map[string][]byte{}}
	cs.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			http.Error(w, "credentials sent", http.StatusBadRequest)
			return
		}
		if cs.fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/cat/v1/latest.json" {
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(cs.pointer)
			return
		}
		if b, ok := cs.files[strings.TrimPrefix(r.URL.Path, "/cat/")]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(cs.Close)
	return cs
}

// publish serves body under the path in ptr (pointerFor(body) when ptr is nil).
func (cs *catalogServer) publish(t *testing.T, body []byte, ptr map[string]any) {
	t.Helper()
	if ptr == nil {
		ptr = pointerFor(body)
	}
	p, err := json.Marshal(ptr)
	if err != nil {
		t.Fatal(err)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.pointer = p
	cs.files[fmt.Sprint(ptr["path"])] = body
}

func (cs *catalogServer) url() string { return cs.URL + "/cat/v1/latest.json" }

func newTestRemote(t *testing.T, cs *catalogServer, rawURL, dataDir string, log *slog.Logger) *Remote {
	t.Helper()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r, err := NewRemote(RemoteConfig{URL: rawURL, DataDir: dataDir, Client: cs.Client(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func templateIDs(ts []Template) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.ID
	}
	return out
}

func TestRemoteFetch(t *testing.T) {
	cs := newCatalogServer(t)
	cs.publish(t, catalogBody(t, entry(t, "memos", "remote-memos", nil), entry(t, "vaultwarden", "remote-vaultwarden", nil)), nil)
	r := newTestRemote(t, cs, cs.url(), "", nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := r.Templates()
	if strings.Join(templateIDs(got), ",") != "remote-memos,remote-vaultwarden" {
		t.Fatalf("templates = %v", templateIDs(got))
	}
	for _, tpl := range got {
		if tpl.Source != SourceRemote || tpl.Commit != testCommit || len(tpl.Services) == 0 {
			t.Errorf("%s: source %q commit %q services %v databases %v", tpl.ID, tpl.Source, tpl.Commit, tpl.Services, tpl.Databases)
		}
	}
}

func TestRemoteRejects(t *testing.T) {
	good := catalogBody(t, entry(t, "memos", "remote-memos", nil))
	tests := []struct {
		name    string
		body    []byte
		pointer func(p map[string]any)
		want    string
	}{
		{"sha mismatch", good, func(p map[string]any) {
			sha := strings.Repeat("a", 64)
			p["sha256"], p["path"] = sha, "v1/catalog/"+sha+".json"
		}, "sha256 mismatch"},
		{"pointer size over limit", good, func(p map[string]any) { p["size"] = maxCatalogBytes + 1 }, "size must be"},
		{"body larger than pointer size", good, func(p map[string]any) { p["size"] = len(good) - 1 }, "larger than"},
		{"body smaller than pointer size", good, func(p map[string]any) { p["size"] = len(good) + 1 }, "does not match"},
		{"oversized pointer", good, func(p map[string]any) { p["published_at"] = strings.Repeat("x", maxPointerBytes) }, "larger than"},
		{"pointer schema", good, func(p map[string]any) { p["schema"] = 2 }, "unsupported schema"},
		{"catalog schema", []byte(`{"schema":2,"templates":[]}`), nil, "unsupported schema"},
		{"uppercase sha", good, func(p map[string]any) {
			sha := strings.ToUpper(p["sha256"].(string))
			p["sha256"], p["path"] = sha, "v1/catalog/"+sha+".json"
		}, "64 lowercase hex"},
		{"path mismatch", good, func(p map[string]any) { p["path"] = "v1/other/" + p["sha256"].(string) + ".json" }, "path must be"},
		{"path traversal", good, func(p map[string]any) { p["path"] = "../v1/catalog/" + p["sha256"].(string) + ".json" }, "path must be"},
		{"bad commit", good, func(p map[string]any) { p["commit"] = "main; rm" }, "commit"},
		{"unpinned image", catalogBody(t, entry(t, "memos", "remote-memos", func(m map[string]any) {
			m["compose"] = imageTag.ReplaceAllString(m["compose"].(string), "image: neosmemo/memos:latest")
		})), nil, "pinned tag"},
		{"duplicate remote id", catalogBody(t, entry(t, "memos", "remote-memos", nil), entry(t, "memos", "remote-memos", nil)), nil, "duplicate id"},
		{"bad database bind", catalogBody(t, entry(t, "vaultwarden", "remote-vaultwarden", func(m map[string]any) {
			m["databases"] = []any{map[string]any{"name": "db", "kind": "postgres", "link_to": []any{"vaultwarden"}, "bind": "sometimes"}}
			delete(m, "database")
		})), nil, "bind"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := newCatalogServer(t)
			p := pointerFor(tc.body)
			if tc.pointer != nil {
				tc.pointer(p)
			}
			cs.publish(t, tc.body, p)
			r := newTestRemote(t, cs, cs.url(), "", nil)
			err := r.Refresh(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if r.Templates() != nil {
				t.Fatal("a rejected catalog was used")
			}
		})
	}
}

func TestRemoteBuiltinIDWins(t *testing.T) {
	cs := newCatalogServer(t)
	cs.publish(t, catalogBody(t, entry(t, "vaultwarden", "memos", nil), entry(t, "memos", "remote-memos", nil)), nil)
	var logs bytes.Buffer
	r := newTestRemote(t, cs, cs.url(), "", slog.New(slog.NewTextHandler(&logs, nil)))
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := templateIDs(r.Templates()); len(got) != 1 || got[0] != "remote-memos" {
		t.Fatalf("templates = %v", got)
	}
	if !strings.Contains(logs.String(), "id=memos") {
		t.Fatalf("conflict not logged: %s", logs.String())
	}
	t.Cleanup(func() { active.Store(nil) })
	active.Store(r)
	tpl, ok := Get("memos")
	if !ok || tpl.Source != SourceBuiltin || tpl.Services[0] != "memos" {
		t.Fatalf("memos = %+v", tpl)
	}
}

func TestRemoteURL(t *testing.T) {
	for _, u := range []string{
		"http://example.com/v1/latest.json",
		"https://user:pass@example.com/v1/latest.json",
		"https://example.com/v1/catalog.json",
		"https://example.com/v1/latest.json#x",
		"example.com/v1/latest.json",
		"",
	} {
		if _, err := NewRemote(RemoteConfig{URL: u}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	r, err := NewRemote(RemoteConfig{URL: "https://cdn.example.com/templates/v1/latest.json?sig=s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	if r.baseURL.String() != "https://cdn.example.com/templates/" || strings.Contains(r.display, "s3cret") {
		t.Fatalf("base %s display %s", r.baseURL, r.display)
	}
}

func TestRemoteRedirects(t *testing.T) {
	cs := newCatalogServer(t)
	body := catalogBody(t, entry(t, "memos", "remote-memos", nil))
	cs.publish(t, body, nil)
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cs.url(), http.StatusFound)
	}))
	defer other.Close()

	// Cross-host: other.example -> cs.
	r := newTestRemote(t, cs, other.URL+"/cat/v1/latest.json", "", nil)
	if err := r.Refresh(context.Background()); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("cross-host redirect: %v", err)
	}

	// Same host is followed.
	same := http.NewServeMux()
	same.HandleFunc("/old/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/cat/"+strings.TrimPrefix(r.URL.Path, "/old/"), http.StatusMovedPermanently)
	})
	same.Handle("/", cs.Config.Handler)
	cs.Config.Handler = same
	r = newTestRemote(t, cs, cs.URL+"/old/v1/latest.json", "", nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatalf("same-host redirect: %v", err)
	}
}

func TestRemoteErrorsHideQuery(t *testing.T) {
	cs := newCatalogServer(t)
	cs.fail = true
	r := newTestRemote(t, cs, cs.url()+"?token=s3cret", "", nil)
	err := r.Refresh(context.Background())
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("err = %v", err)
	}
	// Unreachable host: the transport error must not carry the URL either.
	cs.Close()
	err = r.Refresh(context.Background())
	if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "token") {
		t.Fatalf("err = %v", err)
	}
	// Run logs the failure.
	var logs lockedBuffer
	r = newTestRemote(t, cs, cs.url()+"?token=s3cret", "", slog.New(slog.NewTextHandler(&logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { active.Store(nil) })
	go func() { r.Run(ctx); close(done) }()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logs.String(), "refresh failed"); {
		if time.Now().After(deadline) {
			t.Fatal("no failure logged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if s := logs.String(); strings.Contains(s, "s3cret") || !strings.Contains(s, "/cat/v1/latest.json") {
		t.Fatalf("log: %s", s)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestRemoteKeepsLastGoodAndCaches(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cs := newCatalogServer(t)
	cs.publish(t, catalogBody(t, entry(t, "memos", "remote-memos", nil)), nil)
	r := newTestRemote(t, cs, cs.url(), dir, nil)
	if err := r.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	// A bad catalog, then an outage: the first catalog stays.
	bad := catalogBody(t, entry(t, "memos", "other", nil))
	p := pointerFor(bad)
	p["size"] = len(bad) + 1
	cs.publish(t, bad, p)
	if err := r.Refresh(ctx); err == nil {
		t.Fatal("bad catalog accepted")
	}
	cs.mu.Lock()
	cs.fail = true
	cs.mu.Unlock()
	if err := r.Refresh(ctx); err == nil {
		t.Fatal("outage not reported")
	}
	if got := templateIDs(r.Templates()); len(got) != 1 || got[0] != "remote-memos" {
		t.Fatalf("templates after failures = %v", got)
	}

	// A restarted panel starts from the cache while the catalog is still down.
	r2 := newTestRemote(t, cs, cs.url(), dir, nil)
	r2.loadCache()
	if got := templateIDs(r2.Templates()); len(got) != 1 || got[0] != "remote-memos" || r2.Templates()[0].Commit != testCommit {
		t.Fatalf("cached templates = %v", got)
	}

	// A new catalog replaces it once reachable.
	cs.mu.Lock()
	cs.fail = false
	cs.mu.Unlock()
	cs.publish(t, catalogBody(t, entry(t, "memos", "remote-memos", nil), entry(t, "vaults3", "remote-vaults3", nil)), nil)
	if err := r2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := templateIDs(r2.Templates()); len(got) != 2 {
		t.Fatalf("templates after update = %v", got)
	}
}

func TestRemoteCorruptCacheIgnored(t *testing.T) {
	dir := t.TempDir()
	cs := newCatalogServer(t)
	cs.publish(t, catalogBody(t, entry(t, "memos", "remote-memos", nil)), nil)
	r := newTestRemote(t, cs, cs.url(), dir, nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(r.cacheDir+"/catalog.json", []byte(`{"schema":1,"templates":[]}`)); err != nil {
		t.Fatal(err)
	}
	r2 := newTestRemote(t, cs, cs.url(), dir, nil)
	r2.loadCache()
	if r2.Templates() != nil {
		t.Fatal("tampered cache used")
	}
}

func TestAllMergesRemote(t *testing.T) {
	builtin := len(All())
	cs := newCatalogServer(t)
	cs.publish(t, catalogBody(t, entry(t, "memos", "aaa-remote", nil)), nil)
	r := newTestRemote(t, cs, cs.url(), "", nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { active.Store(nil) })
	active.Store(r)
	all := All()
	if len(all) != builtin+1 || all[0].ID != "aaa-remote" || all[0].Source != SourceRemote || all[1].Source != SourceBuiltin {
		t.Fatalf("all = %v", templateIDs(all))
	}
	tpl, ok := Get("aaa-remote")
	if !ok || tpl.Commit != testCommit {
		t.Fatalf("get = %+v", tpl)
	}
	// The install holds its copy even if the catalog moves on.
	cs.publish(t, catalogBody(t, entry(t, "vaultwarden", "aaa-remote", nil)), nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tpl.Services[0] != "memos" {
		t.Fatalf("snapshot changed: %v", tpl.Services)
	}
	if now, _ := Get("aaa-remote"); now.Services[0] == "memos" {
		t.Fatal("catalog did not move on")
	}
}

// A published catalog may carry fields a newer format added: an old panel ignores them
// instead of rejecting the whole catalog, while the strict loader (built-in catalog and
// custom installs) still refuses them. Integrity does not depend on the decoder: the pointer
// and sha256 checks above run first.
func TestRemoteIgnoresUnknownFields(t *testing.T) {
	cs := newCatalogServer(t)
	cs.publish(t, catalogBody(t, entry(t, "memos", "remote-memos", func(m map[string]any) {
		m["future_field"] = map[string]any{"x": 1}
		m["category"] = "productivity"
	})), nil)
	r := newTestRemote(t, cs, cs.url(), "", nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := r.Templates()
	if len(got) != 1 || got[0].Category != "productivity" {
		t.Fatalf("templates = %+v", got)
	}
	// A category from a newer catalog is dropped (with a log line), not a reason to reject every
	// template; the strict loader (custom installs, built-in catalog) still refuses it
	// (derived_test.go).
	cs2 := newCatalogServer(t)
	cs2.publish(t, catalogBody(t, entry(t, "memos", "remote-memos", func(m map[string]any) { m["category"] = "nonsense" })), nil)
	r2 := newTestRemote(t, cs2, cs2.url(), "", nil)
	if err := r2.Refresh(context.Background()); err != nil {
		t.Fatalf("an unknown category rejected the catalog: %v", err)
	}
	if got := r2.Templates(); len(got) != 1 || got[0].ID != "remote-memos" || got[0].Category != "" {
		t.Fatalf("templates = %+v", got)
	}
}
