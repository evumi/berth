package store

import (
	"context"
	"time"
)

// Database dump imports (ARCHITECTURE "Database import"). A row is the history entry of one
// import into a database service: who staged which file, when it ran and how it ended. The
// staged bytes live on the panel's disk until the import ends; secrets (an auth header for a
// URL source, database credentials) are never stored here.

type ImportStatus string

const (
	ImportUploading   ImportStatus = "uploading"   // browser chunks arriving
	ImportDownloading ImportStatus = "downloading" // the panel fetches the URL
	ImportReady       ImportStatus = "ready"       // staged and inspected; waiting for start
	ImportRunning     ImportStatus = "running"     // backup first (optional), then the client
	ImportSucceeded   ImportStatus = "succeeded"
	ImportFailed      ImportStatus = "failed"
	ImportCanceled    ImportStatus = "canceled"
)

// Finished reports whether the status is terminal.
func (s ImportStatus) Finished() bool {
	return s == ImportSucceeded || s == ImportFailed || s == ImportCanceled
}

// ImportOptions are the client options chosen when the import starts.
type ImportOptions struct {
	Clean              bool   `json:"clean,omitempty"`
	NoOwner            bool   `json:"no_owner,omitempty"`
	NoPrivileges       bool   `json:"no_privileges,omitempty"`
	Schema             string `json:"schema,omitempty"`
	Database           string `json:"database,omitempty"`
	DisableForeignKeys bool   `json:"disable_foreign_keys,omitempty"`
	BackupFirst        bool   `json:"backup_first,omitempty"`
}

// ImportPreflight is what the panel found in the staged file.
type ImportPreflight struct {
	DetectedFormat string   `json:"detected_format,omitempty"`
	Compression    string   `json:"compression,omitempty"`
	InnerName      string   `json:"inner_name,omitempty"` // the dump inside a zip
	SourceVersion  string   `json:"source_version,omitempty"`
	ServerVersion  string   `json:"server_version,omitempty"`
	Flavor         string   `json:"flavor,omitempty"`
	Database       string   `json:"database,omitempty"` // the default target database
	Notes          []string `json:"notes,omitempty"`
	Warnings       []string `json:"warnings,omitempty"` // codes: newer_major, mariadb_dump, ...
}

// DatabaseImport is one import into a database service.
type DatabaseImport struct {
	ID            string          `json:"id"`
	OrgID         string          `json:"-"`
	ServiceID     string          `json:"service_id"`
	EnvironmentID string          `json:"environment_id"`
	Status        ImportStatus    `json:"status"`
	Source        string          `json:"source"`               // upload | url
	Filename      string          `json:"filename"`             // as uploaded, or the URL path's last segment
	SourceURL     string          `json:"source_url,omitempty"` // scheme://host/path only: no user info, query or fragment
	SizeBytes     int64           `json:"size_bytes"`           // staged bytes (expected, while uploading)
	Format        string          `json:"format,omitempty"`     // the format applied (detected or chosen)
	Preflight     ImportPreflight `json:"preflight"`
	Options       ImportOptions   `json:"options"`
	BackupID      string          `json:"backup_id,omitempty"`
	AppliedBytes  int64           `json:"applied_bytes,omitempty"`
	Error         string          `json:"error,omitempty"` // human readable, no secrets
	Log           string          `json:"log,omitempty"`   // the client's redacted output (tail)
	CreatedBy     string          `json:"created_by,omitempty"`
	StartedBy     string          `json:"started_by,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	StartedAt     time.Time       `json:"started_at,omitzero"`
	FinishedAt    time.Time       `json:"finished_at,omitzero"`
}

// DatabaseImportStore is the import history part of OrgStore. Ids of other orgs are
// core.ErrNotFound.
type DatabaseImportStore interface {
	// CreateDatabaseImport records an import into a service of this org; the environment must
	// belong to the service's project.
	CreateDatabaseImport(ctx context.Context, im *DatabaseImport) error
	// UpdateDatabaseImport writes every mutable field (status, size, format, preflight,
	// options, backup, bytes, error, log, started/finished).
	UpdateDatabaseImport(ctx context.Context, im *DatabaseImport) error
	DatabaseImport(ctx context.Context, id string) (*DatabaseImport, error)
	// DatabaseImports lists a service's imports, newest first.
	DatabaseImports(ctx context.Context, serviceID string, limit int) ([]DatabaseImport, error)
}
