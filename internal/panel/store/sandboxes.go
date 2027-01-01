package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// SandboxFilter narrows org-scoped sandbox listings.
type SandboxFilter struct {
	Status         string
	NodeID         string
	ProjectID      string
	ExternalUserID string
	Limit          int
}

// SandboxUsageQuery selects org-scoped sandbox usage ledger aggregations or raw slices.
type SandboxUsageQuery struct {
	From           time.Time
	To             time.Time
	Granularity    string // "hour" | "day"
	GroupBy        string // "org" | "project" | "external_user" | "template" | "sandbox"
	ProjectID      string
	ExternalUserID string
	Template       string
	Limit          int
}

// SandboxStore is the org-scoped persistence for isolated sandboxes, workspace snapshots,
// custom templates, and immutable usage metering records.
type SandboxStore interface {
	CreateSandbox(ctx context.Context, s *core.Sandbox) error
	Sandbox(ctx context.Context, id string) (*core.Sandbox, error)
	// Sandboxes lists sandboxes of this org, newest first. Empty status or nodeID omits that filter.
	Sandboxes(ctx context.Context, status, nodeID string, limit int) ([]core.Sandbox, error)
	// SandboxesFiltered lists sandboxes of this org with optional project/external-user filters.
	SandboxesFiltered(ctx context.Context, f SandboxFilter) ([]core.Sandbox, error)
	UpdateSandboxRunning(ctx context.Context, id, nodeID, containerID string, expiresAt time.Time) error
	UpdateSandboxState(ctx context.Context, id string, status core.SandboxStatus, containerID, errMsg string, stoppedAt time.Time) error
	// SetSandboxHardExpiresAt updates hard_expires_at when restarting or resuming an ephemeral sandbox.
	SetSandboxHardExpiresAt(ctx context.Context, id string, hardExpiresAt time.Time) error
	// UpdateSandboxCheckpoint records memory checkpoint metadata for pause/resume/archive.
	UpdateSandboxCheckpoint(ctx context.Context, id string, state core.SandboxCheckpointState, checkpointID, checkpointKey string, sizeBytes int64, cpuSig string) error
	// BumpSandboxTokenEpoch atomically increments token_epoch and returns the new epoch.
	BumpSandboxTokenEpoch(ctx context.Context, id string) (int, error)
	// UpdateSandboxMeteredAt advances last_metered_at monotonically.
	UpdateSandboxMeteredAt(ctx context.Context, id string, at time.Time) error
	// TouchSandbox refreshes last_activity_at, expires_at and (when idleTimeoutSec > 0) idle_timeout_seconds
	// on an active sandbox. When idleTimeoutSec == 0 (activity keep-alive), expires_at only moves forward
	// (never shrunk by a stale caller racing with ExtendTimeout). Returns core.ErrNotFound when missing
	// or no longer active.
	TouchSandbox(ctx context.Context, id string, lastActivity, expiresAt time.Time, idleTimeoutSec int) (*core.Sandbox, error)
	// UpdateSandboxPreviewPorts persists the preview ports JSON for a sandbox. When len(ports) > 0,
	// the sandbox must still be running (returns core.ErrNotFound otherwise). Clearing (len(ports) == 0)
	// is allowed in any state so stop/expire/reconcile paths can wipe stale preview routes.
	UpdateSandboxPreviewPorts(ctx context.Context, id string, ports []core.SandboxPreviewPort) error
	ClearSandboxSecrets(ctx context.Context, id string) error
	// ReleaseSandboxVolume clears volume_name, sets the final status (stopped or expired), clears
	// the sealed secrets and records the removal for its node, in one transaction: an explicit kill or delete (or an
	// expiry) has given the workspace volume up, so nobody may use or start the sandbox any more.
	// The reaper first repeats the removal at retryAt.
	ReleaseSandboxVolume(ctx context.Context, id string, final core.SandboxStatus, reason string, at, retryAt time.Time) error
	// FinishSandboxRemoval forgets a recorded removal once the node has carried it out.
	FinishSandboxRemoval(ctx context.Context, id string) error
	// UpdateSandboxImage replaces the image the next start uses. It matches only a stopped sandbox
	// that still owns its volume (core.ErrNotFound otherwise).
	UpdateSandboxImage(ctx context.Context, id, template, image, registryCredentialID string) error
	DeleteSandbox(ctx context.Context, id string) error
	ActiveSandboxUsage(ctx context.Context) (count, cpuMilli, memoryMB int, err error)
	// RetainedSandboxUsage returns the count of paused/pausing sandboxes and total retained
	// storage in MiB (persistent volumes + memory checkpoints).
	RetainedSandboxUsage(ctx context.Context) (pausedCount int, storageMB int64, err error)

	// P1b workspace snapshots.
	CreateSandboxSnapshot(ctx context.Context, snap *core.SandboxSnapshot) error
	SandboxSnapshot(ctx context.Context, id string) (*core.SandboxSnapshot, error)
	SandboxSnapshots(ctx context.Context) ([]core.SandboxSnapshot, error)
	DeleteSandboxSnapshot(ctx context.Context, id string) error

	// Org-scoped custom sandbox templates.
	CreateSandboxTemplate(ctx context.Context, tpl *core.CustomSandboxTemplate) error
	SandboxTemplate(ctx context.Context, id string) (*core.CustomSandboxTemplate, error)
	SandboxTemplates(ctx context.Context) ([]core.CustomSandboxTemplate, error)
	UpdateSandboxTemplate(ctx context.Context, tpl *core.CustomSandboxTemplate) error
	DeleteSandboxTemplate(ctx context.Context, id string) error

	// P2f immutable metering ledger (decoupled from 7-day sandbox row pruning).
	// InsertSandboxUsageSlice inserts one slice idempotently by (sandbox_id, window_start) and,
	// when newly inserted, atomically folds it into sandbox_usage_daily.
	InsertSandboxUsageSlice(ctx context.Context, slice *core.SandboxUsageSlice) (inserted bool, err error)
	QuerySandboxUsage(ctx context.Context, q SandboxUsageQuery) ([]core.SandboxUsageBucket, error)
	ListSandboxUsageSlices(ctx context.Context, q SandboxUsageQuery) ([]core.SandboxUsageSlice, error)
}

