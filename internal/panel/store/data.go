package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// P2 data and ecosystem: database links, backups, notification channels. These types live here
// rather than in internal/core because only panel packages use them.

// BackupTarget is an org's S3-compatible backup destination. The secret key is encrypted with
// the org DEK and never leaves the panel except inside a RunBackup command over mTLS.
type BackupTarget struct {
	OrgID         string    `json:"-"`
	Endpoint      string    `json:"endpoint"` // https URL (http only when the panel allows it)
	Region        string    `json:"region"`
	Bucket        string    `json:"bucket"`
	Prefix        string    `json:"prefix"`
	AccessKey     string    `json:"access_key"`
	SecretCipher  []byte    `json:"-"`
	SecretNonce   []byte    `json:"-"`
	SecretLast4   string    `json:"secret_key_last4"`
	RetentionDays int       `json:"retention_days"`
	UpdatedBy     string    `json:"updated_by,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type BackupStatus string

const (
	BackupRunning   BackupStatus = "running"
	BackupSucceeded BackupStatus = "succeeded"
	BackupFailed    BackupStatus = "failed"
	BackupExpired   BackupStatus = "expired" // object deleted by retention

	BackupTypeLogical = "logical"
	BackupTypeVolume  = "volume"

	BackupConsistencyOnline  = "online"
	BackupConsistencyQuiesce = "quiesce"

	RestoreKindDatabase      = "database"
	RestoreKindVolumeInPlace = "volume_in_place"
	RestoreKindVolumeClone   = "volume_clone"

	BackupRestorePreparing = "preparing"
	BackupRestoreDeploying = "deploying"
	BackupRestoreRestoring = "restoring"
	BackupRestoreSwitching = "switching"
	BackupRestoreSucceeded = "succeeded"
	BackupRestoreFailed    = "failed"
)

// OrgBackupKey stores one version of an org's passphrase-derived Backup KEK wrapped with
// the org's DEK. Key versions are append-only so historical backups remain decryptable
// after passphrase rotation.
type OrgBackupKey struct {
	OrgID      string    `json:"-"`
	KeyVersion int       `json:"key_version"`
	Salt       []byte    `json:"-"`
	KDFMemMiB  int       `json:"kdf_mem_mib"`
	KDFTime    int       `json:"kdf_time"`
	KDFThreads int       `json:"kdf_threads"`
	Cipher     []byte    `json:"-"`
	Nonce      []byte    `json:"-"`
	Active     bool      `json:"active"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// ServiceBackupSettings holds per-service volume backup configuration.
type ServiceBackupSettings struct {
	OrgID           string    `json:"-"`
	ServiceID       string    `json:"service_id"`
	ConsistencyMode string    `json:"consistency_mode"` // online (default) | quiesce
	ExcludeGlobs    []string  `json:"exclude_globs"`
	UpdatedBy       string    `json:"updated_by,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// BackupRestore tracks one logical database restore or application volume restore job.
type BackupRestore struct {
	ID                  string    `json:"id"`
	OrgID               string    `json:"-"`
	BackupID            string    `json:"backup_id"`
	SourceServiceID     string    `json:"source_service_id"`
	SourceEnvironmentID string    `json:"source_environment_id"`
	TargetServiceID     string    `json:"target_service_id,omitempty"`
	TargetEnvironmentID string    `json:"target_environment_id,omitempty"`
	TargetNodeID        string    `json:"target_node_id,omitempty"`
	Kind                string    `json:"kind"` // database | volume_in_place | volume_clone
	Status              string    `json:"status"`
	PreviousGeneration  int       `json:"previous_generation,omitempty"`
	NewGeneration       int       `json:"new_generation,omitempty"`
	RestoredBytes       int64     `json:"restored_bytes,omitempty"`
	Error               string    `json:"error,omitempty"`
	CreatedBy           string    `json:"created_by,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
	FinishedAt          time.Time `json:"finished_at,omitzero"`
}

// Finished reports whether the restore ended.
func (r *BackupRestore) Finished() bool {
	return r.Status == BackupRestoreSucceeded || r.Status == BackupRestoreFailed
}

// Backup is one dump of a database service or one volume snapshot of a stateful service.
type Backup struct {
	ID            string       `json:"id"`
	OrgID         string       `json:"-"`
	ServiceID     string       `json:"service_id"`
	EnvironmentID string       `json:"environment_id"`
	BackupType    string       `json:"backup_type"` // logical | volume
	Status        BackupStatus `json:"status"`
	Trigger       string       `json:"trigger"` // manual | scheduled
	ObjectKey     string       `json:"object_key"`
	SizeBytes     int64        `json:"size_bytes"`
	Encryption    string       `json:"encryption,omitempty"` // "" | "xchacha20poly1305-v1"
	KeyVersion    int          `json:"key_version,omitempty"`
	SHA256        string       `json:"sha256,omitempty"`
	ManifestJSON  string       `json:"manifest_json,omitempty"`
	Error         string       `json:"error,omitempty"` // human readable, no secrets
	CreatedBy     string       `json:"created_by,omitempty"`
	At            time.Time    `json:"at"`
	FinishedAt    time.Time    `json:"finished_at,omitempty"`
}

// BackupSchedule is the backup schedule of one database service. Hour -1 disables it. Spec is
// the JSON schedule (backups.Schedule); empty on rows from before it existed, which mean daily
// at Hour:00 UTC.
type BackupSchedule struct {
	OrgID     string `json:"-"`
	ServiceID string `json:"service_id"`
	Hour      int    `json:"hour"`
	Spec      string `json:"-"`
}

// ServiceLink says that ServiceID receives the connection URL of DatabaseID as a variable.
//
// EnvPrefix, IsolatedDB and RedisDB are set only for a link a template install created by
// binding one of a project's existing databases (templates.Database.Bind != "new"; ordinary
// links made through the links API or a freshly created database keep them empty/-1, which
// preserves every link's variable keys exactly as before this field existed):
//   - EnvPrefix: the <PREFIX>_HOST/_PORT/_USER/_PASSWORD/_NAME/_URL (and, for redis, _DB)
//     variable keys this link also writes, alongside the kind's ordinary <KIND>_URL key.
//   - IsolatedDB: for postgres, the dedicated database and role name created in the bound
//     instance for this application alone (never the instance's own admin credentials).
//   - RedisDB: for redis, the logical database index (0-15) allocated to this application,
//     distinct from every other link of the same instance; -1 when not applicable.
type ServiceLink struct {
	OrgID      string    `json:"-"`
	DatabaseID string    `json:"database_id"`
	ServiceID  string    `json:"service_id"`
	CreatedAt  time.Time `json:"created_at"`
	EnvPrefix  string    `json:"env_prefix,omitempty"`
	IsolatedDB string    `json:"isolated_db,omitempty"`
	RedisDB    int       `json:"redis_db,omitempty"`
}

// ServiceDependency records a declared dependency from one non-database service to another in
// the same project (for example an application calling an internal upstream service). EnvKey is
// optional: when set, the API also wrote the target's internal address to that variable.
type ServiceDependency struct {
	OrgID           string    `json:"-"`
	ProjectID       string    `json:"project_id"`
	SourceServiceID string    `json:"source_service_id"`
	TargetServiceID string    `json:"target_service_id"`
	EnvKey          string    `json:"env_key,omitempty"`
	CreatedBy       string    `json:"created_by,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// PreviewDatabase is how the previews of a database service's project reach it
// (ARCHITECTURE "Shared preview databases"). A service without a row runs one database per
// preview environment, as before. "shared": every preview of the project uses one database in
// the project's preview capability scope, through the agents' gateway port GatewayPort.
// The port stays reserved for the service when the mode goes back to "environment".
type PreviewDatabase struct {
	OrgID       string    `json:"-"`
	ServiceID   string    `json:"service_id"`
	ProjectID   string    `json:"project_id"`
	Mode        string    `json:"mode"`
	GatewayPort int       `json:"gateway_port"`
	UpdatedBy   string    `json:"-"`
	UpdatedAt   time.Time `json:"updated_at"`
	// Avoid lists ports a newly assigned gateway port must skip (external ports published in
	// the gateway range before it was reserved: Docker would take the gateway's traffic). Not stored.
	Avoid []int `json:"-"`
}

// Preview database modes.
const (
	PreviewDatabaseShared      = "shared"
	PreviewDatabaseEnvironment = "environment"
)

// The gateway ports of shared preview databases, on every environment bridge's gateway next to
// the config (7300) and KV (7301) listeners. A project has at most PreviewGatewayPorts of them.
const (
	PreviewGatewayPortFirst = 7310
	PreviewGatewayPorts     = 64
)

// SharedDatabase makes a project's Postgres or Redis service reachable by the services of the
// org's other projects (ARCHITECTURE "Org-shared databases"). Only the org's own projects can
// link to it; another org's id is core.ErrNotFound like any tenant row. Consumers reach the
// database's production instance through the agents' gateway port GatewayPort (unique per org,
// in the preview gateway range: a consumer's production environment never gets preview entries).
type SharedDatabase struct {
	OrgID       string    `json:"-"`
	ServiceID   string    `json:"service_id"`
	ProjectID   string    `json:"project_id"`
	GatewayPort int       `json:"gateway_port"`
	SharedBy    string    `json:"-"`
	SharedAt    time.Time `json:"shared_at"`
	// Avoid lists ports a new row must skip (external ports in the gateway range). Not stored.
	Avoid []int `json:"-"`
}

// ExternalAccess is the opt-in public host port of a database service's production instance
// (ARCHITECTURE "Database external access"). Port is unique per node among enabled rows.
type ExternalAccess struct {
	OrgID         string
	ServiceID     string
	Enabled       bool
	RequestedPort int      // 0 = auto (picked from 20000-29999)
	Port          int      // the assigned host port; kept while disabled so re-enabling is stable
	AllowCIDRs    []string // normalized prefixes; empty = every address
	NodeID        string   // node the port is reserved on; "" until the database is placed
	// TLS: the database serves external clients over TLS with a certificate of its own
	// (self-signed, never the panel CA). TLSCertPEM is public; TLSKeySealed is the private key
	// sealed by internal/panel/secrets and is opened only to build RunContainer.files.
	// TLSHosts are the names/IPs the certificate covers; a change of the node's public host
	// issues a new certificate.
	TLS          bool
	TLSCertPEM   string
	TLSKeySealed []byte
	TLSHosts     []string
	TLSIssuer    string // "self_signed" (default) or "platform"; empty = self_signed
	// MultiIngress: the optional multi-ingress mode (ARCHITECTURE §14): besides the node the
	// port is reserved on, the ingress nodes of ExternalIngressNodes listen on the same port and
	// forward to the database over the private network. Off by default.
	MultiIngress bool
	UpdatedBy    string
	UpdatedAt    time.Time
}

// ExternalIngress is one ingress node of a multi-ingress database: Position orders the nodes
// DNS prefers (lowest first).
type ExternalIngress struct {
	OrgID     string
	ServiceID string
	NodeID    string
	Position  int
}

// ExternalHold is the external port a database instance was started with (migration 0016).
// While the instance is live (starting, healthy, draining) its container publishes the port, so
// the port stays reserved on NodeID even after external access is turned off or given another
// port; the API reports such a port as "closing".
type ExternalHold struct {
	InstanceID    string
	ServiceID     string
	NodeID        string
	Port          int
	ContainerPort int
	CreatedAt     time.Time
}

// DatabaseKey is the signing key pair of one environment of a libSQL database service
// (migration 0012). The server trusts PublicKey; the private key (an Ed25519 seed) is sealed
// with the org DEK (secrets.Box.SealOrgSecret, purpose "database-key") and only the panel opens
// it, to mint tokens. It is never a variable.
type DatabaseKey struct {
	OrgID         string
	ServiceID     string
	EnvironmentID string
	PublicKey     string // base64url without padding, the form sqld reads from SQLD_AUTH_JWT_KEY
	KeyCipher     []byte
	KeyNonce      []byte
	CreatedAt     time.Time
}

// NotificationChannel is one destination for org notifications. Target holds the non-secret
// part (email recipient, Telegram chat id); the secret part (webhook URL, bot token, signing
// secret) is encrypted with the org DEK and shown as last4 only.
type NotificationChannel struct {
	ID           string    `json:"id"`
	OrgID        string    `json:"-"`
	Kind         string    `json:"kind"` // webhook | slack | telegram | email | discord | feishu | dingtalk | wecom | honk | pagerduty | ntfy | gotify
	Target       string    `json:"target,omitempty"`
	SecretCipher []byte    `json:"-"`
	SecretNonce  []byte    `json:"-"`
	SecretLast4  string    `json:"secret_last4,omitempty"`
	Events       []string  `json:"events"`
	ProjectIDs   []string  `json:"project_ids"`
	Format       string    `json:"format"` // text | widget (telegram, honk: built-in HTML widget, private chats)
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// NotificationMessage remembers the Telegram message a channel sent for one subject (Ref, e.g.
// "deployment:dep_x" or "incident:inc_x"), so a later state of the same subject edits that
// widget card in place instead of sending another one. Rows hold ids only, never content.
type NotificationMessage struct {
	OrgID     string
	ChannelID string
	Ref       string
	ChatID    string
	MessageID int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// DataStore is the P2 part of OrgStore. Every query is constrained to the org; ids of other
// orgs are core.ErrNotFound.
type DataStore interface {
	BackupTarget(ctx context.Context) (*BackupTarget, error)
	PutBackupTarget(ctx context.Context, t *BackupTarget) error
	DeleteBackupTarget(ctx context.Context) error

	// OrgBackupKeys lists all active backup encryption key versions for this org, oldest first.
	OrgBackupKeys(ctx context.Context) ([]OrgBackupKey, error)
	// OrgBackupKey returns a specific key version for this org.
	OrgBackupKey(ctx context.Context, version int) (*OrgBackupKey, error)
	// LatestOrgBackupKey returns the highest active key version for this org, or ErrNotFound.
	LatestOrgBackupKey(ctx context.Context) (*OrgBackupKey, error)
	// AddOrgBackupKey inserts a new active key version (assigning next monotonic key_version)
	// while keeping older versions active for reading historical backups.
	AddOrgBackupKey(ctx context.Context, k *OrgBackupKey) error

	// ServiceBackupSettingsOf returns the service's volume backup settings (ErrNotFound if unset).
	ServiceBackupSettingsOf(ctx context.Context, serviceID string) (*ServiceBackupSettings, error)
	// PutServiceBackupSettings saves consistency_mode and exclude_globs for a service of this org.
	PutServiceBackupSettings(ctx context.Context, s *ServiceBackupSettings) error

	// CreateBackupRestore records a new logical DB or volume restore job.
	CreateBackupRestore(ctx context.Context, r *BackupRestore) error
	UpdateBackupRestore(ctx context.Context, r *BackupRestore) error
	BackupRestore(ctx context.Context, id string) (*BackupRestore, error)
	// BackupRestores lists restores of serviceID (filtered to backupID when non-empty), newest first.
	BackupRestores(ctx context.Context, serviceID, backupID string, limit int) ([]BackupRestore, error)

	// CreateBackup records a backup of a service of this org (the service must exist).
	CreateBackup(ctx context.Context, b *Backup) error
	// UpdateBackup sets status, object key, size, error and finish time.
	UpdateBackup(ctx context.Context, b *Backup) error
	Backup(ctx context.Context, id string) (*Backup, error)
	// Backups lists a service's backups, newest first.
	Backups(ctx context.Context, serviceID string, limit int) ([]Backup, error)

	// SetBackupSchedule sets a daily schedule at hour:00 UTC (-1 off) and clears the spec.
	SetBackupSchedule(ctx context.Context, serviceID string, hour int) error
	// PutBackupSchedule stores hour (-1 off, else 0-23) and the JSON spec (at most 4 KiB).
	PutBackupSchedule(ctx context.Context, serviceID string, hour int, spec string) error
	// BackupScheduleOf returns the service's schedule, ErrNotFound when none is set.
	BackupScheduleOf(ctx context.Context, serviceID string) (*BackupSchedule, error)

	// AddServiceLink links two services of this org (idempotent): of the same project, or a
	// service of another project to a database with a SharedDatabase row. added is false when
	// the pair was linked already: that row, with its own database or Redis index, is kept.
	AddServiceLink(ctx context.Context, l *ServiceLink) (added bool, err error)
	// ServiceLinks lists the links of a database service.
	ServiceLinks(ctx context.Context, databaseID string) ([]ServiceLink, error)
	DeleteServiceLink(ctx context.Context, databaseID, serviceID string) error
	// ForeignRedisIndexes maps each index of a shared Redis that was ever given to an application
	// of another project to that project. It outlives the link: unlinking keeps the keys.
	ForeignRedisIndexes(ctx context.Context, databaseID string) (map[int]string, error)
	// CopyForeignRedisIndexes gives toID the records of fromID, whose keys it was restored from.
	CopyForeignRedisIndexes(ctx context.Context, fromID, toID string) error

	// AddServiceDependency declares that SourceServiceID depends on TargetServiceID within
	// the same project (idempotent; when a row already exists and d.EnvKey is non-empty, its
	// EnvKey is updated). Returns core.ErrNotFound when either service is outside the org or
	// the two services do not belong to the same project.
	AddServiceDependency(ctx context.Context, d *ServiceDependency) (added bool, err error)
	// ServiceDependencies lists the declared service-to-service dependencies of a project.
	ServiceDependencies(ctx context.Context, projectID string) ([]ServiceDependency, error)
	// DeleteServiceDependency removes a declared dependency of projectID.
	DeleteServiceDependency(ctx context.Context, projectID, sourceServiceID, targetServiceID string) error

	// PreviewDatabase returns a database service's preview mode, core.ErrNotFound when it has
	// none (one database per preview environment).
	PreviewDatabase(ctx context.Context, serviceID string) (*PreviewDatabase, error)
	// PreviewDatabases lists the rows of a project's database services.
	PreviewDatabases(ctx context.Context, projectID string) ([]PreviewDatabase, error)
	// SetPreviewDatabase inserts or updates the row of a database service of this org. A new
	// row with GatewayPort 0 gets the project's lowest free port; an existing row keeps its
	// port. core.ErrConflict when the project has no free port left.
	SetPreviewDatabase(ctx context.Context, p *PreviewDatabase) error

	// SharedDatabase returns the org share of a database service, core.ErrNotFound when it is
	// not shared.
	SharedDatabase(ctx context.Context, serviceID string) (*SharedDatabase, error)
	// SharedDatabases lists the org's shared databases (services being deleted included).
	SharedDatabases(ctx context.Context) ([]SharedDatabase, error)
	// ShareDatabase shares a database service of this org (not a platform one). A new row gets
	// the org's lowest free gateway port; sharing again keeps it. core.ErrConflict when no port
	// is free.
	ShareDatabase(ctx context.Context, d *SharedDatabase) error
	// UnshareDatabase removes the share. core.ErrConflict while a service of another project is
	// still linked to it.
	UnshareDatabase(ctx context.Context, serviceID string) error
	// ProjectSharedLinks lists the links of the project's services to shared databases of the
	// org's other projects.
	ProjectSharedLinks(ctx context.Context, projectID string) ([]ServiceLink, error)

	// ExternalAccess returns a database service's external access, core.ErrNotFound when it
	// was never set.
	ExternalAccess(ctx context.Context, serviceID string) (*ExternalAccess, error)
	// SetExternalAccess inserts or replaces it (the service must be one of this org's).
	// core.ErrConflict when another enabled row, or a live instance of another service (an
	// ExternalHold), holds the same (node, port).
	SetExternalAccess(ctx context.Context, a *ExternalAccess) error
	// ExternalIngressNodes lists the service's multi-ingress nodes in preference order (empty:
	// none; the service must be one of this org's, core.ErrNotFound otherwise).
	ExternalIngressNodes(ctx context.Context, serviceID string) ([]string, error)
	// SetExternalIngressNodes replaces the list (order = preference) in one transaction. When
	// the service's access is enabled in multi-ingress mode its port must be free on every node
	// (no other service's access row, live hold or ingress row there): core.ErrConflict
	// otherwise, saying nothing of the other tenant. The service's access row must exist.
	SetExternalIngressNodes(ctx context.Context, serviceID string, nodeIDs []string) error
	// HoldExternalPort records the external port an instance of this org is about to be started
	// with (before RunContainer, so the port is reserved from the first moment it may be bound).
	HoldExternalPort(ctx context.Context, h *ExternalHold) error
	// ExternalHolds lists the holds of a service's live instances.
	ExternalHolds(ctx context.Context, serviceID string) ([]ExternalHold, error)

	// ServicePublicPorts lists the public TCP/UDP ports configured on a service of this org.
	ServicePublicPorts(ctx context.Context, serviceID string) ([]core.ServicePublicPort, error)
	// SetServicePublicPorts replaces the public TCP/UDP ports of a service of this org in one
	// transaction, syncing node_port_reservations and checking unified reservations and live holds.
	// Returns core.ErrConflict on any (node, protocol, host_port) collision without leaking tenant info.
	SetServicePublicPorts(ctx context.Context, serviceID string, ports []core.ServicePublicPort) error
	// HoldPublicPort records a direct public port an instance of this org is about to publish.
	HoldPublicPort(ctx context.Context, h *core.PublicPortHold) error
	// PublicPortHolds lists the live direct public port holds of a service of this org.
	PublicPortHolds(ctx context.Context, serviceID string) ([]core.PublicPortHold, error)
	// CountOrgPublicPorts counts enabled database external ports plus configured service public
	// ports in this org, excluding exceptServiceID when non-empty.
	CountOrgPublicPorts(ctx context.Context, exceptServiceID string) (int, error)

	// DatabaseKey returns the signing key of a database service in an environment,
	// core.ErrNotFound when none is stored.
	DatabaseKey(ctx context.Context, serviceID, envID string) (*DatabaseKey, error)
	// PutDatabaseKey inserts or replaces it; the service and the environment must be this
	// org's and of the same project.
	PutDatabaseKey(ctx context.Context, k *DatabaseKey) error

	NotificationChannels(ctx context.Context) ([]NotificationChannel, error)
	// ReplaceNotificationChannels replaces the whole list in one transaction.
	ReplaceNotificationChannels(ctx context.Context, chans []NotificationChannel) error
	// NotifyLanguage is "zh" (default) or "en".
	NotifyLanguage(ctx context.Context) (string, error)
	SetNotifyLanguage(ctx context.Context, lang string) error
	// NotificationMessage is the message channelID sent for ref (core.ErrNotFound if none).
	NotificationMessage(ctx context.Context, channelID, ref string) (*NotificationMessage, error)
	// PutNotificationMessage records or replaces it. The channel must belong to the org
	// (core.ErrNotFound otherwise). Rows of the org older than 30 days are dropped on the way.
	PutNotificationMessage(ctx context.Context, m *NotificationMessage) error
}

// DataSystemStore is the P2 part of SystemStore (background jobs that span orgs).
type DataSystemStore interface {
	// BackupSchedules returns every enabled schedule across orgs (the backup scheduler loads
	// each service through Org(orgID) afterwards).
	BackupSchedules(ctx context.Context) ([]BackupSchedule, error)
	// BackupsRunning returns all backups currently in BackupRunning state across orgs
	// (manual and scheduled) so restart recovery can mark interrupted jobs failed.
	BackupsRunning(ctx context.Context) ([]Backup, error)
	// BackupRestoresRunning returns unfinished backup restores across orgs (for restart recovery).
	BackupRestoresRunning(ctx context.Context) ([]BackupRestore, error)
	// ExternalPortsInUse lists the TCP ports reserved on nodeID by other services (any org).
	// Equivalent to PortsInUse(ctx, nodeID, core.PublicPortTCP, exceptServiceID).
	ExternalPortsInUse(ctx context.Context, nodeID, exceptServiceID string) ([]int, error)
	// PortsInUse lists the host ports reserved on nodeID for protocol ("tcp" or "udp") by any
	// service other than exceptServiceID (across all orgs): unified node_port_reservations plus
	// live container holds. Only port numbers leave this call.
	PortsInUse(ctx context.Context, nodeID string, protocol core.PublicPortProtocol, exceptServiceID string) ([]int, error)
	// AllServicePublicPorts lists all configured service public ports across orgs (for the
	// panel's forwarded TCP proxy manager and DNS reconciler; callers reload each service via OrgStore).
	AllServicePublicPorts(ctx context.Context) ([]core.ServicePublicPort, error)
	// ExternalIngressTargets lists every ingress node of every enabled multi-ingress database
	// across orgs (the reconciler loads each service through its org's store afterwards).
	ExternalIngressTargets(ctx context.Context) ([]ExternalIngress, error)
	// ExternalPortsBetween lists the external ports in [lo, hi] any database of any org was
	// given or requested, enabled or not, on any node, plus live holds. Only port numbers leave
	// this call (shared preview database gateway ports skip them).
	ExternalPortsBetween(ctx context.Context, lo, hi int) ([]int, error)
}
