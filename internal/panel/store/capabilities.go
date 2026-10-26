package store

import (
	"context"
	"time"
)

// Project capabilities and the project's platform-managed Valkey (ARCHITECTURE "Project
// capabilities and Valkey"). Panel-only types, like config.go's.

// Valkey statuses. "none" (no row) is not stored.
const (
	ValkeyProvisioning = "provisioning"
	ValkeyReady        = "ready"
	ValkeyFailed       = "failed"
	ValkeyDeleting     = "deleting"
)

// ProjectValkey is the project's Valkey: the hidden service that runs it (core.Service.Platform
// = valkey) and what the panel knows about it.
type ProjectValkey struct {
	OrgID         string
	ProjectID     string
	ServiceID     string
	Status        string
	Error         string // why it failed; never a secret
	MemoryLimitMB int    // maxmemory; the container gets more (fork headroom)
	UsedBytes     int64  // used_memory at the last check
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ValkeyUser is the ACL user of one environment: its name and its password sealed with the org
// DEK (secrets.Box.SealOrgSecret, purpose valkey-user, id = environment).
type ValkeyUser struct {
	OrgID         string
	ProjectID     string
	EnvironmentID string
	Username      string
	Cipher        []byte
	Nonce         []byte
	CreatedAt     time.Time
}

// CapabilityStore is the org-scoped part (embedded in OrgStore).
type CapabilityStore interface {
	// ProjectCapabilities lists the enabled capabilities of the project (names, sorted).
	// core.ErrNotFound when the project is not this org's.
	ProjectCapabilities(ctx context.Context, projectID string) ([]string, error)
	// SetProjectCapability turns one capability on or off (idempotent). Enabling needs a
	// project of this org that is not being deleted.
	SetProjectCapability(ctx context.Context, projectID, name string, enabled bool, by string, at time.Time) error

	// ProjectValkey is the project's Valkey row (core.ErrNotFound when there is none).
	ProjectValkey(ctx context.Context, projectID string) (*ProjectValkey, error)
	// CreateProjectValkey inserts the row; core.ErrConflict when the project has one.
	CreateProjectValkey(ctx context.Context, v *ProjectValkey) error
	// SetProjectValkeyStatus writes status and error while the row still names serviceID
	// (core.ErrNotFound otherwise), so a late result of an old Valkey never changes a new one.
	// from, when non-empty, must contain the stored status (CAS; core.ErrConflict otherwise).
	SetProjectValkeyStatus(ctx context.Context, projectID, serviceID string, from []string, status, errMsg string, at time.Time) error
	// SetProjectValkeyUsage records used_memory.
	SetProjectValkeyUsage(ctx context.Context, projectID string, usedBytes int64, at time.Time) error
	// DeleteProjectValkey removes the row and every environment's ACL user row.
	DeleteProjectValkey(ctx context.Context, projectID string) error

	// ValkeyUser is the environment's ACL user (core.ErrNotFound when it has none).
	ValkeyUser(ctx context.Context, environmentID string) (*ValkeyUser, error)
	// ValkeyUsers lists the ACL users of a project's environments.
	ValkeyUsers(ctx context.Context, projectID string) ([]ValkeyUser, error)
	// CreateValkeyUser stores u unless the environment has a user already; either way it
	// returns the stored one (two concurrent first deployments agree on one password). The
	// project must have a Valkey row.
	CreateValkeyUser(ctx context.Context, u *ValkeyUser) (*ValkeyUser, error)
	DeleteValkeyUser(ctx context.Context, environmentID string) error
}

// CapabilitySystemStore is the platform-wide part (embedded in SystemStore).
type CapabilitySystemStore interface {
	// ProjectValkeys lists every project's Valkey row across orgs (the reconcile loop);
	// callers reload each through Org(v.OrgID) before changing it.
	ProjectValkeys(ctx context.Context) ([]ProjectValkey, error)
}
