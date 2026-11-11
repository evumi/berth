package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestOAuthGrantsAndTokens(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	sys := db.System()
	at := time.Now().UTC().Truncate(time.Microsecond)

	grant := &store.OAuthGrant{UserID: g.user.ID, ClientID: "berth-cli", DeviceName: "laptop",
		Scopes: []string{"projects:read", "secrets:reveal"}, OrgIDs: []string{g.org.ID}, HighRiskExpiresAt: at.Add(time.Hour)}
	must(t, sys.CreateOAuthGrant(ctx, grant))
	if err := sys.CreateOAuthGrant(ctx, &store.OAuthGrant{UserID: g.user.ID, ClientID: "berth-cli", Scopes: []string{"x"}}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("grant without orgs: %v", err)
	}
	got, err := sys.OAuthGrant(ctx, grant.ID)
	must(t, err)
	if !got.HasOrg(g.org.ID) || len(got.Scopes) != 2 || !got.HighRiskExpiresAt.Equal(at.Add(time.Hour)) || got.DeviceName != "laptop" {
		t.Fatalf("grant %+v", got)
	}

	access := &store.OAuthToken{Hash: []byte("access-1"), GrantID: grant.ID, Kind: store.OAuthAccess, ExpiresAt: at.Add(time.Hour)}
	refresh := &store.OAuthToken{Hash: []byte("refresh-1"), GrantID: grant.ID, Kind: store.OAuthRefresh, ExpiresAt: at.Add(24 * time.Hour)}
	must(t, sys.CreateOAuthTokens(ctx, access, refresh))
	if tok, err := sys.OAuthToken(ctx, []byte("access-1"), at); err != nil || tok.GrantID != grant.ID || tok.Kind != store.OAuthAccess {
		t.Fatalf("access token %+v %v", tok, err)
	}
	if _, err := sys.OAuthToken(ctx, []byte("access-1"), at.Add(2*time.Hour)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired access token: %v", err)
	}

	// Rotation: the old refresh token is spent, the new pair works.
	must(t, sys.RotateOAuthRefresh(ctx, []byte("refresh-1"), at,
		&store.OAuthToken{Hash: []byte("access-2"), GrantID: grant.ID, Kind: store.OAuthAccess, ExpiresAt: at.Add(time.Hour)},
		&store.OAuthToken{Hash: []byte("refresh-2"), GrantID: grant.ID, Kind: store.OAuthRefresh, ExpiresAt: at.Add(24 * time.Hour)}))
	if _, err := sys.OAuthToken(ctx, []byte("access-2"), at); err != nil {
		t.Fatalf("rotated access token: %v", err)
	}
	// Replaying the spent token revokes the whole grant.
	if err := sys.RotateOAuthRefresh(ctx, []byte("refresh-1"), at,
		&store.OAuthToken{Hash: []byte("access-3"), GrantID: grant.ID, Kind: store.OAuthAccess, ExpiresAt: at.Add(time.Hour)}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("replay: %v", err)
	}
	for _, h := range []string{"access-1", "access-2", "refresh-2", "access-3"} {
		if _, err := sys.OAuthToken(ctx, []byte(h), at); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s after replay: %v", h, err)
		}
	}
	if _, err := sys.OAuthGrant(ctx, grant.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("grant after replay: %v", err)
	}
	if err := sys.CreateOAuthTokens(ctx, &store.OAuthToken{Hash: []byte("late"), GrantID: grant.ID, Kind: store.OAuthAccess, ExpiresAt: at.Add(time.Hour)}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("token for a revoked grant: %v", err)
	}
}

func TestOAuthGrantsAreTheUsers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	sys := db.System()
	at := time.Now().UTC()

	mine := &store.OAuthGrant{UserID: g.user.ID, ClientID: "berth-cli", Scopes: []string{"projects:read"}, OrgIDs: []string{g.org.ID}}
	theirs := &store.OAuthGrant{UserID: g.member.ID, ClientID: "berth-cli", Scopes: []string{"projects:read"}, OrgIDs: []string{g.org.ID}}
	must(t, sys.CreateOAuthGrant(ctx, mine))
	must(t, sys.CreateOAuthGrant(ctx, theirs))
	must(t, sys.CreateOAuthTokens(ctx, &store.OAuthToken{Hash: []byte("theirs"), GrantID: theirs.ID, Kind: store.OAuthAccess, ExpiresAt: at.Add(time.Hour)}))

	if err := sys.RevokeOAuthGrant(ctx, g.user.ID, theirs.ID, at); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("revoking another user's grant: %v", err)
	}
	l, err := sys.OAuthGrants(ctx, g.user.ID)
	must(t, err)
	if len(l) != 1 || l[0].ID != mine.ID {
		t.Fatalf("list %+v", l)
	}

	// A password reset ends every grant of that user and nobody else's.
	must(t, sys.PutPasswordReset(ctx, g.member.ID, []byte("reset"), at.Add(time.Hour)))
	if _, err := sys.ResetPassword(ctx, []byte("reset"), "new-hash", at); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.OAuthToken(ctx, []byte("theirs"), at); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("token after password reset: %v", err)
	}
	if _, err := sys.OAuthGrant(ctx, mine.ID); err != nil {
		t.Fatalf("other user's grant after reset: %v", err)
	}
	must(t, sys.RevokeOAuthGrant(ctx, g.user.ID, mine.ID, at))
	if err := sys.RevokeOAuthGrant(ctx, g.user.ID, mine.ID, at); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("revoking twice: %v", err)
	}
}

