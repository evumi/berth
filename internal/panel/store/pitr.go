package store

import (
	"context"
	"time"
)

// PostgreSQL point-in-time recovery (ARCHITECTURE "Database point-in-time recovery"). One
// PitrConfig per database service environment holds the switch, the window and the archiver's
// last report; PitrBase rows are the physical base backups, PitrGap rows the places where the
// archived WAL is not continuous, PitrRestore rows the restores into new services. No secret
// lives here: storage credentials come from the org's backup target.

// PitrConfig states of the archiver as the panel last saw it.
const (
	PitrStarting  = "starting"  // enabled; the first base backup or the archiver is not up yet
	PitrStreaming = "streaming" // the archiver follows the primary
	PitrRetrying  = "retrying"  // the archiver is reconnecting or storage is failing
	PitrDisabled  = "disabled"
	PitrStopping  = "stopping" // switched off, but the node did not confirm that the archiver stopped
	PitrFailed    = "failed" // enabling failed (no pg_basebackup in the image, no target ...)
)

// PitrConfig is the PITR setting of one database environment.
type PitrConfig struct {
	OrgID         string `json:"-"`
	ServiceID     string `json:"service_id"`
	EnvironmentID string `json:"environment_id"`
	Enabled       bool   `json:"enabled"`
	WindowDays    int    `json:"window_days"`
	Status        string `json:"status"`
	StatusDetail  string `json:"status_detail,omitempty"`
	NodeID        string `json:"node_id,omitempty"` // where the archiver last answered
	ContainerID   string `json:"-"`                 // the primary container it follows
	Timeline      int    `json:"timeline,omitempty"`
	ArchivedLSN   string `json:"archived_lsn,omitempty"`
	ServerLSN     string `json:"server_lsn,omitempty"`
	LagBytes      int64  `json:"lag_bytes"`
	// RecoverableUntil is the newest time a restore can target (zero until the first heartbeat
	// is archived).
	RecoverableUntil time.Time `json:"recoverable_until,omitzero"`
	SlotWALStatus    string    `json:"slot_wal_status,omitempty"`
	StorageBytes     int64     `json:"storage_bytes"`
	ReportedAt       time.Time `json:"reported_at,omitzero"`
	// AlertState is the last alert sent for this database ("" none, "lag", "gap"), so a
	// condition notifies once and a recovery clears it.
	AlertState string    `json:"-"`
	EnabledBy  string    `json:"enabled_by,omitempty"`
	EnabledAt  time.Time `json:"enabled_at,omitzero"`
	UpdatedAt  time.Time `json:"updated_at"`
	KeyVersion int       `json:"key_version,omitempty"`
}

// PitrBase statuses.
const (
	PitrBaseRunning   = "running"
	PitrBaseSucceeded = "succeeded"
	PitrBaseFailed    = "failed"
	PitrBaseExpired   = "expired"
)

// PitrBase is one physical base backup.
type PitrBase struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"-"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	Status        string    `json:"status"`
	Trigger       string    `json:"trigger"` // enable | scheduled | manual | gap
	ObjectKey     string    `json:"object_key"`
	MetaKey       string    `json:"-"`
	SizeBytes     int64     `json:"size_bytes"`
	StartLSN      string    `json:"start_lsn,omitempty"`
	EndLSN        string    `json:"end_lsn,omitempty"`
	Timeline      int       `json:"timeline,omitempty"`
	ServerVersion string    `json:"server_version,omitempty"`
	Encryption    string    `json:"encryption,omitempty"`
	KeyVersion    int       `json:"key_version,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at,omitzero"`
	Error         string    `json:"error,omitempty"`
	CreatedBy     string    `json:"created_by,omitempty"`
}

