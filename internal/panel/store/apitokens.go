package store

import (
	"context"
	"time"
)

// APIToken is a project API token (docs/API.md "API tokens"): a bearer secret for the panel's
// Cloudflare-compatible queue API, scoped to one environment of one project and a set of
// permissions. Only the SHA-256 of the secret is stored.
type APIToken struct {
	ID            string
	OrgID         string
	ProjectID     string
	EnvironmentID string
	Name          string
	Permissions   []string // queues:send, queues:consume
	Prefix        string   // the secret's first characters, to recognize it
	Hash          []byte   // SHA-256 of the secret
	CreatedBy     string
	CreatedAt     time.Time
	ExpiresAt     time.Time // zero: never
	LastUsedAt    time.Time // zero: never used
	RevokedAt     time.Time // zero: active
}

// Usable reports whether t authenticates at now.
func (t *APIToken) Usable(now time.Time) bool {
	return t.RevokedAt.IsZero() && (t.ExpiresAt.IsZero() || now.Before(t.ExpiresAt))
}

// APITokenStore is the org-scoped part (embedded in OrgStore).
type APITokenStore interface {
	// CreateAPIToken inserts t for an environment of t.ProjectID (core.ErrNotFound for an
	// environment that is not the project's or is deleted); core.ErrQuotaExceeded when the
	// project has max tokens that are not revoked (max > 0).
	CreateAPIToken(ctx context.Context, t *APIToken, max int) error
	// APITokens lists the project's tokens that are not revoked, newest first.
	APITokens(ctx context.Context, projectID string) ([]APIToken, error)
	APIToken(ctx context.Context, id string) (*APIToken, error)
	// RevokeAPIToken sets revoked_at once; revoking a revoked token changes nothing.
	RevokeAPIToken(ctx context.Context, id string, at time.Time) error
	// TouchAPIToken sets last_used_at.
	TouchAPIToken(ctx context.Context, id string, at time.Time) error
}

// APITokenSystemStore is the unscoped lookup a request without a session needs (embedded in
// SystemStore); callers reload everything else through Org(t.OrgID).
type APITokenSystemStore interface {
	// APITokenByHash finds a token by the SHA-256 of its secret, revoked or not
	// (core.ErrNotFound).
	APITokenByHash(ctx context.Context, hash []byte) (*APIToken, error)
}
