package github_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

const callback = "https://panel.example.com/api/v1/github/oauth/callback"

func openDB(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func allow(context.Context, string) error { return nil }

// oauthApp is an app with an OAuth client, like every app created from the UI.
func oauthApp(t *testing.T, gh *githubtest.Server, clk *clock) *github.App {
	t.Helper()
	gh.SetOAuthClient("Iv1.test", "client-secret-test", callback)
	return github.New(github.Config{AppID: gh.AppID, Slug: "berth-test", PrivateKey: gh.Key, WebhookSecret: "s3cret",
		ClientID: "Iv1.test", ClientSecret: "client-secret-test", APIURL: gh.URL, WebURL: gh.URL, Now: clk.Now,
		Sleep: func(context.Context, time.Duration) error { return nil }})
}

func stateOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("state")
}

func TestConnectVerifiesTheGitHubUser(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db := openDB(t)
	a, b := mkOrg(t, db, "alpha"), mkOrg(t, db, "bravo")
	clk := &clock{t: time.Now()}
	app := oauthApp(t, gh, clk)
	sess, other := []byte("session-1"), []byte("session-2")
	gh.AddInstallation(100, "alpha-gh", clk.Now(), githubtest.Repo{ID: 11, FullName: "alpha-gh/web"})
	gh.GrantUser("octocat", 100)

	install, err := app.BeginInstall(a.ID, "usr_1", sess, "/o/"+a.ID+"/projects/p1/new")
	if err != nil || !strings.HasPrefix(install, gh.URL+"/apps/berth-test/installations/new?state=") {
		t.Fatalf("install url %q %v", install, err)
	}
	st := stateOf(t, install)
	// Another session or user cannot use it, and trying does not burn it.
	if _, err := app.Setup(ctx, db, st, "usr_1", other, 100, callback, allow); !errors.Is(err, github.ErrState) {
		t.Fatalf("other session: %v", err)
	}
	if _, err := app.Setup(ctx, db, st, "usr_2", sess, 100, callback, allow); !errors.Is(err, github.ErrState) {
		t.Fatalf("other user: %v", err)
	}
	res, err := app.Setup(ctx, db, st, "usr_1", sess, 100, callback, allow)
	if err != nil || res.AuthorizeURL == "" || res.Installation != nil || res.ReturnTo != "/o/"+a.ID+"/projects/p1/new" {
		t.Fatalf("setup: %+v %v", res, err)
	}
	au, _ := url.Parse(res.AuthorizeURL)
	if au.Path != "/login/oauth/authorize" || au.Query().Get("client_id") != "Iv1.test" || au.Query().Get("redirect_uri") != callback {
		t.Fatalf("authorize url %s", res.AuthorizeURL)
	}
	if _, err := app.Setup(ctx, db, st, "usr_1", sess, 100, callback, allow); !errors.Is(err, github.ErrState) {
		t.Fatalf("replayed install state: %v", err)
	}
	if n, _ := db.Org(a.ID).Installations(ctx); len(n) != 0 {
		t.Fatal("connected before the user was verified")
	}
	ost := stateOf(t, res.AuthorizeURL)
	// A code for another redirect URI is refused by GitHub.
	if _, err := app.CompleteOAuth(ctx, db, ost, gh.OAuthCode("octocat", "https://evil.example.com/cb"), "usr_1", sess, callback, allow); err == nil {
		t.Fatal("redirect mismatch accepted")
	}
	// The state is single use even when GitHub refused the exchange.
	if _, err := app.CompleteOAuth(ctx, db, ost, gh.OAuthCode("octocat", callback), "usr_1", sess, callback, allow); !errors.Is(err, github.ErrState) {
		t.Fatalf("replayed oauth state: %v", err)
	}

	connect := func(org, user string, s []byte, id int64, login string) (*github.SetupResult, error) {
		t.Helper()
		u, err := app.BeginInstall(org, user, s, "")
		if err != nil {
			t.Fatal(err)
		}
		r, err := app.Setup(ctx, db, stateOf(t, u), user, s, id, callback, allow)
		if err != nil || r.AuthorizeURL == "" {
			return r, err
		}
		return app.CompleteOAuth(ctx, db, stateOf(t, r.AuthorizeURL), gh.OAuthCode(login, callback), user, s, callback, allow)
	}
	res, err = connect(a.ID, "usr_1", sess, 100, "octocat")
	if err != nil || res.Installation == nil || res.Installation.InstallationID != 100 || res.Installation.OrgID != a.ID || res.ReturnTo != "/o/"+a.ID+"/settings/git" {
		t.Fatalf("connect: %+v %v", res, err)
	}
	if gh.LiveUserTokens() != 0 || len(gh.Revoked()) == 0 {
		t.Fatalf("user token kept: live %d revoked %v", gh.LiveUserTokens(), gh.Revoked())
	}

	// A GitHub user who cannot see the installation cannot connect it, whatever its id.
	gh.AddInstallation(200, "victim", clk.Now(), githubtest.Repo{ID: 21, FullName: "victim/app"})
	if _, err := connect(a.ID, "usr_1", sess, 200, "mallory"); !errors.Is(err, github.ErrNotAccessible) {
		t.Fatalf("installation of someone else: %v", err)
	}
	// Another org cannot take an installation already connected, even with access to it; the
	// error does not say who holds it.
	gh.GrantUser("bob", 100)
	if _, err := connect(b.ID, "usr_9", []byte("s9"), 100, "bob"); !errors.Is(err, github.ErrInstallationUnavailable) || strings.Contains(err.Error(), "alpha") {
		t.Fatalf("cross-org: %v", err)
	}
	if n, _ := db.Org(b.ID).Installations(ctx); len(n) != 0 {
		t.Fatal("installation bound to two orgs")
	}
	// Unknown installations and refused members.
	if _, err := connect(a.ID, "usr_1", sess, 999, "octocat"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown installation: %v", err)
	}
	u, _ := app.BeginInstall(a.ID, "usr_1", sess, "")
	deny := func(context.Context, string) error { return core.ErrForbidden }
	if _, err := app.Setup(ctx, db, stateOf(t, u), "usr_1", sess, 100, callback, deny); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("authorizer ignored: %v", err)
	}
	// Expired states.
	u, _ = app.BeginInstall(a.ID, "usr_1", sess, "")
	clk.Add(31 * time.Minute)
	if _, err := app.Setup(ctx, db, stateOf(t, u), "usr_1", sess, 100, callback, allow); !errors.Is(err, github.ErrState) {
		t.Fatalf("expired state: %v", err)
	}
	// Return paths are panel paths of the same org only.
	for in, want := range map[string]string{
		"https://evil.example.com":       "/o/" + a.ID + "/settings/git",
		"//evil.example.com/o/x":         "/o/" + a.ID + "/settings/git",
		"/o/" + b.ID + "/settings":       "/o/" + a.ID + "/settings/git",
		"/o/" + a.ID + "/../../x":        "/o/" + a.ID + "/settings/git",
		"/o/" + a.ID + "/projects/p/new": "/o/" + a.ID + "/projects/p/new",
	} {
		if got := github.SafeReturn(in, a.ID); got != want {
			t.Errorf("SafeReturn(%q) = %q", in, got)
		}
	}
}

