// Package objectstorage manages project S3 storage without implementing the S3 protocol.
package objectstorage

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const Platform = core.PlatformStorage

// Image pins the upstream VaultS3 5.0.16 release (Kodiqa-Solutions/VaultS3, tag v5.0.16, commit
// 7c170967) by its multi-platform index digest; the same index is published on Docker Hub as
// eniz1806/vaults3:5.0.16. It replaced a fork build of 5.0.7 plus the browser CORS fix that
// upstream shipped in 5.0.8, and it is the first release whose cluster mode this project relies
// on (docs/proposals/multi-node-object-storage.md §1.5).
const Image = "ghcr.io/kodiqa-solutions/vaults3@sha256:e4ff8de82a8af230d69dbaf7b15d2dce610a7e7690ffb302dba49976c3a6148c"
const Region = "us-east-1"
const secretPurpose = "objectstorage"

type Error struct {
	Status  int
	Code    string
	Message string
	Field   string
}

func (e *Error) Error() string { return e.Message }
func invalid(field, message string) error {
	return &Error{http.StatusUnprocessableEntity, "invalid", message, field}
}
func unavailable() error {
	return &Error{http.StatusServiceUnavailable, "unavailable", "Object storage is not ready.", ""}
}

type Sealer interface {
	SealOrgSecret(context.Context, string, string, string, []byte) ([]byte, []byte, error)
	OpenOrgSecret(context.Context, string, string, string, []byte, []byte) ([]byte, error)
}
type Kicker interface{ Kick() }
type Teardown interface {
	DeleteService(context.Context, string, string) (*core.TeardownReport, error)
}

// DomainRequest names an already org-scoped service and the requesting environment. The
// primary can live in production while a preview receives a distinct API hostname.
type DomainRequest struct{ ProjectID, ServiceID, SourceEnvironmentID, EnvironmentID, Hostname string }
type Manager struct {
	Store                       store.Store
	Box                         Sealer
	Deploys                     Kicker
	Teardown                    Teardown
	Image, BaseDomain, PublicIP string
	EnsureDomain                func(context.Context, string, *core.Service, *core.Environment) (string, error)
	CORSOrigins                 func() []string
	Quota                       func(context.Context, string, *core.Service) error
	Now                         func() time.Time
	Interval                    time.Duration
	// Client is an injectable factory. Production always resolves local services through
	// the org store; external endpoints use a transport that validates every dial.
	Client func(context.Context, Connection) (Client, error)
	// Routes re-renders ingress after a failover moves the storage hostnames to a standby.
	Routes core.RouteRefresher
	// Push re-pushes the config of environments whose gateway members changed (config.Syncer);
	// nil: the periodic resync picks it up.
	Push EnvPusher
	// S3Gateway reports whether the node's agent runs the S3 gateway (Hello.s3_gateway); nil:
	// no application gets BERTH_S3_INTERNAL_ENDPOINT.
	S3Gateway func(nodeID string) bool
	// S3Keys reports whether the node's gateway has a read port and signs for the member it
	// forwards to (Hello.s3_keys); nil: no application gets BERTH_S3_READ_ENDPOINT on the gateway.
	S3Keys func(nodeID string) bool
	// NodeSupportsExtraPorts reports whether the node's connected agent forwards the cluster port
	// (agentsrv.Registry.SupportsExtraPorts); nil: not checked.
	NodeSupportsExtraPorts func(nodeID string) bool
	// Gateways lists what the connected nodes' S3 gateways last reported (agentsrv.Registry); nil:
	// the view shows no gateway counters. EdgeHosts adds up what the ingress nodes' edge caches
	// report for the given hosts; nil: no edge numbers.
	Gateways  func() []GatewayNode
	EdgeHosts func(hosts []string) map[string]EdgeHostTotals
	mu        sync.Mutex
	locks     map[string]*sync.RWMutex
	syncing   map[string]bool
	transfers chan struct{}
	// bgTransfers isolates background replica/mirror copies from interactive user uploads.
	bgTransfers chan struct{}
	// clientMu guards pooled S3/VaultS3 clients and HTTP transports keyed by endpoint+credentials.
	clientMu   sync.RWMutex
	transports map[string]*http.Transport
	extTr      *http.Transport
	s3Pool     map[[32]byte]*s3Client
	// orgTransfers holds each organization's share of transfers, uploads tracks in-flight panel
	// uploads by unique token (with target service ID and switch generation), and switchGen is a
	// monotonic per-project counter incremented on every storage switch.
	orgTransfers map[string]chan struct{}
	uploadSeq    uint64
	uploads      map[uint64]activeUpload
	switchGen    map[string]uint64
	cancels      map[string]context.CancelFunc
	// What the last passes learned about each cluster, in memory only (cluster_health.go).
	hmu     sync.Mutex
	samples map[string]map[string]*clusterSample // org -> project
	visited map[string]map[string]bool           // refreshed by the current pass
	passes  int                                  // completed passes over every project
}

