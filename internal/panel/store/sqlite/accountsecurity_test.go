package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestChangePasswordCASAndRevocation(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	u := &core.User{Email: "a@example.com", Name: "A", PasswordHash: "h1"}
	if err := sys.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Hour)
	for _, s := range []string{"keep", "other"} {
		if err := sys.CreateSession(ctx, []byte(s), u.ID, exp); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, old, new string
		revoke         bool
		err            error
		otherAlive     bool
	}{
		{"stale old hash", "nope", "h2", true, core.ErrConflict, true},
		{"keep others", "h1", "h2", false, nil, true},
		{"revoke others", "h2", "h3", true, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := sys.ChangePassword(ctx, u.ID, tc.old, tc.new, []byte("keep"), tc.revoke, time.Now())
			if !errors.Is(err, tc.err) && (err != nil || tc.err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			_, err = sys.SessionUser(ctx, []byte("other"), time.Now())
			if (err == nil) != tc.otherAlive {
				t.Fatalf("other session alive = %v", err == nil)
			}
			if _, err := sys.SessionUser(ctx, []byte("keep"), time.Now()); err != nil {
				t.Fatalf("current session lost: %v", err)
			}
		})
	}
}

func TestSessionAuthAt(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	u := &core.User{Email: "a@example.com", Name: "A", PasswordHash: "h"}
	_ = sys.CreateUser(ctx, u)
	_ = sys.CreateSession(ctx, []byte("s"), u.ID, time.Now().Add(time.Hour))
	at, err := sys.SessionAuthAt(ctx, []byte("s"))
	if err != nil || at.IsZero() {
		t.Fatalf("created session: %v %v", at, err)
	}
	later := time.Now().Add(time.Minute).UTC().Truncate(time.Microsecond)
	if err := sys.MarkSessionAuthenticated(ctx, []byte("s"), later); err != nil {
		t.Fatal(err)
	}
	if at, _ := sys.SessionAuthAt(ctx, []byte("s")); !at.Equal(later) {
		t.Fatalf("auth_at = %v, want %v", at, later)
	}
	if err := sys.MarkSessionAuthenticated(ctx, []byte("gone"), later); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
}

func TestAuthFlowsAreSingleUse(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	now := time.Now()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(sys.PutAuthFlow(ctx, &store.AuthFlow{IDHash: []byte("f1"), Kind: "sso", Data: []byte(`{}`), ExpiresAt: now.Add(time.Minute)}))
	must(sys.PutAuthFlow(ctx, &store.AuthFlow{IDHash: []byte("old"), Kind: "sso", Data: []byte(`{}`), ExpiresAt: now.Add(-time.Second)}))
	cases := []struct {
		name, kind, id string
		ok             bool
	}{
		{"wrong kind", "passkey_login", "f1", false},
		{"expired", "sso", "old", false},
		{"first use", "sso", "f1", true},
		{"second use", "sso", "f1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sys.ConsumeAuthFlow(ctx, tc.kind, []byte(tc.id), now)
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, core.ErrNotFound)) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestSSOIdentityUniqueness(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	a := &core.User{Email: "a@example.com", Name: "A", PasswordHash: "h"}
	b := &core.User{Email: "b@example.com", Name: "B", PasswordHash: "h"}
	_ = sys.CreateUser(ctx, a)
	_ = sys.CreateUser(ctx, b)
	id := func(n, user, provider, issuer, sub string) *store.SSOIdentity {
		return &store.SSOIdentity{ID: n, UserID: user, Provider: provider, Issuer: issuer, Subject: sub}
	}
	if err := sys.CreateSSOIdentity(ctx, id("s1", a.ID, "oidc", "https://idp", "x")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		i    *store.SSOIdentity
		err  error
	}{
		{"same subject other user", id("s2", b.ID, "oidc", "https://idp", "x"), core.ErrConflict},
		{"second identity same provider", id("s3", a.ID, "oidc", "https://idp", "y"), core.ErrConflict},
		{"same subject other issuer", id("s4", b.ID, "oidc", "https://other", "x"), nil},
		{"unknown provider", id("s5", b.ID, "github", "https://idp", "z"), core.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := sys.CreateSSOIdentity(ctx, tc.i)
			if tc.err == nil && err != nil || tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
		})
	}
	got, err := sys.SSOIdentityBySubject(ctx, "oidc", "https://idp", "x")
	if err != nil || got.UserID != a.ID {
		t.Fatalf("lookup = %+v %v", got, err)
	}
	if err := sys.DeleteSSOIdentity(ctx, b.ID, "google"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
}

func TestPasskeysPerUser(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	a := &core.User{Email: "a@example.com", Name: "A", PasswordHash: "h"}
	b := &core.User{Email: "b@example.com", Name: "B", PasswordHash: "h"}
	_ = sys.CreateUser(ctx, a)
	_ = sys.CreateUser(ctx, b)
	h1, err := sys.WebAuthnHandle(ctx, a.ID, []byte("handle-a"))
	if err != nil {
		t.Fatal(err)
	}
	// A second call keeps the first handle.
	if h2, _ := sys.WebAuthnHandle(ctx, a.ID, []byte("other")); string(h2) != string(h1) {
		t.Fatalf("handle changed: %q", h2)
	}
	if u, err := sys.UserByWebAuthnHandle(ctx, h1); err != nil || u.ID != a.ID {
		t.Fatalf("handle lookup: %v", err)
	}
	p := &store.Passkey{ID: "pky_1", UserID: a.ID, CredentialID: []byte("cred"), Name: "Key", RPID: "localhost", Credential: []byte(`{}`),
		Transports: []string{"internal", "usb"}, BackupEligible: true}
	if err := sys.CreatePasskey(ctx, p); err != nil {
		t.Fatal(err)
	}
	dup := *p
	dup.ID, dup.UserID = "pky_2", b.ID
	if err := sys.CreatePasskey(ctx, &dup); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("credential id reused: %v", err)
	}
	if err := sys.RenamePasskey(ctx, b.ID, "pky_1", "Mine"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("rename by other user: %v", err)
	}
	if err := sys.DeletePasskey(ctx, b.ID, "pky_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("delete by other user: %v", err)
	}
	p.SignCount, p.BackupState, p.LastUsedAt = 7, true, time.Now()
	if err := sys.UpdatePasskeyUse(ctx, p); err != nil {
		t.Fatal(err)
	}
	keys, err := sys.Passkeys(ctx, a.ID)
	if err != nil || len(keys) != 1 || keys[0].SignCount != 7 || !keys[0].BackupState || len(keys[0].Transports) != 2 || keys[0].LastUsedAt.IsZero() {
		t.Fatalf("passkeys = %+v %v", keys, err)
	}
	if keys, _ := sys.Passkeys(ctx, b.ID); len(keys) != 0 {
		t.Fatal("other user sees passkeys")
	}
}