// PitrGap is a stretch of time with no archived WAL.
type PitrGap struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"-"`
	ServiceID     string    `json:"-"`
	EnvironmentID string    `json:"-"`
	Timeline      int       `json:"timeline"`
	FromLSN       string    `json:"from_lsn"`
	ToLSN         string    `json:"to_lsn"`
	From          time.Time `json:"from"`
	To            time.Time `json:"to"`
	Reason        string    `json:"reason"`
	DetectedAt    time.Time `json:"detected_at"`
}

// PitrRestore statuses.
const (
	PitrRestorePreparing  = "preparing"  // the agent builds the volume
	PitrRestoreDeploying  = "deploying"  // the new service starts on it
	PitrRestoreReplaying  = "replaying"  // PostgreSQL replays WAL to the target
	PitrRestoreFinalizing = "finalizing" // password reset, cleanup
	PitrRestoreSucceeded  = "succeeded"
	PitrRestoreFailed     = "failed"
)

// PitrRestore is a restore of a database to a point in time into a new service.
type PitrRestore struct {
	ID                  string    `json:"id"`
	OrgID               string    `json:"-"`
	SourceServiceID     string    `json:"source_service_id"`
	SourceEnvironmentID string    `json:"source_environment_id"`
	NewServiceID        string    `json:"new_service_id"`
	NewEnvironmentID    string    `json:"new_environment_id"`
	NodeID              string    `json:"node_id"`
	TargetTime          time.Time `json:"target_time"`
	BaseID              string    `json:"base_id"`
	Status              string    `json:"status"`
	ReplayedUntil       time.Time `json:"replayed_until,omitzero"`
	Error               string    `json:"error,omitempty"`
	CreatedBy           string    `json:"created_by,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
	FinishedAt          time.Time `json:"finished_at,omitzero"`
}

// Finished reports whether the restore ended.
func (r *PitrRestore) Finished() bool {
	return r.Status == PitrRestoreSucceeded || r.Status == PitrRestoreFailed
}

// PitrStore is the point-in-time recovery part of OrgStore. Ids of other orgs are
// core.ErrNotFound.
type PitrStore interface {
	// PitrConfigOf returns the config of a database service environment, core.ErrNotFound when
	// PITR was never enabled there.
	PitrConfigOf(ctx context.Context, serviceID, environmentID string) (*PitrConfig, error)
	// PutPitrConfig inserts or replaces the config (the service and environment must be the
	// org's, of the same project).
	PutPitrConfig(ctx context.Context, c *PitrConfig) error
	// PutPitrStatus stores only what the archiver reported (status, position, lag, alert state)
	// and only while the config is enabled, so a background write never undoes the off switch
	// or a window change. It reports whether the row was written.
	PutPitrStatus(ctx context.Context, c *PitrConfig) (bool, error)
	// FinishPitrStop marks a switched-off config whose archiver stop was pending as disabled.
	FinishPitrStop(ctx context.Context, serviceID, environmentID string) error

	CreatePitrBase(ctx context.Context, b *PitrBase) error
	// UpdatePitrBase sets everything but the identity and the start time.
	UpdatePitrBase(ctx context.Context, b *PitrBase) error
	// PitrBases lists newest first by start time.
	PitrBases(ctx context.Context, serviceID, environmentID string, limit int) ([]PitrBase, error)

	// AddPitrGap records a gap; the same timeline and start LSN is recorded once.
	AddPitrGap(ctx context.Context, g *PitrGap) (added bool, err error)
	// PitrGaps lists oldest first.
	PitrGaps(ctx context.Context, serviceID, environmentID string) ([]PitrGap, error)

	CreatePitrRestore(ctx context.Context, r *PitrRestore) error
	UpdatePitrRestore(ctx context.Context, r *PitrRestore) error
	PitrRestore(ctx context.Context, id string) (*PitrRestore, error)
	// PitrRestores lists the restores of a source service, newest first.
	PitrRestores(ctx context.Context, serviceID string, limit int) ([]PitrRestore, error)
}

// PitrSystemStore is the part of SystemStore the PITR scheduler spans orgs with.
type PitrSystemStore interface {
	// PitrConfigs lists the enabled configs of every org, and the disabled ones whose archiver stop is still pending.
	PitrConfigs(ctx context.Context) ([]PitrConfig, error)
	// PitrRestoresRunning lists the unfinished restores of every org (a restarted panel
	// resumes them).
	PitrRestoresRunning(ctx context.Context) ([]PitrRestore, error)
}
