package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// GitConnectionStore holds an org's GitLab and Gitea connections and the repository webhooks
// Berth created through them.
type GitConnectionStore interface {
	CreateGitConnection(ctx context.Context, c *core.GitConnection) error
	GitConnection(ctx context.Context, id string) (*core.GitConnection, error)
	GitConnections(ctx context.Context) ([]core.GitConnection, error)
	// UpdateGitConnection rewrites name, account, token (cipher, last4, expiry), status and
	// problem. Provider, base URL and webhook secret never change.
	UpdateGitConnection(ctx context.Context, c *core.GitConnection) error
	// SetGitConnectionName renames a connection and changes nothing else.
	SetGitConnectionName(ctx context.Context, id, name string) error
	// SetGitConnectionStatus records the outcome of an API call (status, problem) without
	// touching the token, so it never undoes a rotation that happened meanwhile.
	SetGitConnectionStatus(ctx context.Context, id, status, problem string) error
	// SetGitConnectionTokenInfo records the account and expiry the instance reports for the
	// stored token (the owner may have extended it there) without touching the token. A zero
	// expiresAt means the token does not expire.
	SetGitConnectionTokenInfo(ctx context.Context, id, account string, expiresAt time.Time) error
	// SetGitConnectionReminder records the last expiry reminder sent for the token: 0 none,
	// 14 or 3 (days before expiry) or -1 (expired).
	SetGitConnectionReminder(ctx context.Context, id string, stage int) error
	// DeleteGitConnection removes the connection and its hook rows. Services that used it keep
	// their repository URL with the connection cleared (they clone anonymously).
	DeleteGitConnection(ctx context.Context, id string) error

	// PutGitRepoHook records (or replaces) the webhook on a repository of a connection.
	PutGitRepoHook(ctx context.Context, h *core.GitRepoHook) error
	// GitRepoHook is core.ErrNotFound when Berth has no webhook on the repository.
	GitRepoHook(ctx context.Context, connectionID string, repoID int64) (*core.GitRepoHook, error)
	GitRepoHooks(ctx context.Context, connectionID string) ([]core.GitRepoHook, error)
	DeleteGitRepoHook(ctx context.Context, connectionID string, repoID int64) error
	// ServicesByConnection lists the services connected through a connection (services
	// keep their own Source; this is the connection's usage).
	ServicesByConnection(ctx context.Context, connectionID string) ([]core.Service, error)
}

// SystemSettingTrustedGitHosts is the key of the platform's trusted Git hosts: a JSON array of
// lowercase host[:port] names that GitLab and Gitea connections may reach although they
// resolve to private addresses. Only platform admins change it.
const SystemSettingTrustedGitHosts = "git.trusted_hosts"