type EnableInput struct {
	OwnerServiceID string `json:"-"`
	Mode           string `json:"mode"`
	ServiceID      string `json:"service_id,omitempty"`
	NodeID         string `json:"node_id,omitempty"`
	AccessKey      string `json:"access_key,omitempty"`
	SecretKey      string `json:"secret_key,omitempty"`
}
type BucketInput struct {
	OwnerServiceID string `json:"-"`
	Name           string `json:"name"`
	Existing       bool   `json:"existing,omitempty"`
}
type CORSRule struct {
	AllowedOrigins []string `json:"AllowedOrigins"`
	AllowedMethods []string `json:"AllowedMethods"`
	AllowedHeaders []string `json:"AllowedHeaders,omitempty"`
	ExposeHeaders  []string `json:"ExposeHeaders,omitempty"`
	MaxAgeSeconds  int      `json:"MaxAgeSeconds,omitempty"`
}
type BucketSettings struct {
	Public bool       `json:"public"`
	CORS   []CORSRule `json:"cors"`
}
type Bucket struct {
	OwnerServiceID string `json:"owner_service_id,omitempty"`
	Retired        bool   `json:"retired,omitempty"`
	ID             string `json:"id"`
	Name           string `json:"name"`
	EnvironmentID  string `json:"environment_id"`
	BucketSettings
	// Cache is the CDN cache setting of the bucket's public domains (nil: the default). It lives
	// with the bucket in the project's storage document, which reads it compatibly: an older
	// document has none and a panel that predates it ignores the field.
	Cache     *core.StorageBucketCache `json:"cache,omitempty"`
	CreatedAt time.Time                `json:"created_at"`
}
type BindingInput struct {
	ServiceID  string `json:"service_id"`
	Bucket     string `json:"bucket"`
	Permission string `json:"permission"`
}
type Binding struct {
	Locked        bool      `json:"locked,omitempty"`
	ID            string    `json:"id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	Bucket        string    `json:"bucket"`
	Permission    string    `json:"permission"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
}
type ReplicaInput struct {
	SourceBucket    string `json:"source_bucket"`
	Prefix          string `json:"prefix"`
	IntervalSeconds int    `json:"interval_seconds"`
	Mode            string `json:"mode"`
	NodeID          string `json:"node_id,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket,omitempty"`
	AccessKey       string `json:"access_key,omitempty"`
	SecretKey       string `json:"secret_key,omitempty"`
}
type Replica struct {
	SourceBucket    string     `json:"source_bucket"`
	Prefix          string     `json:"prefix"`
	IntervalSeconds int        `json:"interval_seconds"`
	Region          string     `json:"region"`
	LastSuccessAt   *time.Time `json:"last_success_at,omitempty"`
	ID              string     `json:"id"`
	Mode            string     `json:"mode"`
	EnvironmentID   string     `json:"environment_id"`
	NodeID          string     `json:"node_id,omitempty"`
	ServiceID       string     `json:"service_id,omitempty"`
	Endpoint        string     `json:"endpoint,omitempty"`
	Bucket          string     `json:"bucket,omitempty"`
	Status          string     `json:"status"`
	Error           string     `json:"error,omitempty"`
	ObjectsCopied   int64      `json:"objects_copied"`
	BytesCopied     int64      `json:"bytes_copied"`
	LastSyncAt      *time.Time `json:"last_sync_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}
type Candidate struct {
	ServiceID string `json:"service_id"`
	Name      string `json:"name"`
	Image     string `json:"image"`
}
type View struct {
	OwnerServiceID      string        `json:"owner_service_id,omitempty"`
	ReplicaNodes        []ReplicaNode `json:"replica_nodes"`
	NodeID              string        `json:"node_id,omitempty"`
	NodeName            string        `json:"node_name,omitempty"`
	Ownership           string        `json:"ownership,omitempty"`
	DefaultDomain       string        `json:"default_domain,omitempty"`
	PrimaryDomain       string        `json:"primary_domain,omitempty"`
	Candidates          []Candidate   `json:"candidates"`
	Enabled             bool          `json:"enabled"`
	Mode                string        `json:"mode,omitempty"`
	Status              string        `json:"status"`
	Error               string        `json:"error,omitempty"`
	ServiceID           string        `json:"service_id,omitempty"`
	SourceEnvironmentID string        `json:"source_environment_id,omitempty"`
	Endpoint            string        `json:"endpoint,omitempty"`
	Region              string        `json:"region"`
	ForcePathStyle      bool          `json:"force_path_style"`
	Buckets             []Bucket      `json:"buckets"`
	Bindings            []Binding     `json:"bindings"`
	Replicas            []Replica     `json:"replicas"`
	// Standbys are whole-instance copies on other nodes; one takes over when the primary's
	// node stays offline.
	Standbys     []Standby `json:"standbys"`
	LastFailover *Failover `json:"last_failover,omitempty"`
	// Cluster is set when the storage is a Raft cluster of members instead of one source.
	Cluster *ClusterView `json:"cluster,omitempty"`
	// Archive is the storage the last switch retired, kept for a rollback.
	Archive *ArchiveView `json:"archive,omitempty"`
	// MigrationNodes are the nodes a migration into a cluster may use: online workers that take new
	// work, the node of the current storage included (its new member gets volumes of its own).
	// Listed for single-node storage only.
	MigrationNodes []MigrationNode `json:"migration_nodes"`
	// EdgeHosts are the public bucket domains with the edge cache's counters (all storage modes).
	EdgeHosts []EdgeHostView `json:"edge_hosts"`
}

// MigrationNode is a node a migrated cluster's member may run on. Region is "" for an unlabeled node.
type MigrationNode struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Region string `json:"region"`
}
type Standby struct {
	NodeID     string     `json:"node_id"`
	NodeName   string     `json:"node_name,omitempty"`
	Status     string     `json:"status"` // provisioning | seeding | ready | failed | offline | recovering
	Error      string     `json:"error,omitempty"`
	LastSyncAt *time.Time `json:"last_sync_at,omitempty"`
	// Read is the owner's choice that this standby serves reads (WP4b); ReadStatus says whether it
	// does yet: pending (not ready, or a binding's read key is not issued and verified on it),
	// ready (the gateways send reads to it) or failed (a read key could not be verified).
	Read       bool   `json:"read"`
	ReadStatus string `json:"read_status,omitempty"`
	ReadError  string `json:"read_error,omitempty"`
}
type Failover struct {
	At       time.Time `json:"at"`
	FromNode string    `json:"from_node"`
	ToNode   string    `json:"to_node"`
}
type ReplicaNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type Object struct {
	Key                string            `json:"key"`
	Size               int64             `json:"size"`
	ETag               string            `json:"etag,omitempty"`
	LastModified       time.Time         `json:"last_modified"`
	ContentType        string            `json:"content_type,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	ContentEncoding    string            `json:"content_encoding,omitempty"`
}
type ObjectPage struct {
	Items    []Object `json:"items"`
	Prefixes []string `json:"prefixes"`
	Next     string   `json:"next"`
}
type PresignInput struct {
	Key            string `json:"key"`
	Method         string `json:"method"`
	ContentType    string `json:"content_type,omitempty"`
	ExpiresSeconds int    `json:"expires_seconds,omitempty"`
}
type Presigned struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expires_at"`
}