// A reset is account recovery: passkeys, the WebAuthn handle, SSO bindings and pending
// sign-in flows of the user go with the old password; other users keep theirs.
func TestResetPasswordRemovesPasskeysAndSSO(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	var users [2]*core.User
	for i, email := range []string{"a@example.com", "b@example.com"} {
		u := &core.User{Email: email, Name: email, PasswordHash: "h"}
		must(t, sys.CreateUser(ctx, u))
		users[i] = u
		_, err := sys.WebAuthnHandle(ctx, u.ID, []byte("handle-"+email))
		must(t, err)
		must(t, sys.CreatePasskey(ctx, &store.Passkey{ID: "pk-" + email, UserID: u.ID, CredentialID: []byte("cred-" + email), Name: "k", RPID: "localhost", Credential: []byte("{}")}))
		must(t, sys.CreateSSOIdentity(ctx, &store.SSOIdentity{ID: "sid-" + email, UserID: u.ID, Provider: "oidc", Issuer: "https://idp.example.com", Subject: "sub-" + email}))
		must(t, sys.PutAuthFlow(ctx, &store.AuthFlow{IDHash: []byte("flow-" + email), Kind: "sso", UserID: u.ID, Data: []byte("{}"), ExpiresAt: time.Now().Add(time.Hour)}))
	}
	must(t, sys.PutPasswordReset(ctx, users[0].ID, []byte("reset"), time.Now().Add(time.Hour)))
	id, err := sys.ResetPassword(ctx, []byte("reset"), "new", time.Now())
	if err != nil || id != users[0].ID {
		t.Fatalf("reset = %q, %v", id, err)
	}
	for i, u := range users {
		alive := i == 1
		keys, _ := sys.Passkeys(ctx, u.ID)
		idents, _ := sys.SSOIdentities(ctx, u.ID)
		_, herr := sys.UserByWebAuthnHandle(ctx, []byte("handle-"+u.Email))
		_, ferr := sys.ConsumeAuthFlow(ctx, "sso", []byte("flow-"+u.Email), time.Now())
		if (len(keys) == 1) != alive || (len(idents) == 1) != alive || (herr == nil) != alive || (ferr == nil) != alive {
			t.Fatalf("%s: passkeys %d, identities %d, handle %v, flow %v; want kept = %v", u.Email, len(keys), len(idents), herr, ferr, alive)
		}
	}
	if _, err := sys.SSOIdentityBySubject(ctx, "oidc", "https://idp.example.com", "sub-a@example.com"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("binding still resolves: %v", err)
	}
}

func TestHasPendingInvitation(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	g := buildGraph(t, db, "acme", 1)
	os, now := db.Org(g.org.ID), time.Now()
	for _, i := range []*core.Invitation{
		{ID: "inv_pending", Email: "pending@example.com", Role: core.RoleMember, TokenHash: []byte("t1"), ExpiresAt: now.Add(time.Hour)},
		{ID: "inv_expired", Email: "expired@example.com", Role: core.RoleMember, TokenHash: []byte("t2"), ExpiresAt: now.Add(-time.Hour)},
		{ID: "inv_accepted", Email: "accepted@example.com", Role: core.RoleMember, TokenHash: []byte("t3"), ExpiresAt: now.Add(time.Hour)},
	} {
		i.CreatedAt = now
		must(t, os.CreateInvitation(ctx, i))
	}
	must(t, os.FinishInvitation(ctx, "inv_accepted", "accepted"))
	for email, want := range map[string]bool{"pending@example.com": true, " Pending@Example.com": true, "expired@example.com": false,
		"accepted@example.com": false, "nobody@example.com": false} {
		if got, err := db.System().HasPendingInvitation(ctx, email, now); err != nil || got != want {
			t.Errorf("%q: %v, %v; want %v", email, got, err, want)
		}
	}
}
