package store

import (
	"context"
	"slices"
	"time"
)

// OAuthGrant is one user's consent for one OAuth client (internal/panel/oauth): the scopes and
// orgs the user picked on the consent page. Its tokens die with it.
type OAuthGrant struct {
	ID         string
	UserID     string
	ClientID   string
	DeviceName string
	// Resource is the RFC 8707 audience: "" for the CLI and the /api/v1 API, OAuthResourceMCP
	// for a grant that only the /mcp endpoint accepts.
	Resource string
	Scopes   []string
	OrgIDs   []string
	// HighRiskExpiresAt ends the grant's high-risk scopes; the others keep working. Zero: the
	// grant has none.
	HighRiskExpiresAt time.Time
	CreatedAt         time.Time
	LastUsedAt        time.Time
	RevokedAt         time.Time
}

// OAuthResourceMCP is the audience of grants made for remote MCP clients.
const OAuthResourceMCP = "mcp"

// HasOrg reports whether the grant covers orgID.
func (g *OAuthGrant) HasOrg(orgID string) bool { return slices.Contains(g.OrgIDs, orgID) }

// OAuthClient is a client that registered itself with dynamic client registration
// (RFC 7591). It is public: PKCE, no secret.
type OAuthClient struct {
	ID           string
	Name         string
	ClientURI    string
	RedirectURIs []string
	CreatedIP    string
	CreatedAt    time.Time
	LastUsedAt   time.Time
}

// OAuthTokenKind is "access" or "refresh".
type OAuthTokenKind string

const (
	OAuthAccess  OAuthTokenKind = "access"
	OAuthRefresh OAuthTokenKind = "refresh"
)

// OAuthToken is an access or refresh token of a grant. Only the SHA-256 of the secret is stored.
type OAuthToken struct {
	Hash      []byte
	GrantID   string
	Kind      OAuthTokenKind
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    time.Time // refresh tokens: when it was rotated
}

// OAuthSystemStore keeps grants and tokens. Grants belong to users, not orgs, so it is a system
// store; every lookup by id is also by user, so one user's grant is "not found" to another.
type OAuthSystemStore interface {
	CreateOAuthGrant(ctx context.Context, g *OAuthGrant) error
	// OAuthGrant loads a grant that is not revoked (core.ErrNotFound).
	OAuthGrant(ctx context.Context, id string) (*OAuthGrant, error)
	// OAuthGrants lists the user's grants that are not revoked, newest first.
	OAuthGrants(ctx context.Context, userID string) ([]OAuthGrant, error)
	// RevokeOAuthGrant revokes the user's grant and deletes its tokens (core.ErrNotFound for a
	// grant of another user or one already revoked).
	RevokeOAuthGrant(ctx context.Context, userID, id string, at time.Time) error
	// RevokeUserOAuthGrants revokes all of the user's grants (password reset).
	RevokeUserOAuthGrants(ctx context.Context, userID string, at time.Time) error
	TouchOAuthGrant(ctx context.Context, id string, at time.Time) error

	// CreateOAuthTokens inserts tokens of one live grant (core.ErrNotFound when it is revoked).
	CreateOAuthTokens(ctx context.Context, t ...*OAuthToken) error
	// OAuthToken finds an unexpired token by hash whose grant is not revoked (core.ErrNotFound).
	OAuthToken(ctx context.Context, hash []byte, now time.Time) (*OAuthToken, error)
	// RotateOAuthRefresh marks the refresh token used and inserts next in one transaction. A
	// refresh token that was already used is a replay: the whole grant is revoked and the
	// result is core.ErrConflict.
	RotateOAuthRefresh(ctx context.Context, old []byte, at time.Time, next ...*OAuthToken) error
	// DeleteOAuthToken deletes one token (RFC 7009 revocation of a single token).
	DeleteOAuthToken(ctx context.Context, hash []byte) error
	// PurgeOAuthTokens deletes tokens that expired before t and returns how many.
	PurgeOAuthTokens(ctx context.Context, before time.Time) (int64, error)

	// CreateOAuthClient registers a client (core.ErrQuotaExceeded once max clients exist).
	CreateOAuthClient(ctx context.Context, c *OAuthClient, max int) error
	// OAuthClient loads a registered client (core.ErrNotFound).
	OAuthClient(ctx context.Context, id string) (*OAuthClient, error)
	TouchOAuthClient(ctx context.Context, id string, at time.Time) error
	// PurgeOAuthClients deletes clients last used (or, never used, created) before t.
	PurgeOAuthClients(ctx context.Context, before time.Time) (int64, error)
}
