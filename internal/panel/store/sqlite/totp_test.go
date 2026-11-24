package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func totpUser(t *testing.T, db *DB, email string) *core.User {
	t.Helper()
	u := &core.User{Email: email, Name: email, PasswordHash: "h"}
	if err := db.System().CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func pending(u *core.User, secret string) *store.TOTP {
	return &store.TOTP{UserID: u.ID, Secret: []byte(secret), Nonce: []byte("nonce-nonce"), CreatedAt: time.Now()}
}

func TestTOTPEnrollmentLifecycle(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	u := totpUser(t, db, "a@example.com")

	if _, err := sys.TOTP(ctx, u.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("fresh user: %v", err)
	}
	// A pending enrollment is replaced by the next start, and is not enabled.
	must(t, sys.BeginTOTP(ctx, pending(u, "one")))
	must(t, sys.BeginTOTP(ctx, pending(u, "two")))
	got, err := sys.TOTP(ctx, u.ID)
	must(t, err)
	if string(got.Secret) != "two" || got.Enabled || got.LastStep != 0 {
		t.Fatalf("pending = %+v", got)
	}
	if m, _ := sys.TOTPEnabledUsers(ctx, []string{u.ID}); m[u.ID] {
		t.Fatal("a pending enrollment counts as enabled")
	}
	// Enabling stores the step and the recovery codes.
	must(t, sys.EnableTOTP(ctx, u.ID, 42, [][]byte{[]byte("h1"), []byte("h2"), []byte("h3")}, time.Now()))
	got, err = sys.TOTP(ctx, u.ID)
	must(t, err)
	if !got.Enabled || got.LastStep != 42 || got.EnabledAt.IsZero() {
		t.Fatalf("enabled = %+v", got)
	}
	if n, _ := sys.RecoveryCodesRemaining(ctx, u.ID); n != 3 {
		t.Fatalf("remaining = %d", n)
	}
	if m, _ := sys.TOTPEnabledUsers(ctx, []string{u.ID, "usr_none"}); !m[u.ID] || m["usr_none"] || len(m) != 1 {
		t.Fatalf("enabled users = %v", m)
	}
	// Neither a restart of enrollment nor a second enable may touch an enabled one.
	if err := sys.BeginTOTP(ctx, pending(u, "three")); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("begin while enabled: %v", err)
	}
	if err := sys.EnableTOTP(ctx, u.ID, 43, nil, time.Now()); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("enable twice: %v", err)
	}
	got, _ = sys.TOTP(ctx, u.ID)
	if string(got.Secret) != "two" {
		t.Fatal("the secret of an enabled enrollment changed")
	}
	// Disabling removes the enrollment and every code.
	must(t, sys.DisableTOTP(ctx, u.ID))
	if _, err := sys.TOTP(ctx, u.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after disable: %v", err)
	}
	if n, _ := sys.RecoveryCodesRemaining(ctx, u.ID); n != 0 {
		t.Fatalf("codes survive disable: %d", n)
	}
	if err := sys.DisableTOTP(ctx, u.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("disable twice: %v", err)
	}
	if err := sys.EnableTOTP(ctx, u.ID, 1, nil, time.Now()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("enable without pending: %v", err)
	}
}

func TestAcceptTOTPStep(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	u := totpUser(t, db, "a@example.com")
	if err := sys.AcceptTOTPStep(ctx, u.ID, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("no enrollment: %v", err)
	}
	must(t, sys.BeginTOTP(ctx, pending(u, "s")))
	if err := sys.AcceptTOTPStep(ctx, u.ID, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("pending enrollment: %v", err)
	}
	must(t, sys.EnableTOTP(ctx, u.ID, 10, nil, time.Now()))
	for _, tc := range []struct {
		step int64
		err  error
	}{
		{10, core.ErrConflict}, // the step that enabled it
		{9, core.ErrConflict},
		{11, nil},
		{11, core.ErrConflict}, // replay
		{12, nil},
	} {
		if err := sys.AcceptTOTPStep(ctx, u.ID, tc.step); !errors.Is(err, tc.err) || (tc.err == nil && err != nil) {
			t.Errorf("step %d: %v, want %v", tc.step, err, tc.err)
		}
	}
}

func TestRecoveryCodes(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	a, b := totpUser(t, db, "a@example.com"), totpUser(t, db, "b@example.com")
	for _, u := range []*core.User{a, b} {
		must(t, sys.BeginTOTP(ctx, pending(u, "s")))
		must(t, sys.EnableTOTP(ctx, u.ID, 1, [][]byte{[]byte("same"), []byte("only-" + u.ID)}, time.Now()))
	}
	// The same hash may exist for two users; spending one leaves the other's.
	must(t, sys.UseRecoveryCode(ctx, a.ID, []byte("same"), time.Now()))
	if err := sys.UseRecoveryCode(ctx, a.ID, []byte("same"), time.Now()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("reuse: %v", err)
	}
	if err := sys.UseRecoveryCode(ctx, a.ID, []byte("only-"+b.ID), time.Now()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another user's code: %v", err)
	}
	if err := sys.UseRecoveryCode(ctx, a.ID, []byte("unknown"), time.Now()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if n, _ := sys.RecoveryCodesRemaining(ctx, a.ID); n != 1 {
		t.Fatalf("a remaining = %d", n)
	}
	if n, _ := sys.RecoveryCodesRemaining(ctx, b.ID); n != 2 {
		t.Fatalf("b remaining = %d", n)
	}
	// Regenerating replaces a's codes (the spent one too) and leaves b's alone.
	must(t, sys.ReplaceRecoveryCodes(ctx, a.ID, [][]byte{[]byte("n1"), []byte("n2")}))
	if err := sys.UseRecoveryCode(ctx, a.ID, []byte("same"), time.Now()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("old code still works: %v", err)
	}
	must(t, sys.UseRecoveryCode(ctx, a.ID, []byte("n1"), time.Now()))
	if n, _ := sys.RecoveryCodesRemaining(ctx, b.ID); n != 2 {
		t.Fatalf("b remaining after a's change = %d", n)
	}
}

// Two-factor state belongs to its user: acting on one never reaches another, and deleting the
// user takes the state along.
func TestTOTPUserIsolation(t *testing.T) {
	db, ctx := openTest(t), context.Background()
	sys := db.System()
	a, b := totpUser(t, db, "a@example.com"), totpUser(t, db, "b@example.com")
	must(t, sys.BeginTOTP(ctx, pending(a, "secret-a")))
	must(t, sys.EnableTOTP(ctx, a.ID, 7, [][]byte{[]byte("ha")}, time.Now()))
	if _, err := sys.TOTP(ctx, b.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("b sees a's enrollment: %v", err)
	}
	if err := sys.DisableTOTP(ctx, b.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("b disabling: %v", err)
	}
	if err := sys.AcceptTOTPStep(ctx, b.ID, 99); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("b accepting a step: %v", err)
	}
	if got, err := sys.TOTP(ctx, a.ID); err != nil || !got.Enabled || got.LastStep != 7 {
		t.Fatalf("a changed: %+v %v", got, err)
	}
	if _, err := db.q.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	for _, tbl := range []string{"user_totp", "user_recovery_codes"} {
		must(t, db.q.QueryRowContext(ctx, `SELECT count(*) FROM `+tbl+` WHERE user_id = ?`, a.ID).Scan(&n))
		if n != 0 {
			t.Errorf("%s keeps rows of a deleted user", tbl)
		}
	}
}
