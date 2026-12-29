package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// TokenResourceMachine is the Bearer.Resource audience set on bmt_ machine tokens.
const TokenResourceMachine = "machine"

// TokenResourceSandbox is the Bearer.Resource audience set on bst_v1 per-sandbox scoped tokens.
const TokenResourceSandbox = "sandbox"

// MachineToken is an org- or project-scoped CI/CD bearer token (bmt_...).
// Only the SHA-256 of the secret and its last 4 characters are stored.
type MachineToken struct {
	ID         string
	OrgID      string
	ProjectID  string // empty: org-wide
	Name       string
	Role       core.Role // RoleViewer or RoleMember only; never RoleOwner
	Scopes     []string
	AllowCIDRs []string
	Hash       []byte
	Last4      string
	ExpiresAt  time.Time
	CreatedBy  string
	CreatedAt  time.Time
	LastUsedAt time.Time
	RevokedAt  time.Time
}

// Usable reports whether t authenticates at now.
func (t *MachineToken) Usable(now time.Time) bool {
	return t != nil && t.RevokedAt.IsZero() && !t.ExpiresAt.IsZero() && now.Before(t.ExpiresAt)
}

// DeployHook is a scoped webhook secret (bdh_...) that queues a production deployment of one service.
type DeployHook struct {
	ID               string
	OrgID            string
	ProjectID        string
	ServiceID        string
	EnvironmentID    string
	Name             string
	Mode             string // rebuild | redeploy | pull_image
	AllowRefOverride bool
	Hash             []byte
	Last4            string
	CreatedBy        string
	CreatedAt        time.Time
	LastTriggeredAt  time.Time
	TriggerCount     int64
}

// DeployTrust lets GitHub Actions jobs of one repository deploy one service to its production
// environment without a stored secret. A job proves itself with GitHub's OIDC token.
type DeployTrust struct {
	ID            string
	OrgID         string
	ProjectID     string
	ServiceID     string
	EnvironmentID string
	// RepositoryID is GitHub's numeric id, so a renamed or re-created repository cannot take
	// over the trust. RepositoryOwnerID is optional and also stops a transferred repository.
	RepositoryID      string
	RepositoryOwnerID string
	Repository        string // owner/name when the trust was made; display only
	// Ref ("refs/heads/main") and GitHubEnvironment: at least one is set, and all that are must match.
	Ref               string
	GitHubEnvironment string
	CreatedBy         string
	CreatedAt         time.Time
	LastUsedAt        time.Time
}

// DeployGrant is the short-lived bearer token (bdg_...) a job receives for a DeployTrust.
// It is deleted with its trust. Only the SHA-256 of the secret is stored.
type DeployGrant struct {
	ID        string
	OrgID     string
	TrustID   string
	Hash      []byte
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CIStore is the org-scoped store contract for machine tokens and deploy hooks (embedded in OrgStore).
type CIStore interface {
	CreateMachineToken(ctx context.Context, t *MachineToken, max int) error
	MachineTokens(ctx context.Context) ([]MachineToken, error)
	MachineToken(ctx context.Context, id string) (*MachineToken, error)
	RevokeMachineToken(ctx context.Context, id string, at time.Time) error
	TouchMachineToken(ctx context.Context, id string, at time.Time) error

	CreateDeployHook(ctx context.Context, h *DeployHook, max int) error
	DeployHooks(ctx context.Context, serviceID string) ([]DeployHook, error)
	DeployHook(ctx context.Context, id string) (*DeployHook, error)
	DeleteDeployHook(ctx context.Context, id string) error
	RecordDeployHookTrigger(ctx context.Context, id string, at time.Time) error

	CreateDeployTrust(ctx context.Context, t *DeployTrust, max int) error
	DeployTrusts(ctx context.Context, serviceID string) ([]DeployTrust, error)
	DeployTrust(ctx context.Context, id string) (*DeployTrust, error)
	DeleteDeployTrust(ctx context.Context, id string) error
	// CreateDeployGrant spends the GitHub token's jti and stores g in one transaction. A jti
	// that was used before is ErrConflict and creates nothing.
	CreateDeployGrant(ctx context.Context, g *DeployGrant, jti string, jtiExpires time.Time) error
}

// CISystemStore is the unscoped hash-lookup contract (embedded in SystemStore).
// Callers always reload tenant resources through Store.Org(row.OrgID).
type CISystemStore interface {
	MachineTokenByHash(ctx context.Context, hash []byte) (*MachineToken, error)
	DeployHookByHash(ctx context.Context, hash []byte) (*DeployHook, error)
	DeployGrantByHash(ctx context.Context, hash []byte) (*DeployGrant, error)
}
