package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Passkey is a stored WebAuthn credential. Credential is the library's credential record
// (JSON: public key, flags, authenticator data); the other fields are what the account page
// lists and what login updates. Nothing here is secret.
type Passkey struct {
	ID             string
	UserID         string
	CredentialID   []byte
	Name           string
	RPID           string
	Credential     []byte
	SignCount      uint32
	Transports     []string
	BackupEligible bool
	BackupState    bool
	CreatedAt      time.Time
	LastUsedAt     time.Time
}

// SSOIdentity binds an external OpenID Connect subject to a user. The key is (Provider, Issuer,
// Subject); Email is the address the provider reported at binding time, for display only.
type SSOIdentity struct {
	ID         string
	UserID     string
	Provider   string
	Issuer     string
	Subject    string
	Email      string
	CreatedAt  time.Time
	LastUsedAt time.Time
}

// AuthFlow is short-lived server-side state of a sign-in ceremony (OIDC state, a WebAuthn
// challenge). Only the SHA-256 of its public id is stored; a flow is consumed exactly once.
type AuthFlow struct {
	IDHash      []byte
	Kind        string
	UserID      string
	SessionHash []byte
	// BindingHash ties an OIDC flow to the browser that started it (a cookie), so a callback
	// URL replayed in another browser does nothing.
	BindingHash []byte
	Data        []byte
	ExpiresAt   time.Time
}

// AccountSecuritySystemStore holds account credentials beyond the password (system tables:
// users are not tenant data).
type AccountSecuritySystemStore interface {
	// UpdateUserEmail changes the sign-in email; core.ErrConflict when another user has it.
	UpdateUserEmail(ctx context.Context, userID, email string) error
	// HasPendingInvitation reports whether any organization has an unexpired pending
	// invitation for email (case-insensitive).
	HasPendingInvitation(ctx context.Context, email string, at time.Time) (bool, error)
	// UpdateUserName changes the display name.
	UpdateUserName(ctx context.Context, userID, name string) error
	// ChangePassword replaces the password hash only while it still equals oldHash (a reset or
	// another change in between is core.ErrConflict). With revokeOthers it deletes every other
	// session of the user and revokes their CLI grants; keepSession stays signed in.
	ChangePassword(ctx context.Context, userID, oldHash, newHash string, keepSession []byte, revokeOthers bool, at time.Time) error
	// SessionAuthAt is when the session last proved the user's identity (sign-in or step-up).
	SessionAuthAt(ctx context.Context, tokenHash []byte) (time.Time, error)
	MarkSessionAuthenticated(ctx context.Context, tokenHash []byte, at time.Time) error

	// WebAuthnHandle returns the user's WebAuthn user handle, storing candidate when the user
	// has none yet.
	WebAuthnHandle(ctx context.Context, userID string, candidate []byte) ([]byte, error)
	UserByWebAuthnHandle(ctx context.Context, handle []byte) (*core.User, error)
	Passkeys(ctx context.Context, userID string) ([]Passkey, error)
	CreatePasskey(ctx context.Context, p *Passkey) error
	RenamePasskey(ctx context.Context, userID, id, name string) error
	DeletePasskey(ctx context.Context, userID, id string) error
	// UpdatePasskeyUse records a successful assertion (counter, flags, credential record).
	UpdatePasskeyUse(ctx context.Context, p *Passkey) error

	SSOIdentities(ctx context.Context, userID string) ([]SSOIdentity, error)
	SSOIdentityBySubject(ctx context.Context, provider, issuer, subject string) (*SSOIdentity, error)
	// CreateSSOIdentity is core.ErrConflict when the subject is bound to anyone already or the
	// user already has an identity of that provider.
	CreateSSOIdentity(ctx context.Context, i *SSOIdentity) error
	DeleteSSOIdentity(ctx context.Context, userID, provider string) error
	TouchSSOIdentity(ctx context.Context, id string, at time.Time) error

	// PutAuthFlow stores a flow and drops expired ones.
	PutAuthFlow(ctx context.Context, f *AuthFlow) error
	// ConsumeAuthFlow deletes and returns the unexpired flow of that kind, else core.ErrNotFound.
	ConsumeAuthFlow(ctx context.Context, kind string, idHash []byte, now time.Time) (*AuthFlow, error)
}