// Apps given by flags without an OAuth client keep the older check: only an installation made
// or changed after the state was issued is accepted.
func TestConnectWithoutOAuth(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db := openDB(t)
	a := mkOrg(t, db, "alpha")
	clk := &clock{t: time.Now()}
	app := newApp(t, gh, clk)
	sess := []byte("s")
	gh.AddInstallation(100, "old", clk.Now().Add(-48*time.Hour))
	u, _ := app.BeginInstall(a.ID, "usr_1", sess, "")
	if _, err := app.Setup(ctx, db, stateOf(t, u), "usr_1", sess, 100, callback, allow); !errors.Is(err, github.ErrState) {
		t.Fatalf("old installation claimed: %v", err)
	}
	u, _ = app.BeginInstall(a.ID, "usr_1", sess, "")
	gh.AddInstallation(200, "fresh", clk.Now().Add(30*time.Second))
	res, err := app.Setup(ctx, db, stateOf(t, u), "usr_1", sess, 200, callback, allow)
	if err != nil || res.Installation == nil || res.AuthorizeURL != "" {
		t.Fatalf("fresh installation: %+v %v", res, err)
	}
}

func TestInstallationViewsAndUnlink(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db := openDB(t)
	a, b := mkOrg(t, db, "alpha"), mkOrg(t, db, "bravo")
	clk := &clock{t: time.Now()}
	app := newApp(t, gh, clk)
	gh.AddInstallation(100, "acme", clk.Now(), githubtest.Repo{ID: 11, FullName: "acme/web"})
	gh.SetAccountType(100, "Organization")
	gh.AddInstallation(200, "gone", clk.Now())
	for _, id := range []int64{100, 200} {
		if err := db.Org(a.ID).AddInstallation(ctx, &core.GitHubInstallation{InstallationID: id, AccountLogin: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	gh.RemoveInstallation(200)
	v, err := app.InstallationViews(ctx, db.Org(a.ID))
	if err != nil || len(v) != 2 {
		t.Fatalf("views %+v %v", v, err)
	}
	if v[0].Status != "active" || v[0].AccountType != "Organization" || v[0].AccountLogin != "acme" || !strings.Contains(v[0].ManageURL, "/organizations/acme/settings/installations/100") {
		t.Fatalf("active view %+v", v[0])
	}
	if v[1].Status != "missing" {
		t.Fatalf("missing view %+v", v[1])
	}
	// A stale installation does not break the repository list.
	repos, err := app.Repos(ctx, db.Org(a.ID))
	if err != nil || len(repos) != 1 {
		t.Fatalf("repos with a stale installation: %+v %v", repos, err)
	}
	// Suspension shows once the webhook drops the cached installation.
	gh.SetSuspended(100, true)
	app.Forget(100)
	if v, _ := app.InstallationViews(ctx, db.Org(a.ID)); v[0].Status != "suspended" {
		t.Fatalf("suspended view %+v", v[0])
	}
	gh.SetSuspended(100, false)
	app.Forget(100)

	prj := &core.Project{Name: "p", Slug: "p"}
	if _, err := db.Org(a.ID).CreateProject(ctx, prj); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ProjectID: prj.ID, Name: "web", Slug: "web", Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/web.git", GitHubRepoID: 11}}
	if err := db.Org(a.ID).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	// Another org cannot unlink it (not found), and the owner can.
	if err := app.Unlink(ctx, db.Org(b.ID), 100); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org unlink: %v", err)
	}
	if err := app.Unlink(ctx, db.Org(a.ID), 100); err != nil {
		t.Fatal(err)
	}
	got, _ := db.Org(a.ID).Service(ctx, svc.ID)
	if got.Source.GitHubRepoID != 0 || got.Source.RepoURL == "" {
		t.Fatalf("service not disconnected: %+v", got.Source)
	}
	// The stale one: its repositories cannot be listed, so every service no installation can
	// reach is disconnected.
	if err := app.Unlink(ctx, db.Org(a.ID), 200); err != nil {
		t.Fatal(err)
	}
	if l, _ := db.Org(a.ID).Installations(ctx); len(l) != 0 {
		t.Fatalf("left %+v", l)
	}
}

// ---- app created from the UI ----

type boxSealer struct{ b *secrets.Box }

func (s boxSealer) Seal(id string, p []byte) ([]byte, []byte, error) { return s.b.SealCertKey(id, p) }
func (s boxSealer) Open(id string, c, n []byte) ([]byte, error)      { return s.b.OpenCertKey(id, c, n) }

func newSettings(t *testing.T, gh *githubtest.Server, db *sqlite.DB, box *secrets.Box, logs *bytes.Buffer, flags bool) *github.Settings {
	app := github.New(github.Config{APIURL: gh.URL, WebURL: gh.URL, Sleep: func(context.Context, time.Duration) error { return nil },
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	return &github.Settings{App: app, Store: db.System(), Sealer: boxSealer{box}, FromFlags: flags,
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
}

func TestManifestFlowHotReload(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db := openDB(t)
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := newSettings(t, gh, db, box, &logs, false)
	if err := s.Load(ctx); err != nil {
		t.Fatal(err)
	}
	const base = "https://panel.example.com"
	if st := s.Status(base); st.Configured || st.Source != "none" || st.DefaultName != "berth-panel-example-com" || !st.PublicHTTPS {
		t.Fatalf("initial status %+v", st)
	}
	sess := []byte("admin-session")
	for _, bad := range []github.ManifestRequest{
		{Name: ""}, {Name: strings.Repeat("a", 35)}, {Name: "ok", Owner: "organization", Organization: "-bad"}, {Name: "ok", Owner: "team"},
	} {
		var fe *github.FieldError
		if _, err := s.BeginManifest(base, bad, "usr_admin", sess, "org_1"); !errors.As(err, &fe) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	// return_to brings the browser back to the page it started on, within the same org only.
	for _, tc := range []struct{ in, want string }{
		{"/o/org_1/projects/p1/new", "/o/org_1/projects/p1/new"},
		{"/o/org_2/projects/p1/new", "/o/org_1/settings/git"},
		{"https://evil.example/o/org_1/x", "/o/org_1/settings/git"},
		{"", "/o/org_1/settings/git"},
	} {
		st, err := s.BeginManifest(base, github.ManifestRequest{Name: "berth-panel", ReturnTo: tc.in}, "usr_admin", sess, "org_1")
		if err != nil {
			t.Fatal(err)
		}
		_, ret, err := s.CompleteManifest(ctx, base, "bad code!", st.State, "usr_admin", sess, func(context.Context) error { return nil })
		if !errors.Is(err, github.ErrState) || ret != tc.want {
			t.Errorf("return_to %q: got %q (%v), want %q", tc.in, ret, err, tc.want)
		}
	}
	start, err := s.BeginManifest(base, github.ManifestRequest{Owner: "organization", Organization: "acme", Name: "berth-panel", ReturnTo: "/o/org_1/projects/p1/new"}, "usr_admin", sess, "org_1")
	if err != nil || !strings.HasPrefix(start.ActionURL, gh.URL+"/organizations/acme/settings/apps/new?state=") {
		t.Fatalf("start %+v %v", start, err)
	}
	var m githubtest.Manifest
	if err := json.Unmarshal(start.Manifest, &m); err != nil {
		t.Fatal(err)
	}
	if m.HookAttributes.URL != base+"/api/v1/github/webhook" || m.RedirectURL != base+"/api/v1/github/manifest/callback" ||
		m.SetupURL != base+"/api/v1/github/setup" || len(m.CallbackURLs) != 1 || m.CallbackURLs[0] != base+"/api/v1/github/oauth/callback" || m.Public {
		t.Fatalf("manifest %+v", m)
	}
	want := map[string]string{"contents": "read", "metadata": "read", "pull_requests": "write", "statuses": "write", "actions": "write", "deployments": "write"}
	if len(m.Permissions) != len(want) {
		t.Fatalf("permissions %v", m.Permissions)
	}
	for k, v := range want {
		if m.Permissions[k] != v {
			t.Fatalf("permissions %v", m.Permissions)
		}
	}
	m.Owner = "acme"
	code := gh.ManifestCode(m)
	admin := func(context.Context) error { return nil }
	// Another admin's session cannot finish it.
	if _, _, err := s.CompleteManifest(ctx, base, code, start.State, "usr_admin", []byte("stolen"), admin); !errors.Is(err, github.ErrState) {
		t.Fatalf("other session: %v", err)
	}
	org, ret, err := s.CompleteManifest(ctx, base, code, start.State, "usr_admin", sess, admin)
	if err != nil || org != "org_1" || ret != "/o/org_1/projects/p1/new" {
		t.Fatalf("complete: %q %q %v", org, ret, err)
	}
	if strings.Contains(string(start.Manifest), "return_to") || strings.Contains(string(start.Manifest), "/projects/") {
		t.Fatal("the return path leaked into the manifest sent to GitHub")
	}
	// Hot reload: the same App now has credentials and talks to GitHub, no restart.
	if !s.App.Configured() || !s.App.OAuthReady() || s.App.Slug() != "berth-test" {
		t.Fatal("app not reloaded")
	}
	gh.AddInstallation(100, "acme", time.Now(), githubtest.Repo{ID: 11, FullName: "acme/web"})
	if _, err := s.App.InstallationToken(ctx, 100, []int64{11}, github.PermClone); err != nil {
		t.Fatalf("token with the new app: %v", err)
	}
	if s.App.WebhookSecret() != gh.WebhookSecret() {
		t.Fatal("webhook secret not loaded")
	}
	// Replays: the state is used up, and so is the code.
	if _, _, err := s.CompleteManifest(ctx, base, code, start.State, "usr_admin", sess, admin); !errors.Is(err, github.ErrState) {
		t.Fatalf("replayed state: %v", err)
	}
	if _, err := s.BeginManifest(base, github.ManifestRequest{Name: "again"}, "usr_admin", sess, ""); !errors.Is(err, github.ErrAlreadyConfigured) {
		t.Fatalf("second app: %v", err)
	}

	// Secrets: sealed in the database, absent from the status and the logs.
	raw, err := db.System().SystemSetting(ctx, github.SettingKey)
	if err != nil {
		t.Fatal(err)
	}
	st := s.Status(base)
	stJSON, _ := json.Marshal(st)
	// A three-character PEM prefix can also occur in the random base64 ciphertext.
	// Check a complete line from this test's actual private key instead.
	keyLine := base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(gh.Key))[:64]
	for _, check := range []struct{ name, value string }{
		{"webhook secret", gh.WebhookSecret()},
		{"client secret", "client-secret"},
		{"PEM header", "PRIVATE KEY"},
		{"private key body", keyLine},
	} {
		secret := check.value
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(stJSON, []byte(secret)) || strings.Contains(logs.String(), secret) {
			t.Fatalf("%s leaked (db %v, status %v, logs %v)", check.name, bytes.Contains(raw, []byte(secret)), bytes.Contains(stJSON, []byte(secret)), strings.Contains(logs.String(), secret))
		}
	}
	if st.Source != "ui" || st.Owner != "acme" || st.OwnerType != "Organization" || st.NeedsURLUpdate ||
		!strings.HasSuffix(st.SettingsURL, "/organizations/acme/settings/apps/berth-test") {
		t.Fatalf("status %+v", st)
	}

	// A restart loads it again.
	var logs2 bytes.Buffer
	s2 := newSettings(t, gh, db, box, &logs2, false)
	if err := s2.Load(ctx); err != nil || !s2.App.Configured() || s2.App.AppID() != gh.AppID {
		t.Fatalf("reload: %v", err)
	}

	// The panel moves to a domain: the webhook follows through the API; Setup and Callback
	// URLs are confirmed by hand.
	const moved = "https://berth.example.org"
	if st := s.Status(moved); !st.NeedsURLUpdate {
		t.Fatal("moved panel not flagged")
	}
	if err := s.UpdateURLs(ctx, moved, false); err != nil {
		t.Fatal(err)
	}
	if u, n := gh.HookURL(); u != moved+"/api/v1/github/webhook" || n != 1 {
		t.Fatalf("hook %q %d", u, n)
	}
	if st := s.Status(moved); !st.NeedsURLUpdate || st.Registered.WebhookURL != moved+"/api/v1/github/webhook" {
		t.Fatalf("after webhook update %+v", st)
	}
	if err := s.UpdateURLs(ctx, moved, true); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(moved); st.NeedsURLUpdate {
		t.Fatalf("after confirm %+v", st)
	}

	// Disconnect: off at once, the setting gone.
	if err := s.Remove(ctx); err != nil || s.App.Configured() {
		t.Fatalf("remove: %v", err)
	}
	if _, err := db.System().SystemSetting(ctx, github.SettingKey); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("setting kept: %v", err)
	}
}

func TestManifestRefusedWithFlagsOrBadState(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db := openDB(t)
	kek := make([]byte, 32)
	box, _ := secrets.New(kek, db.System())
	var logs bytes.Buffer
	s := newSettings(t, gh, db, box, &logs, true)
	if _, err := s.BeginManifest("https://p.example.com", github.ManifestRequest{Name: "x"}, "u", []byte("s"), ""); !errors.Is(err, github.ErrFromFlags) {
		t.Fatalf("flags: %v", err)
	}
	if err := s.Remove(ctx); !errors.Is(err, github.ErrFromFlags) {
		t.Fatalf("remove with flags: %v", err)
	}
	if st := s.Status("http://203.0.113.7:7000"); st.Source != "flags" || st.PublicHTTPS {
		t.Fatalf("status %+v", st)
	}
	s = newSettings(t, gh, db, box, &logs, false)
	start, err := s.BeginManifest("http://203.0.113.7:7000", github.ManifestRequest{Name: "x"}, "u", []byte("s"), "")
	if err != nil {
		t.Fatal(err)
	}
	notAdmin := func(context.Context) error { return core.ErrForbidden }
	if _, _, err := s.CompleteManifest(ctx, "http://203.0.113.7:7000", gh.ManifestCode(githubtest.Manifest{Name: "x"}), start.State, "u", []byte("s"), notAdmin); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("no longer admin: %v", err)
	}
	if s.App.Configured() || gh.Conversions() != 0 {
		t.Fatal("converted without an admin")
	}
	start, _ = s.BeginManifest("http://203.0.113.7:7000", github.ManifestRequest{Name: "x"}, "u", []byte("s"), "")
	if _, _, err := s.CompleteManifest(ctx, "http://203.0.113.7:7000", "mc_unknown", start.State, "u", []byte("s"), func(context.Context) error { return nil }); !errors.Is(err, github.ErrState) {
		t.Fatalf("unknown code: %v", err)
	}
	if _, _, err := s.CompleteManifest(ctx, "", "x", "garbage", "u", []byte("s"), func(context.Context) error { return nil }); !errors.Is(err, github.ErrState) {
		t.Fatalf("garbage state: %v", err)
	}
}
