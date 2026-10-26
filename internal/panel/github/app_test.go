package github_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newApp(t *testing.T, gh *githubtest.Server, clk *clock) *github.App {
	t.Helper()
	var slept []time.Duration
	var mu sync.Mutex
	return github.New(github.Config{
		AppID: gh.AppID, Slug: "berth-test", PrivateKey: gh.Key, WebhookSecret: "s3cret", StateKey: []byte("0123456789abcdef0123456789abcdef"),
		APIURL: gh.URL, PanelURL: "https://panel.example.com", Now: clk.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			slept = append(slept, d)
			mu.Unlock()
			return nil
		},
	})
}

func TestInstallationTokenScopedAndCached(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	gh.AddInstallation(100, "alpha", time.Now(), githubtest.Repo{ID: 11, FullName: "alpha/web"}, githubtest.Repo{ID: 12, FullName: "alpha/api"})
	clk := &clock{t: time.Now()}
	app := newApp(t, gh, clk)

	tok, err := app.InstallationToken(ctx, 100, []int64{11}, github.PermClone)
	if err != nil || tok == "" {
		t.Fatalf("token: %q %v", tok, err)
	}
	reqs := gh.TokenRequests()
	if len(reqs) != 1 || !reflect.DeepEqual(reqs[0].RepositoryIDs, []int64{11}) || !reflect.DeepEqual(reqs[0].Permissions, map[string]string{"contents": "read"}) {
		t.Fatalf("token request not scoped to one repo with contents:read: %+v", reqs)
	}
	// Cached: same scope, no new mint.
	tok2, _ := app.InstallationToken(ctx, 100, []int64{11}, github.PermClone)
	if tok2 != tok || len(gh.TokenRequests()) != 1 {
		t.Fatal("token not cached")
	}
	// Another scope is another token.
	if _, err := app.InstallationToken(ctx, 100, []int64{12}, github.PermClone); err != nil || len(gh.TokenRequests()) != 2 {
		t.Fatalf("second repo: %v", err)
	}
	// Within 5 minutes of expiry the token is replaced.
	clk.Add(56 * time.Minute)
	tok3, _ := app.InstallationToken(ctx, 100, []int64{11}, github.PermClone)
	if tok3 == tok || len(gh.TokenRequests()) != 3 {
		t.Fatal("token near expiry was reused")
	}
	// A repository the installation cannot access is refused by GitHub, and the error has no token.
	_, err = app.InstallationToken(ctx, 100, []int64{99}, github.PermClone)
	if err == nil || strings.Contains(err.Error(), "ghs_") {
		t.Fatalf("inaccessible repo: %v", err)
	}
}

func TestRetriesAndRateLimit(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	gh.AddInstallation(100, "alpha", time.Now(), githubtest.Repo{ID: 11, FullName: "alpha/web"})
	app := newApp(t, gh, &clock{t: time.Now()})
	gh.FailNext("POST /app/installations/100/access_tokens", 2)
	if _, err := app.InstallationToken(ctx, 100, nil, github.PermMetadata); err != nil {
		t.Fatalf("5xx not retried: %v", err)
	}
	gh.RateLimitNext(1)
	if _, err := app.InstallationRepos(ctx, 100); err != nil {
		t.Fatalf("rate limit not waited out: %v", err)
	}
	gh.FailNext("GET /installation", 10)
	app.Forget(100)
	if _, err := app.InstallationRepos(ctx, 100); err == nil {
		t.Fatal("persistent 5xx did not fail")
	}
}

