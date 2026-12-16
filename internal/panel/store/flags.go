package store

import (
	"context"
	"time"
)

// FlagDocument is one environment's current canonical feature-flag document.
type FlagDocument struct {
	OrgID         string    `json:"-"`
	ProjectID     string    `json:"-"`
	EnvironmentID string    `json:"environment_id"`
	Version       int64     `json:"version"`
	Digest        string    `json:"digest"`
	Document      []byte    `json:"-"` // canonical JSON (flags.Canonical)
	UpdatedAt     time.Time `json:"updated_at"`
	UpdatedBy     string    `json:"updated_by"`
}

// FlagVersion is one stored historical version of an environment's flag document.
type FlagVersion struct {
	OrgID         string    `json:"-"`
	EnvironmentID string    `json:"-"`
	Version       int64     `json:"version"`
	Digest        string    `json:"digest"`
	Size          int       `json:"size"`
	Action        string    `json:"action"` // update | rollback | snapshot
	SourceVersion int64     `json:"source_version"`
	CreatedAt     time.Time `json:"created_at"`
	CreatedBy     string    `json:"created_by"`
	Document      []byte    `json:"-"`
}

// FlagWrite writes a new version of an environment's flag document.
type FlagWrite struct {
	Document []byte // canonical
	Digest   string
	// BaseVersion must equal the stored version (0: none yet), else core.ErrConflict.
	// -1 skips CAS and only writes when no document exists yet (preview snapshot).
	// -2 skips CAS unconditionally (used inside single-flag transactional updates when desired).
	BaseVersion   int64
	Action        string
	SourceVersion int64
	By            string
	At            time.Time
	MaxOrgBytes   int64
	Keep          int
}

// PlatformFeatureFlag is one Berth platform-wide feature flag managed by Platform Admins.
type PlatformFeatureFlag struct {
	Key             string    `json:"key"`
	Name            string    `json:"name"`
	Description     string    `json:"description"`
	Status          string    `json:"status"` // off | running | completed
	PercentageBps   int       `json:"-"`      // 0..10000 (0.01% steps)
	VariantsJSON    string    `json:"-"`
	PayloadsJSON    string    `json:"-"`
	Salt            string    `json:"salt"`
	AllowInternal   bool      `json:"allow_internal"`
	InternalAccess  bool      `json:"internal_access"`
	InternalVariant string    `json:"internal_variant"`
	HoldoutRequired bool      `json:"holdout_required"`
	RulesJSON       string    `json:"-"`
	UpdatedAt       time.Time `json:"updated_at"`
	UpdatedBy       string    `json:"updated_by"`
}

// OrgFeatureFlag is one explicit platform feature flag assignment on an organization.
type OrgFeatureFlag struct {
	OrgID     string    `json:"org_id"`
	Key       string    `json:"key"`
	Variant   string    `json:"variant"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// OrgFeatureFlagWithOrg pairs an explicit assignment with its org display metadata.
type OrgFeatureFlagWithOrg struct {
	OrgID     string    `json:"org_id"`
	OrgSlug   string    `json:"org_slug"`
	OrgName   string    `json:"org_name"`
	Key       string    `json:"key"`
	Variant   string    `json:"variant"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// FlagStore is the org-scoped feature flag persistence contract (embedded in OrgStore).
type FlagStore interface {
	FlagDocument(ctx context.Context, environmentID string) (*FlagDocument, error)
	PutFlagDocument(ctx context.Context, environmentID string, w FlagWrite) (*FlagDocument, error)
	FlagVersions(ctx context.Context, environmentID string, before int64, limit int) ([]FlagVersion, error)
	FlagVersion(ctx context.Context, environmentID string, version int64) (*FlagVersion, error)
	DeleteFlags(ctx context.Context, environmentID string) error
	FlagBytes(ctx context.Context) (int64, error)
	// OrgFeatureFlags returns explicit platform feature flag assignments for this org.
	OrgFeatureFlags(ctx context.Context) ([]OrgFeatureFlag, error)
}

// PlatformFlagStore is the platform-wide persistence contract (embedded in SystemStore).
type PlatformFlagStore interface {
	PlatformFeatureFlags(ctx context.Context) ([]PlatformFeatureFlag, error)
	PlatformFeatureFlag(ctx context.Context, key string) (*PlatformFeatureFlag, error)
	PutPlatformFeatureFlag(ctx context.Context, f *PlatformFeatureFlag) error
	DeletePlatformFeatureFlag(ctx context.Context, key string) error
	CountOrgFeatureFlags(ctx context.Context) (map[string]int, error)
	ListOrgFeatureFlagsByKey(ctx context.Context, key string, limit, offset int) ([]OrgFeatureFlagWithOrg, error)
	OrgFeatureFlagsByOrg(ctx context.Context, orgID string) ([]OrgFeatureFlag, error)
	ReplaceOrgFeatureFlags(ctx context.Context, orgID string, flags []OrgFeatureFlag) error
	SetOrgFeatureFlag(ctx context.Context, f OrgFeatureFlag) error
	DeleteOrgFeatureFlag(ctx context.Context, orgID, key string) error
}
