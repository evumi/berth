package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func testToken(project, env, hash string) *store.APIToken {
	return &store.APIToken{ProjectID: project, EnvironmentID: env, Name: "ci", Permissions: []string{"queues:consume", "queues:send"},
		Prefix: "bat_abcdefgh", Hash: []byte(hash), CreatedBy: "usr_x"}
}

func TestAPITokens(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	a := testToken(g.project.ID, g.prod.ID, "hash-a")
	a.ExpiresAt = exp
	must(t, os.CreateAPIToken(ctx, a, 2))
	if a.ID == "" || a.OrgID != g.org.ID || a.CreatedAt.IsZero() {
		t.Fatalf("created %+v", a)
	}
	b := testToken(g.project.ID, g.preview.ID, "hash-b")
	b.CreatedAt = a.CreatedAt.Add(time.Second)
	must(t, os.CreateAPIToken(ctx, b, 2))
	if err := os.CreateAPIToken(ctx, testToken(g.project.ID, g.prod.ID, "hash-c"), 2); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("quota: %v", err)
	}
	if err := os.CreateAPIToken(ctx, testToken(g.project.ID, g.prod.ID, "hash-a"), 0); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("same hash: %v", err)
	}
	if err := os.CreateAPIToken(ctx, testToken("prj_other", g.prod.ID, "hash-d"), 0); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("environment of another project: %v", err)
	}
	if err := os.CreateAPIToken(ctx, testToken(g.project.ID, "env_missing", "hash-d"), 0); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown environment: %v", err)
	}

	l, err := os.APITokens(ctx, g.project.ID)
	must(t, err)
	if len(l) != 2 || l[0].ID != b.ID || l[1].ID != a.ID || len(l[1].Permissions) != 2 || !l[1].ExpiresAt.Equal(exp) {
		t.Fatalf("list %+v", l)
	}
	got, err := db.System().APITokenByHash(ctx, []byte("hash-a"))
	must(t, err)
	if got.ID != a.ID || got.ProjectID != g.project.ID || got.EnvironmentID != g.prod.ID || string(got.Hash) != "hash-a" || !got.Usable(time.Now()) {
		t.Fatalf("by hash %+v", got)
	}
	if got.Usable(exp.Add(time.Second)) {
		t.Fatal("usable after expiry")
	}
	if _, err := db.System().APITokenByHash(ctx, []byte("nope")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown hash: %v", err)
	}

	at := time.Now().UTC().Truncate(time.Microsecond)
	must(t, os.TouchAPIToken(ctx, a.ID, at))
	must(t, os.RevokeAPIToken(ctx, a.ID, at))
	must(t, os.RevokeAPIToken(ctx, a.ID, at.Add(time.Hour))) // once
	got, err = os.APIToken(ctx, a.ID)
	must(t, err)
	if !got.LastUsedAt.Equal(at) || !got.RevokedAt.Equal(at) || got.Usable(at) {
		t.Fatalf("revoked %+v", got)
	}
	// Revoked tokens are not listed and free their quota slot; the hash still finds them (so a
	// revoked token is refused, not unknown).
	if l, _ := os.APITokens(ctx, g.project.ID); len(l) != 1 || l[0].ID != b.ID {
		t.Fatalf("list after revoke %+v", l)
	}
	must(t, os.CreateAPIToken(ctx, testToken(g.project.ID, g.prod.ID, "hash-e"), 2))
	if got, err := db.System().APITokenByHash(ctx, []byte("hash-a")); err != nil || got.RevokedAt.IsZero() {
		t.Fatalf("revoked by hash: %+v %v", got, err)
	}
	if err := os.TouchAPIToken(ctx, "tok_missing", at); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("touch unknown: %v", err)
	}
}

// apiTokenCrossTenant: org B can neither see, create in, revoke nor touch org A's tokens.
func apiTokenCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	ta := testToken(a.project.ID, a.prod.ID, "cross-"+a.org.ID)
	must(t, sa.CreateAPIToken(ctx, ta, 0))
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	intact := func(t *testing.T) {
		t.Helper()
		x, err := sa.APIToken(ctx, ta.ID)
		must(t, err)
		if !x.RevokedAt.IsZero() || !x.LastUsedAt.IsZero() {
			t.Fatalf("A's token changed: %+v", x)
		}
	}
	return map[string]func(*testing.T){
		"CreateAPIToken": func(t *testing.T) {
			notFound(t, sb.CreateAPIToken(ctx, testToken(a.project.ID, a.prod.ID, "evil-1"), 0))
			// B's project with A's environment.
			notFound(t, sb.CreateAPIToken(ctx, testToken(b.project.ID, a.prod.ID, "evil-2"), 0))
		},
		"APITokens": func(t *testing.T) { _, err := sb.APITokens(ctx, a.project.ID); notFound(t, err) },
		"APIToken":  func(t *testing.T) { _, err := sb.APIToken(ctx, ta.ID); notFound(t, err) },
		"RevokeAPIToken": func(t *testing.T) {
			notFound(t, sb.RevokeAPIToken(ctx, ta.ID, time.Now()))
			intact(t)
		},
		"TouchAPIToken": func(t *testing.T) {
			notFound(t, sb.TouchAPIToken(ctx, ta.ID, time.Now()))
			intact(t)
		},
	}
}