// Secrets are only ever persisted as org-bound ciphertext. Public DTOs above do not embed
// these records, so JSON encoding a View cannot accidentally reveal ciphertext or keys.
type sealed struct {
	ID     string `json:"id"`
	Cipher []byte `json:"cipher"`
	Nonce  []byte `json:"nonce"`
}
type credential struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}
type bindingRecord struct {
	Binding
	// Secret is the credential on the current primary. VaultS3 generates every key itself, so
	// each standby holds a different one for the same binding, kept by standby service ID.
	Secret  sealed            `json:"secret"`
	Members map[string]sealed `json:"members,omitempty"`
	User    string            `json:"user"`
	Policy  string            `json:"policy"`
	// Former lists the services that were this binding's primary and whose key (in Members) an
	// application may still hold: the agent's gateway recognizes it and signs for the new primary
	// (WP4c). Dropped with the standby.
	Former []string `json:"former,omitempty"`
	// ReadKey is a read-only key (GetObject and ListBucket) on the current primary, issued once a
	// standby serves reads, and ReadMembers one on each standby that does, and on a former primary
	// while applications may hold its key (WP4b). The names are User and Policy with "-ro".
	// ReadOK lists the services whose read key was verified by using it: a read must succeed and
	// a write must be refused.
	ReadKey     *sealed           `json:"read_key,omitempty"`
	ReadMembers map[string]sealed `json:"read_members,omitempty"`
	ReadOK      []string          `json:"read_ok,omitempty"`
}
type replicaRecord struct {
	Replica
	Secret  sealed `json:"secret"`
	Pending bool   `json:"pending"`
	Retired bool   `json:"retired,omitempty"`
}
type document struct {
	OwnerServiceID      string          `json:"owner_service_id,omitempty"`
	DefaultDomain       string          `json:"default_domain,omitempty"`
	PrimaryDomain       string          `json:"primary_domain,omitempty"`
	PrimaryExplicit     bool            `json:"primary_explicit,omitempty"`
	Version             int             `json:"version"`
	Enabled             bool            `json:"enabled"`
	Mode                string          `json:"mode"`
	Status              string          `json:"status"`
	Error               string          `json:"error,omitempty"`
	ServiceID           string          `json:"service_id"`
	SourceEnvironmentID string          `json:"source_environment_id"`
	Admin               sealed          `json:"admin"`
	Buckets             []Bucket        `json:"buckets"`
	Bindings            []bindingRecord `json:"bindings"`
	Replicas            []replicaRecord `json:"replicas"`
	Standbys            []standbyRecord `json:"standbys,omitempty"`
	LastFailover        *Failover       `json:"last_failover,omitempty"`
	// Cluster (document version 3) replaces Standbys: the storage is a Raft cluster whose members
	// share one administrator key (Admin) and one key per binding.
	Cluster *clusterRecord `json:"cluster,omitempty"`
	// Migration is the cluster being built beside the serving single-node storage (migration.go),
	// Archive the storage a switch retired (archive.go). Both are absent in a document that never
	// migrated, and a panel that predates them ignores them.
	Migration *migrationRecord `json:"migration,omitempty"`
	Archive   *archiveRecord   `json:"archive,omitempty"`
}

