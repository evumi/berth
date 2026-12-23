// Package gitprovider holds the provider-neutral types the preview pipeline and the GitLab and
// Gitea clients share: webhook events, repositories, commit statuses, and the small client
// interface one connection (an instance URL plus an access token) is used through.
package gitprovider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
)

// PushEvent is a push to a branch of a connected repository.
type PushEvent struct {
	// ConnectionID is the GitLab or Gitea connection the event came through; empty: GitHub.
	ConnectionID   string
	InstallationID int64 // GitHub only
	RepoID         int64
	RepoFullName   string
	DefaultBranch  string
	Branch         string
	SHA            string
	Message        string
	// PushedAt is when the provider recorded the push (zero when the payload does not say).
	// Signed bodies can be replayed, so a push older than the latest one processed for the
	// branch is ignored.
	PushedAt time.Time
}

func (e PushEvent) Repo() core.RepoRef { return core.RepoRef{Connection: e.ConnectionID, ID: e.RepoID} }

// Pull request actions, in GitHub's vocabulary (GitLab and Gitea events are mapped onto them).
const (
	ActionOpened      = "opened"
	ActionReopened    = "reopened"
	ActionSynchronize = "synchronize" // new commits
	ActionClosed      = "closed"      // closed or merged
)

// PullRequestEvent is an opened/reopened/synchronize/closed pull request (a merge request on
// GitLab).
type PullRequestEvent struct {
	Action         string
	ConnectionID   string // empty: GitHub
	InstallationID int64  // GitHub only
	RepoID         int64  // base (target) repository
	RepoFullName   string
	Number         int // GitHub and Gitea pull request number; GitLab merge request iid
	Title          string
	HeadSHA        string
	HeadRef        string
	HeadRepoID     int64 // 0 when the head repository was deleted
	Merged         bool
	// UpdatedAt is when the pull request last changed, by the provider's clock. It orders the
	// events of one pull request; zero: the provider did not say.
	UpdatedAt time.Time
}

func (e PullRequestEvent) Repo() core.RepoRef {
	return core.RepoRef{Connection: e.ConnectionID, ID: e.RepoID}
}

// FromFork reports whether the head lives in another repository than the base. A deleted head
// repository counts as a fork: its code cannot be attributed to the base repository.
func (e PullRequestEvent) FromFork() bool { return e.HeadRepoID != e.RepoID }

// EventHandler acts on webhook events for the org that owns the connection or installation.
// orgID always comes from the panel's own tables, never from the payload.
type EventHandler interface {
	Push(ctx context.Context, orgID string, ev PushEvent) error
	PullRequest(ctx context.Context, orgID string, ev PullRequestEvent) error
}

// Delivery is one verified webhook delivery. At most one of Push and PullRequest is set;
// neither for events Berth ignores (pings, tag pushes, comments).
type Delivery struct {
	// ID identifies the delivery for replay protection; retries of one event carry the same.
	ID          string
	Event       string // the provider's event name, for logs
	Push        *PushEvent
	PullRequest *PullRequestEvent
}

var (
	// ErrBadSignature: the webhook signature or token does not match the connection's secret.
	ErrBadSignature = errors.New("invalid webhook signature")
	// ErrUnauthorized: the instance refused the token (revoked, expired, or wrong).
	ErrUnauthorized = errors.New("the Git instance refused the access token")
	// ErrForbidden: the token is valid but lacks a permission the call needs.
	ErrForbidden = errors.New("the access token lacks a permission this needs")
)

// MaxPayload caps a webhook body.
const MaxPayload = 25 << 20

// Repo is a repository the connection's token can reach.
type Repo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"` // owner/name (GitLab: the full namespace path)
	CloneURL      string `json:"clone_url"` // https
	WebURL        string `json:"web_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	// CanAdmin: the token may create webhooks on it (GitLab Maintainer, Gitea admin).
	CanAdmin bool `json:"can_admin"`
}

// TokenInfo is what the instance says about the token.
type TokenInfo struct {
	Account   string    // login the token acts as
	ExpiresAt time.Time // zero: never, or unknown
	// Missing lists permissions Berth needs that the token lacks, in the provider's words
	// (e.g. GitLab scope "api"). Empty when complete or when the instance does not say.
	Missing []string
}

// CommitStatus is a status on a commit. State is pending, success, failure or error; clients
// map it to the provider's own states.
type CommitStatus struct {
	State       string
	Description string
	Context     string // e.g. berth/web/production
	TargetURL   string
}

// Client is one connection: an instance URL and a token. Every method does I/O against the
// instance; 404s are core.ErrNotFound, 401 ErrUnauthorized, 403 ErrForbidden.
type Client interface {
	// Validate checks the token and reports who it acts as and what it lacks.
	Validate(ctx context.Context) (*TokenInfo, error)
	// Repos lists repositories the token is a member of (first 1000 at most).
	Repos(ctx context.Context) ([]Repo, error)
	Repo(ctx context.Context, id int64) (*Repo, error)
	// BranchHead returns the head commit SHA of a branch.
	BranchHead(ctx context.Context, repo *Repo, branch string) (string, error)
	// CreateHook installs a webhook for push and pull/merge request events sending to url
	// with secret, and returns its id.
	CreateHook(ctx context.Context, repo *Repo, url, secret string) (int64, error)
	// DeleteHook removes it; a hook that is already gone is not an error.
	DeleteHook(ctx context.Context, repo *Repo, hookID int64) error
	SetStatus(ctx context.Context, repo *Repo, sha string, st CommitStatus) error
	// UpsertComment edits comment commentID on pull/merge request number, or creates one when
	// commentID is 0 or the comment is gone, and returns the comment's id.
	UpsertComment(ctx context.Context, repo *Repo, number int, commentID int64, body string) (int64, error)
	// PullRequest reads a pull/merge request as the instance reports it: webhook events are
	// checked against it, since the payload's fork and head fields are only as trustworthy as
	// whoever knows the hook secret.
	PullRequest(ctx context.Context, repo *Repo, number int) (*PullRequestInfo, error)
	// PullHeadRef is the ref on the base repository that holds a pull request's head
	// (refs/merge-requests/<iid>/head, refs/pull/<n>/head): fork heads are fetched from it.
	PullHeadRef(number int) string
}

// WebhookParser verifies and parses one provider's webhook deliveries. secret is the
// connection's webhook secret; connectionID is stamped on the events.
type WebhookParser func(h http.Header, body []byte, secret, connectionID string) (*Delivery, error)

// DeployToken is a short-lived, read-only credential for one repository (GitLab project deploy
// tokens). It authenticates with its own username.
type DeployToken struct {
	ID       int64
	Username string
	Token    string
}

// DeployTokenIssuer is implemented by clients whose provider can mint a read-only credential
// for one repository, so a build never receives the connection's own long-lived token.
type DeployTokenIssuer interface {
	CreateDeployToken(ctx context.Context, repo *Repo, name string, expiresAt time.Time) (*DeployToken, error)
	// RevokeDeployToken deletes it; one that is already gone is not an error.
	RevokeDeployToken(ctx context.Context, repo *Repo, id int64) error
}

// PullRequestInfo is a pull or merge request as the instance reports it.
type PullRequestInfo struct {
	HeadSHA    string
	HeadRef    string
	HeadRepoID int64 // 0: the head repository was deleted
	BaseRepoID int64
	Open       bool
	Merged     bool
	UpdatedAt  time.Time
}
