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
