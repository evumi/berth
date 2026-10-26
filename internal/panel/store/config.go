package store

import (
	"context"
	"time"
)

// Project config (ARCHITECTURE "Config"): one JSON document per (project, environment), its
// versions, and the token apps read it with. Panel-only types, like data.go's.

// ConfigDocument is an environment's current document.
type ConfigDocument struct {
	OrgID         string    `json:"-"`
	ProjectID     string    `json:"-"`
	EnvironmentID string    `json:"environment_id"`
	Version       int64     `json:"version"`
	Digest        string    `json:"digest"`
	Document      []byte    `json:"-"` // canonical JSON (configdoc.Canonical)
	UpdatedAt     time.Time `json:"updated_at"`
	UpdatedBy     string    `json:"updated_by"`
}

// ConfigVersion is one stored version. Document is nil in lists.
type ConfigVersion struct {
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

// ConfigWrite is a new version of a document.
type ConfigWrite struct {
	Document []byte // canonical
	Digest   string
	// BaseVersion must equal the stored version (0: no document yet), else core.ErrConflict.
	// -1 skips the check (a preview snapshot that only fills an empty document).
	BaseVersion   int64
	Action        string
	SourceVersion int64
	By            string
	At            time.Time
	// MaxOrgBytes caps the org's current documents together, this one included
	// (core.ErrQuotaExceeded); 0 means no cap. Keep is the number of versions kept (0: all).
	MaxOrgBytes int64
	Keep        int
}

// ConfigToken is the token of one environment: its SHA-256 for lookups and a copy sealed with
// the org DEK (secrets.Box.SealOrgSecret) for injection into containers. A rotated token stays
// valid until PrevValidUntil.
type ConfigToken struct {
	OrgID          string
	ProjectID      string
	EnvironmentID  string
	Hash           []byte
	Cipher         []byte
	Nonce          []byte
	CreatedAt      time.Time
	PrevHash       []byte
	PrevValidUntil time.Time
}

// ConfigStore is the org-scoped part (embedded in OrgStore).
type ConfigStore interface {
	// ConfigDocument is the environment's current document (core.ErrNotFound when there is
	// none yet, or when the environment is not this org's).
	ConfigDocument(ctx context.Context, environmentID string) (*ConfigDocument, error)
	// PutConfigDocument writes a new version and prunes old ones, atomically. A document equal
	// to the stored one writes nothing and returns the stored row.
	PutConfigDocument(ctx context.Context, environmentID string, w ConfigWrite) (*ConfigDocument, error)
	// ConfigVersions lists versions newest first, strictly older than before (0: from the
	// newest), without documents.
	ConfigVersions(ctx context.Context, environmentID string, before int64, limit int) ([]ConfigVersion, error)
	ConfigVersion(ctx context.Context, environmentID string, version int64) (*ConfigVersion, error)
	// DeleteConfig removes the environment's document, versions and token (a closed preview).
	DeleteConfig(ctx context.Context, environmentID string) error
	// ConfigBytes is the size of the org's current documents together.
	ConfigBytes(ctx context.Context) (int64, error)
	ConfigToken(ctx context.Context, environmentID string) (*ConfigToken, error)
	// ConfigTokens lists the tokens of a project's environments.
	ConfigTokens(ctx context.Context, projectID string) ([]ConfigToken, error)
	// CreateConfigToken stores t unless the environment has a token already; either way it
	// returns the stored one (so two concurrent first deployments agree on one token).
	CreateConfigToken(ctx context.Context, t *ConfigToken) (*ConfigToken, error)
	// RotateConfigToken replaces the token: the current one becomes the previous one, valid
	// until prevValidUntil. core.ErrNotFound when the environment has no token.
	RotateConfigToken(ctx context.Context, t *ConfigToken, prevValidUntil time.Time) error
}

// ConfigSystemStore is the platform-wide part (embedded in SystemStore).
type ConfigSystemStore interface {
	// ConfigTokenByHash finds the token whose current hash, or previous hash still valid at now,
	// is hash (core.ErrNotFound otherwise). The caller then reads through Org(t.OrgID).
	ConfigTokenByHash(ctx context.Context, hash []byte, now time.Time) (*ConfigToken, error)
}
