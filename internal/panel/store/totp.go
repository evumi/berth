package store

import (
	"context"
	"time"
)

// TOTP is a user's authenticator-app enrollment. Secret is the shared secret sealed with the
// panel master key (internal/panel/secrets); nothing here is plaintext. An enrollment that is
// not Enabled has not been confirmed with a code and takes no part in sign-in.
type TOTP struct {
	UserID    string
	Secret    []byte
	Nonce     []byte
	Enabled   bool
	LastStep  int64
	CreatedAt time.Time
	EnabledAt time.Time
}

// TOTPSystemStore holds two-factor state (system tables: users are not tenant data).
type TOTPSystemStore interface {
	// TOTP returns the user's enrollment, or core.ErrNotFound when there is none.
	TOTP(ctx context.Context, userID string) (*TOTP, error)
	// BeginTOTP stores an unconfirmed enrollment, replacing an earlier unconfirmed one.
	// core.ErrConflict when the user already has two-factor enabled.
	BeginTOTP(ctx context.Context, t *TOTP) error
	// EnableTOTP confirms the pending enrollment: it records step as used and replaces the
	// recovery codes with hashes, in one transaction. core.ErrNotFound without a pending
	// enrollment, core.ErrConflict when it is enabled already.
	EnableTOTP(ctx context.Context, userID string, step int64, recoveryHashes [][]byte, at time.Time) error
	// DisableTOTP removes the enrollment and every recovery code; core.ErrNotFound when there
	// is none.
	DisableTOTP(ctx context.Context, userID string) error
	// AcceptTOTPStep records step as used if it is newer than the last accepted one (a single
	// compare-and-set, so two concurrent requests cannot both spend a code). core.ErrConflict
	// for a replayed or older step, core.ErrNotFound when two-factor is not enabled.
	AcceptTOTPStep(ctx context.Context, userID string, step int64) error
	// ReplaceRecoveryCodes drops every code of the user and stores hashes.
	ReplaceRecoveryCodes(ctx context.Context, userID string, hashes [][]byte) error
	// UseRecoveryCode spends one unused code; core.ErrNotFound when it does not exist or was
	// used.
	UseRecoveryCode(ctx context.Context, userID string, hash []byte, at time.Time) error
	// RecoveryCodesRemaining counts the unused codes.
	RecoveryCodesRemaining(ctx context.Context, userID string) (int, error)
	// TOTPEnabledUsers returns which of userIDs have two-factor enabled.
	TOTPEnabledUsers(ctx context.Context, userIDs []string) (map[string]bool, error)
}
