package gate

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

var testNow = time.Unix(1_800_000_000, 0).UTC()

// world: org alpha (owner ann, protected preview pr-1, unprotected production) and org bravo
// (owner bob, its own protected preview).
type world struct {
	db                    *sqlite.DB
	gate                  *Gate
	ann, bob              *core.User
	alpha, bravo          *core.Org
	project               *core.Project
	prod, pr1, sleepy     *core.Environment
	svc                   *core.Service
	prHost, prodHost      string
	sleepyHost, bravoHost string
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(testDBPath(t))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	w := &world{db: db, prHost: "web-pr-1.alpha.preview.example.com", prodHost: "web.alpha.example.com",
		sleepyHost: "web-pr-2.alpha.preview.example.com", bravoHost: "web-pr-1.bravo.preview.example.com"}
	sys := db.System()
	w.ann = &core.User{Email: "ann@example.com", Name: "Ann", PasswordHash: "x"}
	must(t, sys.CreateUser(ctx, w.ann))
	w.bob = &core.User{Email: "bob@example.com", Name: "Bob", PasswordHash: "x"}
	must(t, sys.CreateUser(ctx, w.bob))
	w.alpha = &core.Org{Slug: "alpha", Name: "Alpha"}
	must(t, sys.CreateOrg(ctx, w.alpha, w.ann.ID, &core.OrgKey{WrappedDEK: []byte("a"), KEKVersion: 1}))
	w.bravo = &core.Org{Slug: "bravo", Name: "Bravo"}
	must(t, sys.CreateOrg(ctx, w.bravo, w.bob.ID, &core.OrgKey{WrappedDEK: []byte("b"), KEKVersion: 1}))

	mkProject := func(org string, host, sleepyHost string) (*core.Project, *core.Environment, *core.Environment, *core.Environment, *core.Service) {
		os := db.Org(org)
		p := &core.Project{Slug: "app", Name: "App", Protection: core.DefaultProtection, Toolbar: core.DefaultToolbar}
		prod, err := os.CreateProject(ctx, p)
		must(t, err)
		pr := &core.Environment{ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, PRRepoID: 7, Branch: "feat/x", HeadSHA: "abcdef1234567", Status: core.EnvActive}
		must(t, os.CreateEnvironment(ctx, pr))
		sl := &core.Environment{ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-2", PRNumber: 2, PRRepoID: 7, Status: core.EnvSleeping}
		must(t, os.CreateEnvironment(ctx, sl))
		svc := &core.Service{ProjectID: p.ID, Slug: "web", Name: "web", Port: 8080, Public: true, Source: core.Source{Type: core.SourceGit, Branch: "main"}}
		svc.Defaults()
		must(t, os.CreateService(ctx, svc))
		must(t, os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: pr.ID, Hostname: host, Generated: true}))
		if sleepyHost != "" {
			must(t, os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: sl.ID, Hostname: sleepyHost, Generated: true}))
		}
		return p, prod, pr, sl, svc
	}
	w.project, w.prod, w.pr1, w.sleepy, w.svc = mkProject(w.alpha.ID, w.prHost, w.sleepyHost)
	must(t, db.Org(w.alpha.ID).CreateDomain(ctx, &core.Domain{ServiceID: w.svc.ID, EnvironmentID: w.prod.ID, Hostname: w.prodHost, Generated: true}))
	mkProject(w.bravo.ID, w.bravoHost, "")

	keys, err := LoadKeyRing(filepath.Join(t.TempDir(), "gate"))
	must(t, err)
	w.gate = New(Config{Store: db, Keys: keys, PanelURL: "https://panel.example.com", Now: func() time.Time { return testNow },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return w
}

// session returns a panel session cookie for u.
func (w *world) session(t *testing.T, u *core.User) *http.Cookie {
	t.Helper()
	tok, hash := auth.NewToken()
	must(t, w.db.System().CreateSession(context.Background(), hash, u.ID, testNow.Add(time.Hour)))
	return &http.Cookie{Name: auth.SessionCookie, Value: tok}
}

const state = "s0123456789abcdefXYZ"

func (w *world) authorize(t *testing.T, q url.Values, c *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", AuthorizePath+"?"+q.Encode(), nil)
	if c != nil {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	w.gate.ServeHTTP(rec, r)
	return rec
}

func TestAuthorize(t *testing.T) {
	w := newWorld(t)
	ann, bob := w.session(t, w.ann), w.session(t, w.bob)
	q := func(host, rd string) url.Values { return url.Values{"host": {host}, "rd": {rd}, "state": {state}} }

	t.Run("no session goes to login", func(t *testing.T) {
		rec := w.authorize(t, q(w.prHost, "/dash"), nil)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		next := loc.Query().Get("next")
		if rec.Code != 302 || loc.Host != "panel.example.com" || loc.Path != "/login" || !strings.HasPrefix(next, AuthorizePath+"?") || !strings.Contains(next, "state="+state) {
			t.Fatalf("%d %s", rec.Code, loc)
		}
		// An expired or unknown session counts as none.
		rec = w.authorize(t, q(w.prHost, "/"), &http.Cookie{Name: auth.SessionCookie, Value: "bogus"})
		if rec.Code != 302 || !strings.Contains(rec.Header().Get("Location"), "/login?") {
			t.Fatalf("bogus session: %d", rec.Code)
		}
	})
	t.Run("member gets a host-bound token", func(t *testing.T) {
		rec := w.authorize(t, q(w.prHost, "/dash?tab=1"), ann)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != 302 || loc.Scheme != "https" || loc.Host != w.prHost || loc.Path != "/_berth/callback" || loc.Query().Get("rd") != "/dash?tab=1" {
			t.Fatalf("%d %s", rec.Code, loc)
		}
		c, err := gatetoken.Verify(loc.Query().Get("t"), gatetoken.NewKeys(w.gate.PublicKeys()...), testNow)
		must(t, err)
		if c.Type != gatetoken.TypeGate || c.Host != w.prHost || c.Org != w.alpha.ID || c.Env != w.pr1.ID || c.Sub != w.ann.ID ||
			c.Email != w.ann.Email || c.Nonce != state || c.Exp-c.IAT != int64(TokenTTL/time.Second) || c.JTI == "" {
			t.Fatalf("claims = %+v", c)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("authorize response is cacheable")
		}
	})
	t.Run("host is case-insensitive", func(t *testing.T) {
		if rec := w.authorize(t, q(strings.ToUpper(w.prHost), "/"), ann); rec.Code != 302 || !strings.Contains(rec.Header().Get("Location"), "/_berth/callback") {
			t.Fatalf("%d", rec.Code)
		}
	})
	t.Run("non-member is refused", func(t *testing.T) {
		if rec := w.authorize(t, q(w.prHost, "/"), bob); rec.Code != 403 || strings.Contains(rec.Header().Get("Location"), "callback") {
			t.Fatalf("bob on alpha: %d", rec.Code)
		}
	})
	t.Run("cross-org host", func(t *testing.T) {
		rec := w.authorize(t, q(w.bravoHost, "/"), ann)
		if rec.Code != 403 {
			t.Fatalf("ann on bravo: %d", rec.Code)
		}
		rec = w.authorize(t, q(w.bravoHost, "/"), bob)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		c, err := gatetoken.Verify(loc.Query().Get("t"), gatetoken.NewKeys(w.gate.PublicKeys()...), testNow)
		must(t, err)
		if c.Org != w.bravo.ID || c.Host != w.bravoHost {
			t.Fatalf("bob's token = %+v", c)
		}
	})
	t.Run("unprotected environment gets no token", func(t *testing.T) {
		rec := w.authorize(t, q(w.prodHost, "/x"), ann)
		if loc := rec.Header().Get("Location"); rec.Code != 302 || loc != "https://"+w.prodHost+"/x" {
			t.Fatalf("%d %s", rec.Code, loc)
		}
	})
	t.Run("unknown host", func(t *testing.T) {
		if rec := w.authorize(t, q("nope.example.com", "/"), ann); rec.Code != 404 {
			t.Fatalf("%d", rec.Code)
		}
	})
	t.Run("open redirect attempts", func(t *testing.T) {
		for _, rd := range []string{"https://evil.example.com/", "//evil.example.com", "/\\evil.example.com", "javascript:alert(1)", "/a\nb", ""} {
			rec := w.authorize(t, q(w.prHost, rd), ann)
			loc, _ := url.Parse(rec.Header().Get("Location"))
			if loc.Host != w.prHost || loc.Query().Get("rd") != "/" {
				t.Fatalf("rd %q → %s", rd, loc)
			}
		}
	})
	t.Run("malformed input", func(t *testing.T) {
		for _, v := range []url.Values{
			{"host": {"evil.example.com/x"}, "state": {state}},
			{"host": {"a b"}, "state": {state}},
			{"host": {w.prHost}},                         // no state
			{"host": {w.prHost}, "state": {"short"}},     // weak state
			{"host": {w.prHost}, "state": {state + "!"}}, // bad characters
		} {
			if rec := w.authorize(t, v, ann); rec.Code != 400 {
				t.Fatalf("%v: %d", v, rec.Code)
			}
		}
		r := httptest.NewRequest("POST", AuthorizePath+"?"+q(w.prHost, "/").Encode(), nil)
		r.AddCookie(ann)
		rec := httptest.NewRecorder()
		w.gate.ServeHTTP(rec, r)
		if rec.Code != 405 {
			t.Fatalf("POST: %d", rec.Code)
		}
	})
	t.Run("deleted environment", func(t *testing.T) {
		os := w.db.Org(w.alpha.ID)
		e, err := os.Environment(context.Background(), w.pr1.ID)
		must(t, err)
		e.Status = core.EnvDeleted
		must(t, os.UpdateEnvironment(context.Background(), e))
		defer func() { e.Status = core.EnvActive; _ = os.UpdateEnvironment(context.Background(), e) }()
		if rec := w.authorize(t, q(w.prHost, "/"), ann); rec.Code != 404 {
			t.Fatalf("%d", rec.Code)
		}
	})
}

func TestAuthorizeSandboxPreview(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	sys := w.db.System()
	osAlpha := w.db.Org(w.alpha.ID)

	// Add eng (all_projects), eng (selected_projects), viewer, and qa users to alpha.
	mkUser := func(email string, role core.Role, scope core.AccessScope) *http.Cookie {
		u := &core.User{Email: email, Name: email, PasswordHash: "x"}
		must(t, sys.CreateUser(ctx, u))
		must(t, osAlpha.AddMemberWithScope(ctx, u.ID, role, scope))
		return w.session(t, u)
	}
	ann := w.session(t, w.ann)
	bob := w.session(t, w.bob) // non-member of alpha
	engAll := mkUser("eng-all@example.com", core.RoleEng, core.ScopeAllProjects)
	engSel := mkUser("eng-sel@example.com", core.RoleEng, core.ScopeSelectedProjects)
	viewer := mkUser("viewer@example.com", core.RoleViewer, core.ScopeAllProjects)
	qa := mkUser("qa@example.com", core.RoleQA, core.ScopeAllProjects)

	protHost := "abcd1234-5173.alpha.preview.example.com"
	openHost := "abcd1234-3000.alpha.preview.example.com"
	sbx := &core.Sandbox{
		ID:                 "sbx_abcd1234",
		OrgID:              w.alpha.ID,
		Image:              "node:22-slim",
		NodeID:             "nod_1",
		ContainerID:        "ctr_1",
		Status:             core.SandboxRunning,
		IdleTimeoutSeconds: 300,
		CreatedAt:          testNow,
		ExpiresAt:          testNow.Add(time.Hour),
		HardExpiresAt:      testNow.Add(24 * time.Hour),
		PreviewPorts: []core.SandboxPreviewPort{
			{ContainerPort: 5173, HostPort: 41001, BackendAddr: "100.64.0.2:41001", Hostname: protHost, Protected: true, TokenHash: "hash1", CreatedAt: testNow},
			{ContainerPort: 3000, HostPort: 41002, BackendAddr: "100.64.0.2:41002", Hostname: openHost, Protected: false, CreatedAt: testNow},
		},
	}
	must(t, osAlpha.CreateSandbox(ctx, sbx))

	q := func(host, rd string) url.Values { return url.Values{"host": {host}, "rd": {rd}, "state": {state}} }

	// Owner and org-wide eng get a gate token bound to Org=alpha, Env=sbx.ID.
	for _, tc := range []struct {
		name string
		sess *http.Cookie
	}{
		{"owner", ann},
		{"org-wide eng", engAll},
	} {
		t.Run(tc.name+" authorized for protected sandbox preview", func(t *testing.T) {
			rec := w.authorize(t, q(strings.ToUpper(protHost), "/app"), tc.sess)
			loc, _ := url.Parse(rec.Header().Get("Location"))
			if rec.Code != 302 || loc.Host != protHost || loc.Path != "/_berth/callback" || loc.Query().Get("rd") != "/app" {
				t.Fatalf("%s: got %d %s", tc.name, rec.Code, loc)
			}
			claims, err := gatetoken.Verify(loc.Query().Get("t"), gatetoken.NewKeys(w.gate.PublicKeys()...), testNow)
			must(t, err)
			if claims.Type != gatetoken.TypeGate || claims.Host != protHost || claims.Org != w.alpha.ID || claims.Env != sbx.ID || claims.Nonce != state {
				t.Fatalf("%s: unexpected claims %+v", tc.name, claims)
			}
		})
	}

	// Non-member, selected_projects eng, viewer, and QA are all refused with 403.
	for _, tc := range []struct {
		name string
		sess *http.Cookie
	}{
		{"non-member", bob},
		{"selected_projects eng", engSel},
		{"viewer", viewer},
		{"qa", qa},
	} {
		t.Run(tc.name+" refused on protected sandbox preview", func(t *testing.T) {
			rec := w.authorize(t, q(protHost, "/"), tc.sess)
			if rec.Code != 403 || strings.Contains(rec.Header().Get("Location"), "callback") {
				t.Fatalf("%s: got %d loc=%q, want 403", tc.name, rec.Code, rec.Header().Get("Location"))
			}
		})
	}

	// Unprotected sandbox preview redirects authorized user directly without signing a token.
	t.Run("unprotected sandbox preview redirects directly", func(t *testing.T) {
		rec := w.authorize(t, q(openHost, "/hello"), engAll)
		if loc := rec.Header().Get("Location"); rec.Code != 302 || loc != "https://"+openHost+"/hello" {
			t.Fatalf("got %d %q", rec.Code, loc)
		}
	})

	// Stopped sandbox preview returns 404.
	t.Run("stopped sandbox preview returns 404", func(t *testing.T) {
		must(t, osAlpha.UpdateSandboxState(ctx, sbx.ID, core.SandboxStopped, "", "stopped", testNow))
		if rec := w.authorize(t, q(protHost, "/"), ann); rec.Code != 404 {
			t.Fatalf("stopped sandbox: got %d, want 404", rec.Code)
		}
	})
}

func TestTenantURL(t *testing.T) {
	cases := []struct {
		scheme string
		port   int
		want   string
	}{
		{"", 0, "https://h.example.com/p"},
		{"https", 443, "https://h.example.com/p"},
		{"https", 18443, "https://h.example.com:18443/p"},
		{"http", 80, "http://h.example.com/p"},
		{"http", 18090, "http://h.example.com:18090/p"},
	}
	for _, tc := range cases {
		g := New(Config{TenantScheme: tc.scheme, TenantPort: tc.port})
		if got := g.TenantURL("h.example.com", "/p"); got != tc.want {
			t.Errorf("%s %d: %s", tc.scheme, tc.port, got)
		}
	}
}

func TestKeyRing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gate")
	k, err := LoadKeyRing(dir)
	must(t, err)
	st, err := os.Stat(filepath.Join(dir, seedFile))
	must(t, err)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("seed mode %v", st.Mode())
	}
	if d, _ := os.Stat(dir); d.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", d.Mode())
	}
	first := k.PublicKeys()
	if len(first) != 1 {
		t.Fatalf("keys = %d", len(first))
	}
	old, err := gatetoken.Sign(k.Signer(), gatetoken.Claims{Type: gatetoken.TypeShare, Org: "o", Env: "e", JTI: "j", IAT: testNow.Unix(), Exp: testNow.Add(time.Hour).Unix()})
	must(t, err)
	// Reloading keeps the key.
	k2, err := LoadKeyRing(dir)
	must(t, err)
	if string(k2.PublicKeys()[0]) != string(first[0]) {
		t.Fatal("key changed on reload")
	}
	// Rotation: the new key signs, the old one still verifies, one more rotation drops it.
	must(t, k2.Rotate())
	keys := k2.PublicKeys()
	if len(keys) != 2 || string(keys[1]) != string(first[0]) || string(keys[0]) == string(first[0]) {
		t.Fatal("rotation did not keep the previous key")
	}
	if _, err := gatetoken.Verify(old, gatetoken.NewKeys(keys...), testNow); err != nil {
		t.Fatalf("old token after one rotation: %v", err)
	}
	k3, err := LoadKeyRing(dir)
	must(t, err)
	if len(k3.PublicKeys()) != 2 {
		t.Fatal("previous key not persisted")
	}
	must(t, k3.Rotate())
	if _, err := gatetoken.Verify(old, gatetoken.NewKeys(k3.PublicKeys()...), testNow); err == nil {
		t.Fatal("token of a key rotated out twice still verifies")
	}
	// A corrupt seed is an error, not a silent new key.
	must(t, os.WriteFile(filepath.Join(dir, seedFile), []byte("short"), 0o600))
	if _, err := LoadKeyRing(dir); err == nil {
		t.Fatal("corrupt seed accepted")
	}
}
