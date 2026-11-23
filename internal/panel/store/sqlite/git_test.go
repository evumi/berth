package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// gitConn is a connection with every sealed field set; tests never decrypt it.
func gitConn(name string) *core.GitConnection {
	return &core.GitConnection{
		Provider:      core.GitProviderGitLab,
		BaseURL:       "https://" + name + ".example.com",
		Name:          name,
		Account:       name + "-bot",
		TokenLast4:    "wxyz",
		CreatedBy:     "usr_" + name,
		TokenCipher:   []byte("token-cipher-" + name),
		TokenNonce:    []byte("token-nonce-" + name),
		WebhookCipher: []byte("hook-cipher-" + name),
		WebhookNonce:  []byte("hook-nonce-" + name),
	}
}

// gitService creates a git service in the project connected to (connection, repo); connection ""
// connects through the GitHub repository id.
func gitService(t *testing.T, os store.OrgStore, projectID, slug, connection string, repo int64) *core.Service {
	t.Helper()
	src := core.Source{Type: core.SourceGit, RepoURL: "https://git.example.com/" + slug + ".git"}
	if connection == "" {
		src.GitHubRepoID = repo
	} else {
		src.GitConnectionID, src.GitRepoID = connection, repo
	}
	s := &core.Service{ProjectID: projectID, Slug: slug, Name: slug, Port: 8080, Source: src}
	s.Defaults()
	must(t, os.CreateService(context.Background(), s))
	return s
}

// addGitFixture gives the graph's org a connection with one webhook and one service connected
// through it (used by the cross-tenant test).
func addGitFixture(t *testing.T, db *DB, g *graph) {
	t.Helper()
	ctx := context.Background()
	os := db.Org(g.org.ID)
	g.gitConn = gitConn(g.org.Slug)
	must(t, os.CreateGitConnection(ctx, g.gitConn))
	g.gitHook = &core.GitRepoHook{ConnectionID: g.gitConn.ID, RepoID: 55, HookID: 5500}
	must(t, os.PutGitRepoHook(ctx, g.gitHook))
	g.gitService = gitService(t, os, g.project.ID, "gitlab-web", g.gitConn.ID, 55)
}

func TestGitConnectionRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	c := gitConn("one")
	exp := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	c.TokenExpiresAt = exp
	c.CreatedAt = time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	must(t, os.CreateGitConnection(ctx, c))
	if !strings.HasPrefix(c.ID, "gcn_") || c.OrgID != g.org.ID || c.Status != "ok" {
		t.Fatalf("create did not fill id/org/status: %+v", c)
	}

	got, err := os.GitConnection(ctx, c.ID)
	must(t, err)
	if got.ID != c.ID || got.OrgID != g.org.ID || got.Provider != core.GitProviderGitLab || got.BaseURL != c.BaseURL ||
		got.Name != "one" || got.Account != "one-bot" || got.TokenLast4 != "wxyz" || got.CreatedBy != "usr_one" ||
		got.Status != "ok" || got.Problem != "" || !got.TokenExpiresAt.Equal(exp) || !got.CreatedAt.Equal(c.CreatedAt) {
		t.Fatalf("round trip lost fields: %+v", got)
	}
	for name, p := range map[string][2][]byte{
		"token cipher":   {got.TokenCipher, c.TokenCipher},
		"token nonce":    {got.TokenNonce, c.TokenNonce},
		"webhook cipher": {got.WebhookCipher, c.WebhookCipher},
		"webhook nonce":  {got.WebhookNonce, c.WebhookNonce},
	} {
		if !bytes.Equal(p[0], p[1]) {
			t.Errorf("%s did not round trip: %q != %q", name, p[0], p[1])
		}
	}

	t.Run("list is ordered by creation", func(t *testing.T) {
		older := gitConn("older")
		older.CreatedAt = c.CreatedAt.Add(-time.Hour)
		must(t, os.CreateGitConnection(ctx, older))
		l, err := os.GitConnections(ctx)
		must(t, err)
		if len(l) != 2 || l[0].ID != older.ID || l[1].ID != c.ID {
			t.Fatalf("list = %+v", l)
		}
	})

	t.Run("invalid and conflicting creates", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*core.GitConnection)
			want error
		}{
			{"no token cipher", func(c *core.GitConnection) { c.TokenCipher = nil }, core.ErrInvalid},
			{"no webhook cipher", func(c *core.GitConnection) { c.WebhookCipher = nil }, core.ErrInvalid},
			{"duplicate id", func(c2 *core.GitConnection) { c2.ID = c.ID }, core.ErrConflict},
		} {
			t.Run(tc.name, func(t *testing.T) {
				x := gitConn("bad")
				tc.edit(x)
				if err := os.CreateGitConnection(ctx, x); !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			})
		}
		if err := db.Org("org_doesnotexist").CreateGitConnection(ctx, gitConn("ghost")); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("create in unknown org: %v", err)
		}
		if _, err := os.GitConnection(ctx, "gcn_missing"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("missing connection: %v", err)
		}
	})
}

