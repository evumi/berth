package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// SandboxStore is the org-scoped persistence for isolated sandboxes and their workspace snapshots.
type SandboxStore interface {
	CreateSandbox(ctx context.Context, s *core.Sandbox) error
	Sandbox(ctx context.Context, id string) (*core.Sandbox, error)
	// Sandboxes lists sandboxes of this org, newest first. Empty status or nodeID omits that filter.
	Sandboxes(ctx context.Context, status, nodeID string, limit int) ([]core.Sandbox, error)
	UpdateSandboxRunning(ctx context.Context, id, nodeID, containerID string, expiresAt time.Time) error
	UpdateSandboxState(ctx context.Context, id string, status core.SandboxStatus, containerID, errMsg string, stoppedAt time.Time) error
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
	DeleteSandbox(ctx context.Context, id string) error
	ActiveSandboxUsage(ctx context.Context) (count, cpuMilli, memoryMB int, err error)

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
}

// SandboxSystemStore provides cross-org maintenance lookups for the reaper, Hello reconciliation,
// node drain, and Traefik preview route rendering.
type SandboxSystemStore interface {
	ExpiredSandboxes(ctx context.Context, now time.Time, limit int) ([]core.SandboxRef, error)
	ActiveSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error)
	AllActiveSandboxPreviewRoutes(ctx context.Context) ([]core.SandboxPreviewRoute, error)
	PruneOldSandboxes(ctx context.Context, before time.Time) (int64, error)
}