func TestGitTokens(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	org := mkOrg(t, db, "alpha")
	gh.AddInstallation(100, "alpha", time.Now(), githubtest.Repo{ID: 11, FullName: "alpha/web"})
	if err := db.Org(org.ID).AddInstallation(ctx, &core.GitHubInstallation{InstallationID: 100, AccountLogin: "alpha"}); err != nil {
		t.Fatal(err)
	}
	app := newApp(t, gh, &clock{t: time.Now()})
	src := &github.GitTokens{App: app, Store: db, Fallback: staticToken("fallback")}

	svc := &core.Service{OrgID: org.ID, Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/alpha/web.git", GitHubRepoID: 11}}
	tok, err := src.GitToken(ctx, svc)
	if err != nil || !strings.HasPrefix(tok, "ghs_") {
		t.Fatalf("connected service: %q %v", tok, err)
	}
	last := gh.TokenRequests()[len(gh.TokenRequests())-1]
	if !reflect.DeepEqual(last.RepositoryIDs, []int64{11}) || !reflect.DeepEqual(last.Permissions, map[string]string{"contents": "read"}) {
		t.Fatalf("clone token scope: %+v", last)
	}
	if tok, _ := src.GitToken(ctx, &core.Service{OrgID: org.ID, Source: core.Source{Type: core.SourceGit}}); tok != "fallback" {
		t.Fatalf("unconnected service: %q", tok)
	}
	// The clone URL is GitHub's for the repository id, never the stored one: a repo_url pointing
	// elsewhere gets no token, and GitClone ignores it.
	moved := &core.Service{OrgID: org.ID, Source: core.Source{Type: core.SourceGit, RepoURL: "https://attacker.example/x.git", GitHubRepoID: 11}}
	if tok, err := src.GitToken(ctx, moved); err == nil || tok != "" {
		t.Fatalf("token for a foreign repo_url: %q %v", tok, err)
	}
	clone, tok, err := src.GitClone(ctx, moved)
	if err != nil || clone != "https://github.com/alpha/web.git" || !strings.HasPrefix(tok, "ghs_") {
		t.Fatalf("GitClone: %q %q %v", clone, tok, err)
	}
	// A clone URL on another host than GitHub's is refused, token and all.
	gh.SetCloneURL(11, "https://evil.example/alpha/web.git")
	app.Forget(100)
	if clone, tok, err := src.GitClone(ctx, svc); err == nil || tok != "" || clone != "" {
		t.Fatalf("clone URL on another host: %q %q %v", clone, tok, err)
	}
	// Another org naming the same repository id has no installation for it.
	other := mkOrg(t, db, "bravo")
	if _, err := src.GitToken(ctx, &core.Service{OrgID: other.ID, Source: core.Source{Type: core.SourceGit, GitHubRepoID: 11}}); err == nil {
		t.Fatal("org without the installation got a token")
	}
}

type staticToken string

func (s staticToken) GitToken(context.Context, *core.Service) (string, error) { return string(s), nil }

func mkOrg(t *testing.T, db *sqlite.DB, slug string) *core.Org {
	t.Helper()
	ctx := context.Background()
	u := &core.User{Email: slug + "@example.com", Name: slug, PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	o := &core.Org{Slug: slug, Name: slug}
	if err := db.System().CreateOrg(ctx, o, u.ID, &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestInstallState(t *testing.T) {
	gh := githubtest.New(t)
	clk := &clock{t: time.Now()}
	app := newApp(t, gh, clk)
	st := app.NewState("org_a", "usr_a")
	if github.StateOrg(st) != "org_a" {
		t.Fatal("StateOrg")
	}
	if _, err := app.CheckState(st, "org_a", "usr_a"); err != nil {
		t.Fatalf("valid state: %v", err)
	}
	for name, c := range map[string][3]string{
		"other org":  {st, "org_b", "usr_a"},
		"other user": {st, "org_a", "usr_b"},
		"tampered":   {strings.Replace(st, st[:4], "AAAA", 1), "org_a", "usr_a"},
		"garbage":    {"x.y", "org_a", "usr_a"},
	} {
		if _, err := app.CheckState(c[0], c[1], c[2]); !errors.Is(err, github.ErrState) {
			t.Errorf("%s: %v", name, err)
		}
	}
	clk.Add(github.StateTTL + time.Minute)
	if _, err := app.CheckState(st, "org_a", "usr_a"); !errors.Is(err, github.ErrState) {
		t.Fatal("expired state accepted")
	}
	if !strings.Contains(app.InstallURL(st), "/apps/berth-test/installations/new?state=") {
		t.Fatal(app.InstallURL(st))
	}
}

func TestConnect(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, b := mkOrg(t, db, "alpha"), mkOrg(t, db, "bravo")
	clk := &clock{t: time.Now()}
	app := newApp(t, gh, clk)
	gh.AddInstallation(100, "alpha-gh", clk.Now().Add(-48*time.Hour)) // old: made before any state
	stale := app.NewState(a.ID, "usr_1")
	if _, err := app.Connect(ctx, db, a.ID, "usr_1", 100, stale); !errors.Is(err, github.ErrState) {
		t.Fatalf("old installation claimed with a fresh state: %v", err)
	}
	state := app.NewState(a.ID, "usr_1")
	gh.AddInstallation(200, "alpha-new", clk.Now().Add(30*time.Second))
	if _, err := app.Connect(ctx, db, a.ID, "usr_2", 200, state); !errors.Is(err, github.ErrState) {
		t.Fatal("state of another user accepted")
	}
	inst, err := app.Connect(ctx, db, a.ID, "usr_1", 200, state)
	if err != nil || inst.AccountLogin != "alpha-new" || inst.OrgID != a.ID {
		t.Fatalf("connect: %+v %v", inst, err)
	}
	if _, err := app.Connect(ctx, db, a.ID, "usr_1", 200, state); err != nil {
		t.Fatalf("idempotent connect: %v", err)
	}
	if _, err := app.Connect(ctx, db, b.ID, "usr_9", 200, app.NewState(b.ID, "usr_9")); !errors.Is(err, github.ErrInstallationUnavailable) || errors.Is(err, core.ErrConflict) {
		t.Fatalf("installation taken by a second org: %v", err)
	}
	if strings.Contains(github.ErrInstallationUnavailable.Error(), "org") {
		t.Fatal("the error names another org")
	}
	// An old installation of another org answers exactly as an old unlinked one does: whether
	// it belongs to someone is not revealed.
	_, errUnlinked := app.Connect(ctx, db, b.ID, "usr_9", 100, app.NewState(b.ID, "usr_9"))
	if err := db.Org(a.ID).AddInstallation(ctx, &core.GitHubInstallation{InstallationID: 100, AccountLogin: "alpha-gh"}); err != nil {
		t.Fatal(err)
	}
	_, errLinked := app.Connect(ctx, db, b.ID, "usr_9", 100, app.NewState(b.ID, "usr_9"))
	if !errors.Is(errLinked, github.ErrState) || errLinked.Error() != errUnlinked.Error() {
		t.Fatalf("linked %v vs unlinked %v", errLinked, errUnlinked)
	}
	if _, err := app.Connect(ctx, db, a.ID, "usr_1", 999, app.NewState(a.ID, "usr_1")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown installation: %v", err)
	}
}

func sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"zen":"x"}`)
	for name, c := range map[string]struct {
		secret, header string
		ok             bool
	}{
		"valid":         {"s3cret", sign("s3cret", body), true},
		"wrong secret":  {"s3cret", sign("other", body), false},
		"empty secret":  {"", sign("", body), false},
		"no prefix":     {"s3cret", strings.TrimPrefix(sign("s3cret", body), "sha256="), false},
		"sha1":          {"s3cret", "sha1=" + strings.TrimPrefix(sign("s3cret", body), "sha256="), false},
		"short":         {"s3cret", "sha256=abcd", false},
		"missing":       {"s3cret", "", false},
		"modified body": {"s3cret", sign("s3cret", []byte(`{"zen":"y"}`)), false},
	} {
		if got := github.VerifySignature(c.secret, body, c.header); got != c.ok {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