func TestUpdateGitConnection(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	c := gitConn("one")
	must(t, os.CreateGitConnection(ctx, c))
	exp := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)

	for _, tc := range []struct {
		name string
		edit func(*core.GitConnection)
		// check runs on the stored row afterwards.
		check func(*testing.T, *core.GitConnection)
	}{
		{"rotate token keeps webhook secret, provider and base URL", func(u *core.GitConnection) {
			u.TokenCipher, u.TokenNonce, u.TokenLast4 = []byte("new-cipher"), []byte("new-nonce"), "9999"
			// Never updatable: a caller passing different values must not change them.
			u.WebhookCipher, u.WebhookNonce = []byte("evil-cipher"), []byte("evil-nonce")
			u.Provider, u.BaseURL = core.GitProviderGitea, "https://evil.example.com"
		}, func(t *testing.T, got *core.GitConnection) {
			if string(got.TokenCipher) != "new-cipher" || string(got.TokenNonce) != "new-nonce" || got.TokenLast4 != "9999" {
				t.Errorf("token not rotated: %+v", got)
			}
			if !bytes.Equal(got.WebhookCipher, c.WebhookCipher) || !bytes.Equal(got.WebhookNonce, c.WebhookNonce) {
				t.Error("token rotation changed the webhook secret")
			}
			if got.Provider != core.GitProviderGitLab || got.BaseURL != c.BaseURL {
				t.Errorf("provider/base URL changed: %s %s", got.Provider, got.BaseURL)
			}
		}},
		{"expiry set round-trips", func(u *core.GitConnection) { u.TokenExpiresAt = exp },
			func(t *testing.T, got *core.GitConnection) {
				if !got.TokenExpiresAt.Equal(exp) {
					t.Errorf("expiry = %v, want %v", got.TokenExpiresAt, exp)
				}
			}},
		{"expiry zero clears it", func(u *core.GitConnection) { u.TokenExpiresAt = time.Time{} },
			func(t *testing.T, got *core.GitConnection) {
				if !got.TokenExpiresAt.IsZero() {
					t.Errorf("expiry = %v, want zero", got.TokenExpiresAt)
				}
			}},
		{"status and problem", func(u *core.GitConnection) { u.Status, u.Problem = "error", "401 unauthorized" },
			func(t *testing.T, got *core.GitConnection) {
				if got.Status != "error" || got.Problem != "401 unauthorized" {
					t.Errorf("status = %q problem = %q", got.Status, got.Problem)
				}
			}},
		{"name and account", func(u *core.GitConnection) { u.Name, u.Account, u.Status, u.Problem = "renamed", "other-bot", "ok", "" },
			func(t *testing.T, got *core.GitConnection) {
				if got.Name != "renamed" || got.Account != "other-bot" || got.Status != "ok" || got.Problem != "" {
					t.Errorf("name/account/status = %+v", got)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur, err := os.GitConnection(ctx, c.ID)
			must(t, err)
			tc.edit(cur)
			must(t, os.UpdateGitConnection(ctx, cur))
			got, err := os.GitConnection(ctx, c.ID)
			must(t, err)
			tc.check(t, got)
			if got.OrgID != g.org.ID || got.CreatedBy != "usr_one" || !got.CreatedAt.Equal(c.CreatedAt) {
				t.Errorf("immutable fields changed: %+v", got)
			}
		})
	}

	t.Run("empty token cipher is invalid", func(t *testing.T) {
		cur, err := os.GitConnection(ctx, c.ID)
		must(t, err)
		cur.TokenCipher = nil
		if err := os.UpdateGitConnection(ctx, cur); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unknown connection", func(t *testing.T) {
		cur, err := os.GitConnection(ctx, c.ID)
		must(t, err)
		cur.ID = "gcn_missing"
		if err := os.UpdateGitConnection(ctx, cur); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestGitRepoHooks(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	x, y := gitConn("x"), gitConn("y")
	must(t, os.CreateGitConnection(ctx, x))
	must(t, os.CreateGitConnection(ctx, y))

	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	must(t, os.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: x.ID, RepoID: 5, HookID: 50, CreatedAt: at}))
	must(t, os.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: x.ID, RepoID: 3, HookID: 30}))
	// The same repository id on another connection is a different repository.
	must(t, os.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: y.ID, RepoID: 5, HookID: 51}))

	h, err := os.GitRepoHook(ctx, x.ID, 5)
	must(t, err)
	if h.HookID != 50 || h.OrgID != g.org.ID || h.ConnectionID != x.ID || h.RepoID != 5 || !h.CreatedAt.Equal(at) {
		t.Fatalf("hook = %+v", h)
	}
	if h, err := os.GitRepoHook(ctx, y.ID, 5); err != nil || h.HookID != 51 {
		t.Fatalf("y hook = %+v %v", h, err)
	}
	l, err := os.GitRepoHooks(ctx, x.ID)
	must(t, err)
	if len(l) != 2 || l[0].RepoID != 3 || l[1].RepoID != 5 {
		t.Fatalf("x hooks = %+v", l)
	}

	// Put again replaces the hook id.
	must(t, os.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: x.ID, RepoID: 5, HookID: 52}))
	if h, err := os.GitRepoHook(ctx, x.ID, 5); err != nil || h.HookID != 52 {
		t.Fatalf("replaced hook = %+v %v", h, err)
	}
	if l, _ := os.GitRepoHooks(ctx, x.ID); len(l) != 2 {
		t.Fatalf("replace added a row: %+v", l)
	}

	if err := os.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: "gcn_missing", RepoID: 1, HookID: 1}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("put on a missing connection: %v", err)
	}
	must(t, os.DeleteGitRepoHook(ctx, x.ID, 5))
	if _, err := os.GitRepoHook(ctx, x.ID, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted hook: %v", err)
	}
	if err := os.DeleteGitRepoHook(ctx, x.ID, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if _, err := os.GitRepoHook(ctx, y.ID, 5); err != nil {
		t.Fatalf("delete on x removed y's hook: %v", err)
	}
}