func TestOAuthGrantResource(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	sys := db.System()
	at := time.Now().UTC().Truncate(time.Microsecond)
	for _, tc := range []struct {
		in, want string
		err      error
	}{
		{"", "", nil},
		{"cli", "", nil},
		{store.OAuthResourceMCP, store.OAuthResourceMCP, nil},
		{"https://evil.example/mcp", "", core.ErrInvalid},
	} {
		t.Run("resource="+tc.in, func(t *testing.T) {
			grant := &store.OAuthGrant{UserID: g.user.ID, ClientID: "https://client.example/meta.json", Resource: tc.in,
				Scopes: []string{"projects:read"}, OrgIDs: []string{g.org.ID}}
			err := sys.CreateOAuthGrant(ctx, grant)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("create: %v", err)
				}
				return
			}
			must(t, err)
			got, err := sys.OAuthGrant(ctx, grant.ID)
			must(t, err)
			if got.Resource != tc.want || got.ClientID != "https://client.example/meta.json" {
				t.Fatalf("grant %+v", got)
			}
			// Rotation keeps the grant, so the audience survives it.
			must(t, sys.CreateOAuthTokens(ctx, &store.OAuthToken{Hash: []byte("r1-" + grant.ID), GrantID: grant.ID, Kind: store.OAuthRefresh, ExpiresAt: at.Add(time.Hour)}))
			must(t, sys.RotateOAuthRefresh(ctx, []byte("r1-"+grant.ID), at,
				&store.OAuthToken{Hash: []byte("r2-" + grant.ID), GrantID: grant.ID, Kind: store.OAuthRefresh, ExpiresAt: at.Add(time.Hour)}))
			list, err := sys.OAuthGrants(ctx, g.user.ID)
			must(t, err)
			found := false
			for _, l := range list {
				if l.ID == grant.ID {
					found = l.Resource == tc.want
				}
			}
			if !found {
				t.Fatalf("listed grants %+v", list)
			}
		})
	}
}

func TestOAuthClients(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	at := time.Now().UTC().Truncate(time.Microsecond)

	c := &store.OAuthClient{ID: "bdc_a", Name: "Claude Code", RedirectURIs: []string{"http://localhost:5555/callback"}, CreatedIP: "203.0.113.9", CreatedAt: at}
	must(t, sys.CreateOAuthClient(ctx, c, 2))
	if err := sys.CreateOAuthClient(ctx, &store.OAuthClient{ID: "bdc_x"}, 2); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("client without redirect: %v", err)
	}
	if err := sys.CreateOAuthClient(ctx, &store.OAuthClient{ID: "bdc_a", RedirectURIs: []string{"https://a"}}, 2); err == nil {
		t.Fatal("duplicate id accepted")
	}
	got, err := sys.OAuthClient(ctx, "bdc_a")
	must(t, err)
	if got.Name != "Claude Code" || len(got.RedirectURIs) != 1 || got.RedirectURIs[0] != "http://localhost:5555/callback" || !got.CreatedAt.Equal(at) || !got.LastUsedAt.IsZero() {
		t.Fatalf("client %+v", got)
	}
	if _, err := sys.OAuthClient(ctx, "bdc_none"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown client: %v", err)
	}

	must(t, sys.CreateOAuthClient(ctx, &store.OAuthClient{ID: "bdc_b", RedirectURIs: []string{"https://b.example/cb"}, CreatedAt: at}, 2))
	if err := sys.CreateOAuthClient(ctx, &store.OAuthClient{ID: "bdc_c", RedirectURIs: []string{"https://c.example/cb"}}, 2); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("over the cap: %v", err)
	}

	// bdc_a is used recently, bdc_b never: only bdc_b is old enough to go.
	must(t, sys.TouchOAuthClient(ctx, "bdc_a", at.Add(40*24*time.Hour)))
	if err := sys.TouchOAuthClient(ctx, "bdc_none", at); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("touch unknown: %v", err)
	}
	n, err := sys.PurgeOAuthClients(ctx, at.Add(31*24*time.Hour))
	must(t, err)
	if n != 1 {
		t.Fatalf("purged %d", n)
	}
	if _, err := sys.OAuthClient(ctx, "bdc_b"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("bdc_b after purge: %v", err)
	}
	if _, err := sys.OAuthClient(ctx, "bdc_a"); err != nil {
		t.Fatalf("bdc_a after purge: %v", err)
	}
}
