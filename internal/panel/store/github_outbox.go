package store

import (
	"context"
	"time"
)

// GitHubTask is a coalesced notification. Payload contains routing data, never credentials.
// Version changes on enqueue; Claim changes on every lease, including retry of a version.
type GitHubTask struct {
	OrgID, Key, Kind, TargetID, Payload string
	Version                             int64
	Claim                               string
	LeaseUntil, NextAttempt             time.Time
	Attempts                            int
}

// GitHubDeployment binds a Berth deployment to its GitHub deployment. GitHubID -1
// records a creation intent; only reconciliation may resolve an interrupted create.
type GitHubDeployment struct {
	DeploymentID                     string
	InstallationID, RepoID, GitHubID int64
	Repo                             string
}

type GitHubOutboxStore interface {
	EnqueueGitHubTask(context.Context, *GitHubTask) error
	ClaimGitHubTask(ctx context.Context, key, claim string, now, until time.Time) (*GitHubTask, error)
	// Finish deletes only the claimed version on success. A newer version is released
	// immediately; failed attempts are retained for retry. An obsolete claim is a no-op.
	FinishGitHubTask(ctx context.Context, key, claim string, version int64, retryAt time.Time) error
	// Postpone is Finish for a claim that was no attempt, because nobody could be told: it does
	// not count in Attempts.
	PostponeGitHubTask(ctx context.Context, key, claim string, version int64, until time.Time) error
	GitHubDeployment(ctx context.Context, deploymentID string) (*GitHubDeployment, error)
	PutGitHubDeployment(context.Context, *GitHubDeployment) error
}

type GitHubOutboxSystemStore interface {
	// DueGitHubTasks returns org/key pairs only, each organization's first due task; workers
	// claim through Org(orgID).
	DueGitHubTasks(ctx context.Context, now time.Time, limit int) ([][2]string, error)
}