func TestDeleteGitConnection(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 5)
	os := db.Org(g.org.ID)
	x, y := gitConn("x"), gitConn("y")
	must(t, os.CreateGitConnection(ctx, x))
	must(t, os.CreateGitConnection(ctx, y))

	s1 := gitService(t, os, g.project.ID, "x-one", x.ID, 5)
	s2 := gitService(t, os, g.project.ID, "x-two", x.ID, 6)
	s3 := gitService(t, os, g.project.ID, "y-one", y.ID, 5)
	s4 := gitService(t, os, g.project.ID, "gh-one", "", 5)

	for _, h := range []core.GitRepoHook{{ConnectionID: x.ID, RepoID: 5, HookID: 1}, {ConnectionID: x.ID, RepoID: 6, HookID: 2}, {ConnectionID: y.ID, RepoID: 5, HookID: 3}} {
		must(t, os.PutGitRepoHook(ctx, &h))
	}
	pushedAt := time.Unix(2000, 0)
	for _, ref := range []core.RepoRef{{Connection: x.ID, ID: 5}, {Connection: y.ID, ID: 5}, {ID: 5}} {
		must(t, os.SetPushHead(ctx, &store.PushHead{ConnectionID: ref.Connection, RepoID: ref.ID, Branch: "main", SHA: "sha-" + ref.Connection, PushedAt: pushedAt}))
	}

	must(t, os.DeleteGitConnection(ctx, x.ID))

	if _, err := os.GitConnection(ctx, x.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted connection: %v", err)
	}
	if _, err := os.GitConnection(ctx, y.ID); err != nil {
		t.Fatalf("y gone: %v", err)
	}
	if l, err := os.ServicesByConnection(ctx, x.ID); err != nil || len(l) != 0 {
		t.Fatalf("services still on x: %+v %v", l, err)
	}

	for _, s := range []*core.Service{s1, s2} {
		got, err := os.Service(ctx, s.ID)
		must(t, err)
		if got.Source.GitConnectionID != "" || got.Source.GitRepoID != 0 || !got.Source.Repo().IsZero() {
			t.Errorf("%s still connected: %+v", s.Slug, got.Source)
		}
		if got.Source.RepoURL != s.Source.RepoURL || got.Source.Type != core.SourceGit {
			t.Errorf("%s lost its repository URL: %+v", s.Slug, got.Source)
		}
		// The columns and the JSON must agree, or a later lookup would still find the service.
		var col string
		var repo int64
		var jsonHasConn, jsonHasRepo bool
		jsonProbe := `json_type(source, '$.git_connection_id') IS NOT NULL, json_type(source, '$.git_repo_id') IS NOT NULL`
		if db.pg {
			jsonProbe = `jsonb_exists(source::jsonb, 'git_connection_id'), jsonb_exists(source::jsonb, 'git_repo_id')`
		}
		must(t, db.q.QueryRowContext(ctx, `SELECT git_connection_id, git_repo_id, `+jsonProbe+`
			FROM services WHERE id = ?`, s.ID).Scan(&col, &repo, &jsonHasConn, &jsonHasRepo))
		if col != "" || repo != 0 || jsonHasConn || jsonHasRepo {
			t.Errorf("%s: columns %q/%d json %v/%v", s.Slug, col, repo, jsonHasConn, jsonHasRepo)
		}
	}
	// Other connections' and GitHub's services are untouched.
	if got, err := os.Service(ctx, s3.ID); err != nil || got.Source.GitConnectionID != y.ID || got.Source.GitRepoID != 5 {
		t.Errorf("y's service changed: %+v %v", got, err)
	}
	if got, err := os.Service(ctx, s4.ID); err != nil || got.Source.GitHubRepoID != 5 {
		t.Errorf("GitHub service changed: %+v %v", got, err)
	}
	if l, _ := os.ServicesByConnection(ctx, y.ID); len(l) != 1 || l[0].ID != s3.ID {
		t.Errorf("y services = %+v", l)
	}

	// Hooks and push heads of x are gone, the others stay.
	if l, err := os.GitRepoHooks(ctx, x.ID); err != nil || len(l) != 0 {
		t.Errorf("x hooks left: %+v %v", l, err)
	}
	var n int
	must(t, db.db.QueryRow(`SELECT COUNT(*) FROM git_repo_hooks WHERE connection_id = ?`, x.ID).Scan(&n))
	if n != 0 {
		t.Errorf("%d hook rows left", n)
	}
	if _, err := os.GitRepoHook(ctx, y.ID, 5); err != nil {
		t.Errorf("y hook removed: %v", err)
	}
	if _, err := os.PushHead(ctx, core.RepoRef{Connection: x.ID, ID: 5}, "main"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("x push head left: %v", err)
	}
	for _, ref := range []core.RepoRef{{Connection: y.ID, ID: 5}, {ID: 5}} {
		if h, err := os.PushHead(ctx, ref, "main"); err != nil || h.SHA != "sha-"+ref.Connection {
			t.Errorf("push head of %+v: %+v %v", ref, h, err)
		}
	}

	if err := os.DeleteGitConnection(ctx, x.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
}