// SandboxSystemStore provides cross-org maintenance lookups for the reaper, Hello reconciliation,
// node drain, metering settlement, and Traefik preview route rendering.
type SandboxSystemStore interface {
	ExpiredSandboxes(ctx context.Context, now time.Time, limit int) ([]core.SandboxRef, error)
	ActiveSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error)
	PausedSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error)
	// SandboxRemovalsByNode lists recorded removals the node has not confirmed (ID, OrgID, NodeID).
	SandboxRemovalsByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error)
	// ClaimSandboxRemovals returns up to limit recorded removals due at now, longest waiting first,
	// and moves their next attempt to next, so one that keeps failing cannot hold up the others.
	ClaimSandboxRemovals(ctx context.Context, now, next time.Time, limit int) ([]core.SandboxRef, error)
	AllActiveSandboxPreviewRoutes(ctx context.Context) ([]core.SandboxPreviewRoute, error)
	// MeterableSandboxes lists sandboxes that currently accrue compute or retained-storage usage
	// (running, paused, or stopped with persistent volume).
	MeterableSandboxes(ctx context.Context) ([]core.Sandbox, error)
	PruneOldSandboxes(ctx context.Context, before time.Time) (int64, error)
	// PruneOldSandboxUsageSlices drops raw high-resolution slices older than before (90d),
	// preserving sandbox_usage_daily permanently.
	PruneOldSandboxUsageSlices(ctx context.Context, before time.Time) (int64, error)
	// Durable per-sandbox token revocation state (migration 0112).
	RecordRevokedSandboxJTI(ctx context.Context, jti, orgID, sandboxID string, expiresAt time.Time) error
	ListActiveRevokedSandboxJTIs(ctx context.Context, now time.Time) (map[string]int64, error)
	PruneExpiredSandboxJTIs(ctx context.Context, now time.Time) (int64, error)
	ListSandboxTokenEpochs(ctx context.Context) (map[string]int, error)
}