// standbyRecord is one whole-instance copy. The primary pushes every write to it; the panel
// creates buckets, settings and binding keys on it, which VaultS3 does not replicate.
type standbyRecord struct {
	ServiceID  string     `json:"service_id"`
	NodeID     string     `json:"node_id"`
	Admin      sealed     `json:"admin"`
	Status     string     `json:"status"`
	Error      string     `json:"error,omitempty"`
	LastSyncAt *time.Time `json:"last_sync_at,omitempty"`
	// Applied fingerprints the bucket settings last written to it.
	Applied string `json:"applied,omitempty"`
	// Read: it serves reads for applications near it (WP4b). ReadError is why a read key of it
	// failed verification; it clears when verification passes.
	Read      bool   `json:"read,omitempty"`
	ReadError string `json:"read_error,omitempty"`
	// Recover marks a former primary: its writes not pushed before it went offline are copied
	// back to the primary before it is brought up to date.
	Recover bool `json:"recover,omitempty"`
	// RecoverSince bounds that copy-back to objects written shortly before the node was lost:
	// an older object the primary lacks was pushed and then deleted, and must not come back.
	RecoverSince *time.Time `json:"recover_since,omitempty"`
}

type Connection struct {
	Endpoint, Region, AccessKey, SecretKey string
	Transport                              http.RoundTripper
}

// Client uses standard S3 calls for data and VaultS3's administrative API for identities and,
// on a clustered member, for cluster membership.
type Client interface {
	ClusterAdmin
	Verify(context.Context) error
	Buckets(context.Context) ([]string, error)
	CreateBucket(context.Context, string) error
	DeleteBucket(context.Context, string) error
	Settings(context.Context, string, BucketSettings) error
	ReadSettings(context.Context, string) (BucketSettings, error)
	List(context.Context, string, string, string, int, bool) (*ObjectPage, error)
	Stat(context.Context, string, string) (Object, error)
	Read(context.Context, string, string) (io.ReadCloser, error)
	Write(context.Context, string, Object, io.Reader) error
	Delete(context.Context, string, string) error
	Presign(context.Context, string, string, PresignInput) (string, error)
	Grant(context.Context, string, string, string, string) (credential, error)
	Revoke(context.Context, string, string, string) error
}