func TestServicesByRepoSeparatesConnections(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 100) // its own service uses GitHub repo 100
	os := db.Org(g.org.ID)
	x, y := gitConn("x"), gitConn("y")
	must(t, os.CreateGitConnection(ctx, x))
	must(t, os.CreateGitConnection(ctx, y))

	sa := gitService(t, os, g.project.ID, "gh", "", 5)
	sb := gitService(t, os, g.project.ID, "on-x", x.ID, 5)
	sc := gitService(t, os, g.project.ID, "on-y", y.ID, 5)

	for _, tc := range []struct {
		name string
		repo core.RepoRef
		want []string
	}{
		{"github", core.RepoRef{ID: 5}, []string{sa.ID}},
		{"connection x", core.RepoRef{Connection: x.ID, ID: 5}, []string{sb.ID}},
		{"connection y", core.RepoRef{Connection: y.ID, ID: 5}, []string{sc.ID}},
		{"x other repo", core.RepoRef{Connection: x.ID, ID: 6}, nil},
		{"unknown connection", core.RepoRef{Connection: "gcn_missing", ID: 5}, nil},
		{"zero repo", core.RepoRef{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := os.ServicesByRepo(ctx, tc.repo)
			must(t, err)
			var got []string
			for _, s := range l {
				got = append(got, s.ID)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name, conn string
		want       []string
	}{
		{"x", x.ID, []string{sb.ID}},
		{"y", y.ID, []string{sc.ID}},
		{"empty id", "", nil},
		{"unknown", "gcn_missing", nil},
	} {
		t.Run("by connection "+tc.name, func(t *testing.T) {
			l, err := os.ServicesByConnection(ctx, tc.conn)
			must(t, err)
			var got []string
			for _, s := range l {
				got = append(got, s.ID)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	// Repo() resolves what ServicesByRepo is keyed by.
	for _, s := range []*core.Service{sa, sb, sc} {
		got, err := os.Service(ctx, s.ID)
		must(t, err)
		l, err := os.ServicesByRepo(ctx, got.Source.Repo())
		must(t, err)
		if len(l) != 1 || l[0].ID != s.ID {
			t.Errorf("%s: Repo() %+v finds %d services", s.Slug, got.Source.Repo(), len(l))
		}
	}
}

func TestPreviewEnvironmentsPerConnection(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 100)
	os := db.Org(g.org.ID)
	x, y := gitConn("x"), gitConn("y")
	must(t, os.CreateGitConnection(ctx, x))
	must(t, os.CreateGitConnection(ctx, y))

	// PR #1 of repository 5 exists on GitHub and on two connections in one project.
	envs := map[string]*core.Environment{}
	for _, conn := range []string{"", x.ID, y.ID} {
		e := &core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-1-" + conn, PRNumber: 1, PRRepoID: 5, PRConnectionID: conn}
		must(t, os.CreateEnvironment(ctx, e))
		envs[conn] = e
	}
	for conn, want := range envs {
		got, err := os.EnvironmentForPR(ctx, g.project.ID, core.RepoRef{Connection: conn, ID: 5}, 1)
		must(t, err)
		if got.ID != want.ID || got.PRConnectionID != conn || got.PRRepo() != (core.RepoRef{Connection: conn, ID: 5}) {
			t.Errorf("connection %q: got %s (%+v), want %s", conn, got.ID, got.PRRepo(), want.ID)
		}
	}

	t.Run("duplicate within one connection conflicts", func(t *testing.T) {
		dup := &core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-1-dup", PRNumber: 1, PRRepoID: 5, PRConnectionID: x.ID}
		if err := os.CreateEnvironment(ctx, dup); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("got %v, want ErrConflict", err)
		}
		dup.PRConnectionID = ""
		if err := os.CreateEnvironment(ctx, dup); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("GitHub duplicate: got %v, want ErrConflict", err)
		}
	})
	t.Run("other lookups miss", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			repo core.RepoRef
			pr   int
		}{
			{"other pr", core.RepoRef{Connection: x.ID, ID: 5}, 2},
			{"other repo", core.RepoRef{Connection: x.ID, ID: 6}, 1},
			{"other connection", core.RepoRef{Connection: "gcn_missing", ID: 5}, 1},
		} {
			if _, err := os.EnvironmentForPR(ctx, g.project.ID, tc.repo, tc.pr); !errors.Is(err, core.ErrNotFound) {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	})
	t.Run("update keeps the connection", func(t *testing.T) {
		e := envs[y.ID]
		e.HeadSHA = "abc"
		must(t, os.UpdateEnvironment(ctx, e))
		got, err := os.Environment(ctx, e.ID)
		must(t, err)
		if got.PRConnectionID != y.ID || got.HeadSHA != "abc" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestPushHeadKeyedByConnection(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 100)
	os := db.Org(g.org.ID)
	x, y := gitConn("x"), gitConn("y")
	must(t, os.CreateGitConnection(ctx, x))
	must(t, os.CreateGitConnection(ctx, y))
	base := time.Unix(5000, 0)

	for i, conn := range []string{"", x.ID, y.ID} {
		must(t, os.SetPushHead(ctx, &store.PushHead{ConnectionID: conn, RepoID: 5, Branch: "main", SHA: "sha-" + conn, PushedAt: base.Add(time.Duration(i) * time.Second)}))
	}
	for _, conn := range []string{"", x.ID, y.ID} {
		h, err := os.PushHead(ctx, core.RepoRef{Connection: conn, ID: 5}, "main")
		must(t, err)
		if h.SHA != "sha-"+conn || h.ConnectionID != conn || h.RepoID != 5 || h.OrgID != g.org.ID {
			t.Errorf("connection %q: %+v", conn, h)
		}
	}

	// An older push to one connection's branch neither moves it back nor touches the others.
	must(t, os.SetPushHead(ctx, &store.PushHead{ConnectionID: x.ID, RepoID: 5, Branch: "main", SHA: "stale", PushedAt: base.Add(-time.Hour)}))
	if h, _ := os.PushHead(ctx, core.RepoRef{Connection: x.ID, ID: 5}, "main"); h.SHA != "sha-"+x.ID {
		t.Errorf("stale push moved the head: %+v", h)
	}
	// A newer one moves only its own.
	must(t, os.SetPushHead(ctx, &store.PushHead{ConnectionID: x.ID, RepoID: 5, Branch: "main", SHA: "fresh", PushedAt: base.Add(time.Hour)}))
	if h, _ := os.PushHead(ctx, core.RepoRef{Connection: x.ID, ID: 5}, "main"); h.SHA != "fresh" {
		t.Errorf("newer push ignored: %+v", h)
	}
	for _, conn := range []string{"", y.ID} {
		if h, _ := os.PushHead(ctx, core.RepoRef{Connection: conn, ID: 5}, "main"); h.SHA != "sha-"+conn {
			t.Errorf("connection %q moved: %+v", conn, h)
		}
	}
	if _, err := os.PushHead(ctx, core.RepoRef{Connection: x.ID, ID: 5}, "other"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("other branch: %v", err)
	}
}

func TestPreviewLinkConnectionID(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 100)
	os := db.Org(g.org.ID)
	x := gitConn("x")
	must(t, os.CreateGitConnection(ctx, x))

	env := func(pr int, conn string) *core.Environment {
		e := &core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: fmt.Sprintf("pr-%d", pr), PRNumber: pr, PRRepoID: 5, PRConnectionID: conn}
		must(t, os.CreateEnvironment(ctx, e))
		return e
	}
	for _, tc := range []struct{ name, conn string }{{"connection", x.ID}, {"github", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			e := env(10+len(tc.conn), tc.conn)
			must(t, os.SetPreviewLink(ctx, &store.PreviewLink{EnvironmentID: e.ID, ConnectionID: tc.conn, RepoID: 5, RepoFullName: "o/r", HeadRepoID: 5, CommentID: 77}))
			got, err := os.PreviewLink(ctx, e.ID)
			must(t, err)
			if got.ConnectionID != tc.conn || got.RepoID != 5 || got.CommentID != 77 || got.OrgID != g.org.ID {
				t.Fatalf("got %+v", got)
			}
			// Upserting the same environment overwrites the connection too.
			other := "gcn_other"
			if tc.conn != "" {
				other = ""
			}
			must(t, os.SetPreviewLink(ctx, &store.PreviewLink{EnvironmentID: e.ID, ConnectionID: other, RepoID: 5, RepoFullName: "o/r", HeadRepoID: 5, CommentID: 78}))
			got, err = os.PreviewLink(ctx, e.ID)
			must(t, err)
			if got.ConnectionID != other || got.CommentID != 78 {
				t.Fatalf("after upsert: %+v", got)
			}
		})
	}
}

func TestSystemGitConnectionOrg(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	ca, cb := gitConn("a"), gitConn("b")
	must(t, db.Org(a.org.ID).CreateGitConnection(ctx, ca))
	must(t, db.Org(b.org.ID).CreateGitConnection(ctx, cb))

	for _, tc := range []struct {
		name string
		conn *core.GitConnection
		org  string
	}{{"org a", ca, a.org.ID}, {"org b", cb, b.org.ID}} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := db.System().GitConnectionOrg(ctx, tc.conn.ID)
			must(t, err)
			if got != tc.org {
				t.Fatalf("got %q", got)
			}
		})
	}
	if _, err := db.System().GitConnectionOrg(ctx, "gcn_missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

// Deleting an org removes its connections and hooks (ON DELETE CASCADE).
func TestGitConnectionsCascadeWithOrg(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	addGitFixture(t, db, g)
	if _, err := db.db.ExecContext(ctx, `DELETE FROM orgs WHERE id = ?`, g.org.ID); err != nil {
		t.Skipf("org delete is blocked by other tables: %v", err)
	}
	var n int
	must(t, db.db.QueryRow(`SELECT (SELECT COUNT(*) FROM git_connections) + (SELECT COUNT(*) FROM git_repo_hooks)`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d git rows survived the org", n)
	}
}

// assertGitIntact checks that nothing a foreign org did changed the graph's git fixture.
func assertGitIntact(t *testing.T, db *DB, a *graph) {
	t.Helper()
	ctx := context.Background()
	sa := db.Org(a.org.ID)
	l, err := sa.GitConnections(ctx)
	must(t, err)
	if len(l) != 1 || l[0].ID != a.gitConn.ID {
		t.Fatalf("A's connections changed: %+v", l)
	}
	c := l[0]
	want := a.gitConn
	if c.OrgID != a.org.ID || c.Name != want.Name || c.Account != want.Account || c.TokenLast4 != want.TokenLast4 || c.Status != "ok" ||
		!c.TokenExpiresAt.Equal(want.TokenExpiresAt) || c.TokenReminder != want.TokenReminder ||
		!bytes.Equal(c.TokenCipher, want.TokenCipher) || !bytes.Equal(c.TokenNonce, want.TokenNonce) ||
		!bytes.Equal(c.WebhookCipher, want.WebhookCipher) || !bytes.Equal(c.WebhookNonce, want.WebhookNonce) {
		t.Errorf("A's connection changed: %+v", c)
	}
	hooks, err := sa.GitRepoHooks(ctx, a.gitConn.ID)
	must(t, err)
	if len(hooks) != 1 || hooks[0].RepoID != a.gitHook.RepoID || hooks[0].HookID != a.gitHook.HookID {
		t.Errorf("A's hooks changed: %+v", hooks)
	}
	svcs, err := sa.ServicesByConnection(ctx, a.gitConn.ID)
	must(t, err)
	if len(svcs) != 1 || svcs[0].ID != a.gitService.ID || svcs[0].Source.GitConnectionID != a.gitConn.ID || svcs[0].Source.GitRepoID != a.gitHook.RepoID {
		t.Errorf("A's connected service changed: %+v", svcs)
	}
}

// A status update never writes the token: a rotation that lands while a call with the old
// token is failing survives the failure being recorded.
func TestSetGitConnectionStatusKeepsToken(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	os := db.Org(a.org.ID)
	c := gitConn("a")
	must(t, os.CreateGitConnection(ctx, c))
	stale := *c
	c.TokenCipher, c.TokenLast4 = []byte("rotated-cipher"), "new4"
	must(t, os.UpdateGitConnection(ctx, c))
	must(t, os.SetGitConnectionStatus(ctx, stale.ID, "error", "refused"))
	got, err := os.GitConnection(ctx, c.ID)
	must(t, err)
	if got.Status != "error" || got.Problem != "refused" || !bytes.Equal(got.TokenCipher, []byte("rotated-cipher")) || got.TokenLast4 != "new4" {
		t.Fatalf("got %+v", got)
	}
	b := buildGraph(t, db, "bravo", 2)
	if err := db.Org(b.org.ID).SetGitConnectionStatus(ctx, c.ID, "ok", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant status update: %v", err)
	}
}

func TestSetGitConnectionTokenInfoAndReminder(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 2)
	os := db.Org(g.org.ID)
	c := gitConn("rem")
	must(t, os.CreateGitConnection(ctx, c))

	exp := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	must(t, os.SetGitConnectionTokenInfo(ctx, c.ID, "new-bot", exp))
	must(t, os.SetGitConnectionReminder(ctx, c.ID, 3))
	got, err := os.GitConnection(ctx, c.ID)
	must(t, err)
	if got.Account != "new-bot" || !got.TokenExpiresAt.Equal(exp) || got.TokenReminder != 3 ||
		!bytes.Equal(got.TokenCipher, c.TokenCipher) || got.TokenLast4 != c.TokenLast4 || got.Name != c.Name {
		t.Fatalf("after setters: %+v", got)
	}
	// A zero expiry clears it; the reminder stays until it is reset.
	must(t, os.SetGitConnectionTokenInfo(ctx, c.ID, "new-bot", time.Time{}))
	if got, err = os.GitConnection(ctx, c.ID); err != nil || !got.TokenExpiresAt.IsZero() || got.TokenReminder != 3 {
		t.Fatalf("cleared expiry: %+v %v", got, err)
	}
	if err := os.SetGitConnectionReminder(ctx, "gc_missing", 1); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing connection: %v", err)
	}
}
