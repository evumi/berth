// Package core holds the domain types shared by the panel, the agent and the API.
// It has no dependencies beyond the standard library.
package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Sentinel errors. Store implementations return these (wrapped is fine) so the API layer can
// map them in one place.
var (
	ErrNotFound      = errors.New("not found")
	ErrConflict      = errors.New("conflict")
	ErrInvalid       = errors.New("invalid")
	ErrForbidden     = errors.New("forbidden")
	ErrUnauthorized  = errors.New("unauthorized")
	ErrQuotaExceeded = errors.New("quota exceeded")
	// ErrServicePaused: nothing is built or started for a paused service (it is a conflict
	// with the service's state, so errors.Is(err, ErrConflict) holds too).
	ErrServicePaused = fmt.Errorf("the service is paused: %w", ErrConflict)
)

// Role, AccessScope and capability predicates live in rbac.go.

type User struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	Name         string    `json:"name"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
}

type Org struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	// Quotas; zero means the platform default.
	MaxServices         int `json:"max_services"`
	MaxMemoryMB         int `json:"max_memory_mb"`
	MaxCPUMilli         int `json:"max_cpu_milli"`
	MaxPreviews         int `json:"max_previews"`
	MaxStaticSites      int `json:"max_static_sites"`
	MaxStaticMB         int `json:"max_static_mb"`
	MaxPublicPorts      int `json:"max_public_ports"`
	MaxSandboxes        int `json:"max_sandboxes"`
	MaxSandboxCPUMilli  int `json:"max_sandbox_cpu_milli"`
	MaxSandboxMemoryMB  int `json:"max_sandbox_memory_mb"`
	MaxPausedSandboxes  int `json:"max_paused_sandboxes"`
	MaxSandboxStorageGB int `json:"max_sandbox_storage_gb"`
	// TerminalForMembers lets members (not only owners) open terminals into containers.
	TerminalForMembers bool `json:"terminal_for_members"`
	// DemoSandboxExempt lifts demo mode's sandbox limits for this org (platform admin only).
	DemoSandboxExempt bool `json:"demo_sandbox_exempt"`
}

type Membership struct {
	OrgID       string      `json:"org_id"`
	UserID      string      `json:"user_id"`
	Role        Role        `json:"role"`
	AccessScope AccessScope `json:"access_scope"`
	CreatedAt   time.Time   `json:"created_at"`
}

type Project struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Preview settings (P1).
	PreviewsEnabled  bool `json:"previews_enabled"`
	PreviewIdleHours int  `json:"preview_idle_hours"`
	// Deployment protection and the preview toolbar (ARCHITECTURE "Preview protection and
	// toolbar"). New projects get DefaultProtection and DefaultToolbar.
	Protection Protection      `json:"protection"`
	Toolbar    ToolbarSettings `json:"toolbar"`
	// Deleting: the project is being deleted (tombstone, see Service.Deleting); no service or
	// environment is created in it any more.
	Deleting bool `json:"deleting,omitempty"`
	// DemoProtected marks a showcase project in demo mode: skipped by the demo TTL sweeper and
	// read-only for non-platform-admins. Written by SetProjectDemoProtected only.
	DemoProtected bool `json:"demo_protected,omitempty"`
}

// Protection says which environments need a Berth login of an org member (or a share link).
type Protection struct {
	Previews   bool `json:"previews"`
	Production bool `json:"production"`
	// ForwardUser adds X-Berth-User (the visitor's email) to requests the app receives.
	ForwardUser bool `json:"forward_user"`
}

// ToolbarSettings says where the edge injects the preview toolbar into HTML pages.
type ToolbarSettings struct {
	Previews   bool `json:"previews"`
	Production bool `json:"production"`
}

var (
	DefaultProtection = Protection{Previews: true}
	DefaultToolbar    = ToolbarSettings{Previews: true}
)

// Protected reports whether environments of this kind need a login.
func (p *Project) Protected(kind EnvKind) bool {
	if kind == EnvProduction {
		return p.Protection.Production
	}
	return p.Protection.Previews
}

// ToolbarOn reports whether environments of this kind get the toolbar.
func (p *Project) ToolbarOn(kind EnvKind) bool {
	if kind == EnvProduction {
		return p.Toolbar.Production
	}
	return p.Toolbar.Previews
}

// ShareLink lets anyone holding its URL into one protected environment until it expires or is
// revoked. The signed token is returned once, at creation, and never stored.
type ShareLink struct {
	ID             string     `json:"id"`
	OrgID          string     `json:"org_id"`
	EnvironmentID  string     `json:"environment_id"`
	Host           string     `json:"host"`
	CreatedBy      string     `json:"created_by"`
	CreatedByEmail string     `json:"created_by_email,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
}

type EnvKind string

const (
	EnvProduction EnvKind = "production"
	EnvPreview    EnvKind = "preview"
)

type EnvStatus string

const (
	EnvActive    EnvStatus = "active"
	EnvSleeping  EnvStatus = "sleeping"
	EnvArchiving EnvStatus = "archiving"        // idle cleanup is pending, including offline nodes
	EnvArchived  EnvStatus = "archived"         // data removed; explicit resume recreates the preview
	EnvPending   EnvStatus = "pending_approval" // fork PR waiting for a member
	EnvDeleted   EnvStatus = "deleted"
)

// RemovesData marks environments whose containers and data must be reclaimed.
func (s EnvStatus) RemovesData() bool {
	return s == EnvDeleted || s == EnvArchiving || s == EnvArchived
}

type Environment struct {
	// CapabilityScope marks the durable preview resource host, never a PR deployment.
	CapabilityScope bool      `json:"capability_scope,omitempty"`
	ID              string    `json:"id"`
	DNSCode         string    `json:"dns_code,omitempty"` // immutable DNS identity, separate from storage IDs
	OrgID           string    `json:"org_id"`
	ProjectID       string    `json:"project_id"`
	Kind            EnvKind   `json:"kind"`
	Name            string    `json:"name"` // "production", "pr-123" or "pr-123-<repo>" (see previews.EnvName)
	Status          EnvStatus `json:"status"`
	// Preview only.
	PRNumber int `json:"pr_number,omitempty"`
	// PRRepoID is the GitHub id of the pull request's base repository: preview environments
	// are keyed by (project, repository, PR number), since two repositories of one project
	// have their own PR numbers.
	PRRepoID int64 `json:"pr_repo_id,omitempty"`
	// PRConnectionID is the Git connection of the pull request's repository (GitLab, Gitea);
	// empty for GitHub. Repository ids are unique only within one connection.
	PRConnectionID string    `json:"pr_connection_id,omitempty"`
	Branch         string    `json:"branch,omitempty"`
	HeadSHA        string    `json:"head_sha,omitempty"`
	FromFork       bool      `json:"from_fork,omitempty"`
	LastActive     time.Time `json:"last_active,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

type SourceType string

const (
	SourceStatic   SourceType = "static"
	SourceGit      SourceType = "git"
	SourceImage    SourceType = "image"
	SourceCompose  SourceType = "compose"  // P2: one service of a compose file
	SourceDatabase SourceType = "database" // P2
	SourceWorker   SourceType = "worker"   // project functions: an editor snapshot, or a Git app (RepoURL set)
)

type Strategy string

const (
	StrategyBlueGreen Strategy = "bluegreen"
	StrategyRolling   Strategy = "rolling"
	StrategyCanary    Strategy = "canary"
	StrategyRecreate  Strategy = "recreate"
)

// Source describes where a service's code or image comes from. Only the fields for Type are set.
type Source struct {
	Type SourceType `json:"type"`
	// git
	RepoURL        string `json:"repo_url,omitempty"` // https URL
	Branch         string `json:"branch,omitempty"`
	Subdir         string `json:"subdir,omitempty"`
	DockerfilePath string `json:"dockerfile_path,omitempty"` // empty: auto (Dockerfile if present, else Railpack)
	GitHubRepoID   int64  `json:"github_repo_id,omitempty"`  // P1, set when connected through the GitHub App
	// GitConnectionID and GitRepoID connect the service through an org's GitLab or Gitea
	// connection: the repository is the provider's numeric id within that connection.
	// Server-checked like GitHubRepoID; never both set.
	GitConnectionID string `json:"git_connection_id,omitempty"`
	GitRepoID       int64  `json:"git_repo_id,omitempty"`
	// image
	Image                string `json:"image,omitempty"`
	RegistryCredentialID string `json:"registry_credential_id,omitempty"`
	// database (P2)
	DatabaseKind     string `json:"database_kind,omitempty"` // postgres | mysql | redis | mongodb | libsql
	DatabaseVersion  string `json:"database_version,omitempty"`
	DatabasePoolMode string `json:"database_pool_mode,omitempty"` // postgres only: transaction (default) | session
	// DatabaseCustomImage: Image is the user's own image (built on DatabaseVersion's official
	// image) instead of that version's pinned one; RegistryCredentialID may pull it.
	DatabaseCustomImage bool `json:"database_custom_image,omitempty"`
	// DatabaseDataDir is the PGDATA the panel sets on a PostgreSQL database created with the
	// version catalog; server-owned. "" (a database from before) honours a PGDATA variable
	// under the data mount, which older databases may rely on.
	DatabaseDataDir string `json:"database_data_dir,omitempty"`
	// compose (P2)
	ComposeFile    string `json:"compose_file,omitempty"`
	ComposeService string `json:"compose_service,omitempty"`
}

// Repo is the connected repository of a git source (zero when not connected).
func (s Source) Repo() RepoRef {
	if s.GitConnectionID != "" {
		return RepoRef{Connection: s.GitConnectionID, ID: s.GitRepoID}
	}
	return RepoRef{ID: s.GitHubRepoID}
}

// PRRepo is the repository of a preview's pull request (zero when not known).
func (e Environment) PRRepo() RepoRef {
	return RepoRef{Connection: e.PRConnectionID, ID: e.PRRepoID}
}

// RepoRef locates a connected repository: GitHub's global repository id (Connection empty), or
// a provider's repository id within one GitLab or Gitea connection.
type RepoRef struct {
	Connection string `json:"connection_id,omitempty"`
	ID         int64  `json:"id"`
}

func (r RepoRef) IsZero() bool { return r.ID == 0 }

// WorkerApp reports a full-stack Worker: built from its Git repository (RepoURL, Branch, Subdir,
// GitHubRepoID as for git) and berth.json's "worker" section instead of an editor snapshot.
func (s Source) WorkerApp() bool { return s.Type == SourceWorker && s.RepoURL != "" }

type HealthCheck struct {
	Path string `json:"path,omitempty"` // http: empty is a TCP connect
	// GRPCService is the service name a grpc service's grpc.health.v1 check asks about; empty:
	// the server as a whole.
	GRPCService string `json:"grpc_service,omitempty"`
	// Command is a background service's liveness check: an argv the container runs as its
	// Docker HEALTHCHECK in exec form (never through a shell). Empty: the container running is
	// its liveness.
	Command          []string `json:"command,omitempty"`
	IntervalSeconds  int      `json:"interval_seconds"`
	TimeoutSeconds   int      `json:"timeout_seconds"`
	HealthyThreshold int      `json:"healthy_threshold"`
	StartTimeoutSecs int      `json:"start_timeout_seconds"`
}

type Resources struct {
	CPUMilli        int `json:"cpu_milli"`         // 1000 = 1 CPU
	CPURequestMilli int `json:"cpu_request_milli"` // 0: automatic reservation, capped by CPU limit
	MemoryMB        int `json:"memory_mb"`
	// MemoryRequestMB is the memory reservation: what placement looks for free and what quotas and
	// capacity count. 0: MemoryMB. MemoryMB stays the container's hard limit. A service's value is
	// at least MinMemoryRequest of its limit, so a quota still bounds what a team can use. A
	// proxy instance's reservation is derived from its kind (databases.ProxyAllocation).
	MemoryRequestMB int `json:"memory_request_mb"`
	// MemoryPriority decides which containers the kernel kills first when a node (not one
	// container) runs out of memory; empty: automatic (OOMScoreAdj).
	MemoryPriority MemoryPriority `json:"memory_priority,omitempty"`
}

// MemoryRequestShare bounds overcommit: a service's memory limit is at most this many times its
// reservation.
const MemoryRequestShare = 4

// MinMemoryRequest is the smallest explicit reservation for a memory limit.
func MinMemoryRequest(limitMB int) int {
	return (limitMB + MemoryRequestShare - 1) / MemoryRequestShare
}

// MemoryRequest is the memory reservation: MemoryRequestMB, capped by the limit, else MemoryMB.
func (r Resources) MemoryRequest() int {
	if r.MemoryRequestMB > 0 && (r.MemoryMB <= 0 || r.MemoryRequestMB < r.MemoryMB) {
		return r.MemoryRequestMB
	}
	return r.MemoryMB
}

// CPURequest is the placement reservation. Older services reserve up to 100m while
// retaining their CPU hard limit; idle services can share a node without losing bursts.
func (r Resources) CPURequest() int {
	if r.CPURequestMilli > 0 {
		return r.CPURequestMilli
	}
	limit := r.CPUMilli
	if limit <= 0 {
		limit = 1000
	}
	return min(100, limit)
}

// ServiceKind is the protocol a service serves (ARCHITECTURE "Service kinds"). It is not a
// Worker (Source.Type worker), which is an HTTP service built from JavaScript.
type ServiceKind string

const (
	// ServiceHTTP is the default: HTTP/1.1 behind Traefik, HTTP health checks, domains.
	ServiceHTTP ServiceKind = "http"
	// ServiceGRPC is served over HTTP/2 with TLS at the ingress and h2c to the container, and is
	// health checked with grpc.health.v1.
	ServiceGRPC ServiceKind = "grpc"
	// ServiceBackground runs without a port, domains or ingress: queue consumers and other
	// processes nothing connects to. Its liveness is the container running, or Health.Command.
	ServiceBackground ServiceKind = "background"
	// ServiceKindStatic serves pre-built static assets directly from the ingress edge proxy
	// with zero running containers.
	ServiceKindStatic ServiceKind = "static"
	// ServiceStatic is an alias for ServiceKindStatic matching the other ServiceKind constants.
	ServiceStatic = ServiceKindStatic
)

// ValidServiceKind reports whether k is a known kind (the empty kind is not: Defaults sets it).
func ValidServiceKind(k ServiceKind) bool {
	return k == ServiceHTTP || k == ServiceGRPC || k == ServiceBackground || k == ServiceKindStatic
}

type Service struct {
	// DNSLabel is allocated by the store and never changes with display names or slugs.
	DNSLabel string `json:"-"`
	// OwnerServiceID is set at creation for resources deleted with their owning service.
	OwnerServiceID string        `json:"owner_service_id,omitempty"`
	ID             string        `json:"id"`
	OrgID          string        `json:"org_id"`
	ProjectID      string        `json:"project_id"`
	Slug           string        `json:"slug"`
	Name           string        `json:"name"`
	Source         Source        `json:"source"`
	Kind           ServiceKind   `json:"kind"` // http (default) | grpc | background | static
	Static         *StaticConfig `json:"static,omitempty"`
	Port           int           `json:"port"` // container port; 0 = not exposed (worker / internal / static)
	// ExtraPorts lists up to 4 additional internal container ports published on the backend
	// address (e.g. OTLP 4317/4318 on a Grafana LGTM/Jaeger/VictoriaTraces service).
	ExtraPorts []int `json:"extra_ports,omitempty"`
	Public     bool  `json:"public"`
	Replicas   int   `json:"replicas"`
	// Autoscale, when set, moves Replicas between its bounds in production (autoscale.go).
	Autoscale *Autoscale `json:"autoscale,omitempty"`
	// ScaleToZero configures automatic idle sleep and on-demand HTTP wake for stateless HTTP services.
	ScaleToZero *ScaleToZero `json:"scale_to_zero,omitempty"`
	// OTel configures OpenTelemetry ingestion and env injection (docs/proposals/service-otel.md).
	OTel      *ServiceOTel `json:"otel,omitempty"`
	Strategy  Strategy     `json:"strategy"`
	Canary    int          `json:"canary_percent,omitempty"`
	Health    HealthCheck  `json:"health"`
	Resources Resources    `json:"resources"`
	DrainSecs int          `json:"drain_seconds"`
	StopGrace int          `json:"stop_grace_seconds"`
	Command   []string     `json:"command,omitempty"`
	// User is the container's run-as user: uid[:gid] or names the image defines (core.ValidRunUser).
	// Empty runs the image's USER.
	User string `json:"user,omitempty"`
	// Entrypoint is the container's entrypoint as an argv (never a shell string); Command is its
	// arguments. Empty: the image's entrypoint and, without a Command, its default command.
	Entrypoint []string `json:"entrypoint,omitempty"`
	Stateful   bool     `json:"stateful"` // forces recreate, never two copies
	Volumes    []Volume `json:"volumes,omitempty"`
	// VolumeOverlap: the app tolerates two copies mounting its volumes at the same time (uploads,
	// caches), so it deploys without downtime instead of as a stateful recreate. Every copy still
	// runs on the node that holds the volumes. Never allowed for database services.
	VolumeOverlap bool `json:"volume_overlap"`
	// DuckDB marks one of the service's volumes as an embedded DuckDB database
	// (internal/panel/duckdb). DuckDB.Writer decides how its writers take turns.
	DuckDB *DuckDB `json:"duckdb,omitempty"`
	// InstanceAddressing gives every instance its own address, reachable from every node, in
	// BERTH_INSTANCE_HOST: for apps whose instances call each other (a lease holder's peers).
	// A DuckDB lease-v1 service always has it.
	InstanceAddressing bool `json:"instance_addressing,omitempty"`
	// DeploymentRegions is an ordered allow-list of node regions for every placement of the
	// service (ARCHITECTURE §10 "Deployment regions"). Empty is Auto: no region constraint.
	DeploymentRegions []string `json:"deployment_regions"`
	// Build chooses where a Git service's image is built (build.go).
	Build Build `json:"build"`
	// ProductionDeploy is what a push to the service's branch does in production: "auto"
	// (deploy it) or "manual" (record the commit; a member deploys it). Previews are automatic.
	ProductionDeploy string `json:"production_deploy"`
	// Integration marks a service that an integration manages ("evumi" or ""). It decides whether
	// production gets the enrollment variable.
	Integration string    `json:"integration,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	// CreatedDatabaseKind is the database kind the service was created as ("" for anything
	// else). The store sets it on insert and never changes it; the credential reveal (AGENTS.md
	// rule 3) requires it to equal Source.DatabaseKind, so a service whose source was turned
	// into a database never reveals its own variables. Not part of the API.
	CreatedDatabaseKind string `json:"-"`
	// Deleting is the tombstone of a delete in progress (or interrupted by a crash, which the
	// orchestrator finishes at startup): no deployment is created or started for it any more.
	// The store sets it (MarkServiceDeleting); UpdateService never writes it.
	Deleting bool `json:"deleting,omitempty"`
	// Paused: a member stopped the service (ARCHITECTURE "Pausing a service"). Its containers
	// are stopped and removed in every environment while its configuration, variables,
	// domains, volumes and deployment history stay; nothing is built or started for it until
	// it is resumed. The store sets both fields (SetServicePaused); UpdateService never
	// writes them.
	Paused   bool      `json:"paused"`
	PausedAt time.Time `json:"paused_at,omitzero"`
	// Sleeping: an idle Scale-to-Zero service whose production containers are stopped and
	// whose public hostnames route to the panel's auto-wake handler. The store sets SleepingAt
	// via SetServiceSleeping and LastActiveAt via UpdateServiceLastActive; UpdateService never writes them.
	Sleeping     bool      `json:"sleeping,omitempty"`
	SleepingAt   time.Time `json:"sleeping_at,omitzero"`
	LastActiveAt time.Time `json:"last_active_at,omitzero"`
	// Platform marks a service the platform runs for the project (PlatformValkey: the Valkey
	// behind the kv, queues and alarms capabilities). It is set on insert and never changed.
	// Other than D2, these services are hidden from service CRUD. D2 is visible and runs
	// in previews like a normal database service. Not part of the API.
	Platform string `json:"-"`
}

// PlatformValkey is Service.Platform of a project's platform-managed Valkey.
const PlatformValkey = "valkey"

// PlatformD2 marks a project's D2 libSQL database. Unlike the other platform services it runs
// in every environment, previews included, so a preview gets its own empty database that is
// torn down with the preview.
const PlatformD2 = "d2"

// PlatformStorage marks a managed object store. Its resources count towards tenant quotas.
const PlatformStorage = "storage"

// Project capabilities (opt-in per project, ARCHITECTURE "Project capabilities and Valkey").
const (
	CapabilityCron      = "cron"
	CapabilityKV        = "kv"
	CapabilityQueues    = "queues"
	CapabilityAlarms    = "alarms"
	CapabilityStorage   = "storage"
	CapabilityAnalytics = "analytics"
	CapabilityOTel      = "otel"
)

// Capabilities lists every capability in a stable order.
var Capabilities = []string{CapabilityCron, CapabilityKV, CapabilityQueues, CapabilityAlarms, CapabilityStorage, CapabilityAnalytics, CapabilityOTel}

// ValkeyBacked reports whether the capability needs the project's Valkey.
func ValkeyBacked(name string) bool {
	return name == CapabilityKV || name == CapabilityQueues || name == CapabilityAlarms
}

// CreatedAsDatabase reports whether s was created as the database it is now.
func (s *Service) CreatedAsDatabase() bool {
	return s.Source.Type == SourceDatabase && s.CreatedDatabaseKind != "" && s.CreatedDatabaseKind == s.Source.DatabaseKind
}

// IsWeb reports whether s is a public web service: analytics can only track those.
func (s *Service) IsWeb() bool {
	return s.Source.Type != SourceDatabase && s.Source.Type != SourceWorker &&
		(s.Port > 0 || s.Kind == ServiceKindStatic) && s.Public && s.Platform == ""
}

// Volume is a named Docker volume owned by the service. Host paths are never allowed.
type Volume struct {
	Name      string `json:"name"`
	MountPath string `json:"mount_path"`
	// SizeGB is a database volume's size threshold (0: none). Docker local volumes cannot
	// enforce a size, so it is compared with measured usage and never enforced.
	SizeGB int `json:"size_gb,omitempty"`
	// FromService, when set, makes this entry a mount of the volume Name of another service of
	// the same project (its owner), in the same environment: both run on the owner's node and
	// mount one engine volume, named for the owner (volume_share.go, ARCHITECTURE "Shared volumes").
	FromService string `json:"from_service,omitempty"`
}

// DuckDB storage backends.
const (
	DuckDBStorageLocal = "local"
	DuckDBStorageR2    = "r2"
)

// DuckDB is a service's embedded DuckDB database: files in the volume at MountPath, or, with
// Storage r2, a writable database in an S3-compatible bucket (the duckdb_object_storage
// extension) that keeps only locks, state and spill files in the volume. Only non-secret
// settings live here; the bucket credentials are ordinary service variables.
type DuckDB struct {
	MountPath string    `json:"mount_path"`
	Storage   string    `json:"storage"`
	R2        *DuckDBR2 `json:"r2,omitempty"`
	// Writer is the ownership protocol the image declares in its dev.berth.duckdb.writer label
	// (duckdb.WriterHandoff, duckdb.WriterLease); "" is a single writer, one copy at a time.
	Writer string `json:"writer,omitempty"`
}

// DuckDBR2 is the bucket of a DuckDB database with Storage r2.
type DuckDBR2 struct {
	Bucket   string `json:"bucket"`
	Endpoint string `json:"endpoint"` // host[:port], no scheme
	Region   string `json:"region"`
	Prefix   string `json:"prefix"`
}

// Defaults fills zero fields with platform defaults.
func (s *Service) Defaults() {
	if s.Kind == "" {
		s.Kind = ServiceHTTP
	}
	if s.Kind == ServiceKindStatic {
		if s.Static == nil {
			s.Static = DefaultStaticConfig()
		} else {
			s.Static.Defaults()
		}
	}
	if s.ProductionDeploy == "" {
		s.ProductionDeploy = ProductionDeployAuto
	}
	if s.Replicas == 0 {
		s.Replicas = 1
	}
	if s.Strategy == "" {
		s.Strategy = StrategyBlueGreen
	}
	// A service with volumes is stateful (one copy at a time) unless it declares that two copies
	// may share them. volume_overlap without volumes means nothing and changes nothing.
	switch {
	case len(s.Volumes) == 0:
	case s.VolumeOverlap && s.Source.Type != SourceDatabase:
		s.Stateful = false
	default:
		s.Stateful = true
	}
	if s.Stateful {
		s.Strategy = StrategyRecreate
	}
	if s.Health.IntervalSeconds == 0 {
		s.Health.IntervalSeconds = 2
	}
	if s.Health.TimeoutSeconds == 0 {
		s.Health.TimeoutSeconds = 2
	}
	if s.Health.HealthyThreshold == 0 {
		s.Health.HealthyThreshold = 2
	}
	if s.Health.StartTimeoutSecs == 0 {
		s.Health.StartTimeoutSecs = 120
	}
	if s.Resources.CPUMilli == 0 {
		s.Resources.CPUMilli = 1000
	}
	if s.Resources.MemoryMB == 0 {
		s.Resources.MemoryMB = 512
	}
	if s.DrainSecs == 0 {
		s.DrainSecs = 30
	}
	if s.StopGrace == 0 {
		// Stateful apps flush journals and indexes on SIGTERM; 10 s cut Graylog's journal short.
		if len(s.Volumes) > 0 {
			s.StopGrace = DefaultStopGraceVolumes
		} else {
			s.StopGrace = DefaultStopGrace
		}
	}
}

// Stop grace defaults in seconds: services with a volume get Kubernetes' default.
const (
	DefaultStopGrace        = 10
	DefaultStopGraceVolumes = 30
)

type DeployStatus string

const (
	DeployQueued     DeployStatus = "queued"
	DeployBuilding   DeployStatus = "building"
	DeployStaging    DeployStatus = "staging"
	DeployStarting   DeployStatus = "starting"
	DeployHealthy    DeployStatus = "healthy"
	DeploySwitching  DeployStatus = "switching"
	DeployLive       DeployStatus = "live"
	DeployFailed     DeployStatus = "failed"
	DeployRolledBack DeployStatus = "rolled_back"
	DeploySuperseded DeployStatus = "superseded"
	DeployCancelled  DeployStatus = "cancelled"
	// A remote build (Service.Build executor github_actions): dispatching the workflow, waiting
	// for a runner to pick it up, building (DeployBuilding) and the image reported and verified.
	DeployDispatching   DeployStatus = "dispatching"
	DeployWaitingRunner DeployStatus = "waiting_runner"
	DeployArtifactReady DeployStatus = "artifact_ready"
)

// PreStart reports whether the deployment is queued or producing its image: nothing of it runs
// yet, so a cancel needs no cleanup on nodes.
func (s DeployStatus) PreStart() bool {
	switch s {
	case DeployQueued, DeployDispatching, DeployWaitingRunner, DeployBuilding, DeployArtifactReady, DeployStaging:
		return true
	}
	return false
}

// Terminal reports whether no further transition happens.
func (s DeployStatus) Terminal() bool {
	switch s {
	case DeployLive, DeployFailed, DeployRolledBack, DeploySuperseded, DeployCancelled:
		return true
	}
	return false
}

type Deployment struct {
	ID            string       `json:"id"`
	OrgID         string       `json:"org_id"`
	ProjectID     string       `json:"project_id"`
	ServiceID     string       `json:"service_id"`
	EnvironmentID string       `json:"environment_id"`
	Status        DeployStatus `json:"status"`
	// Trigger: manual | push | pr | rollback | promote | webhook | config | wake | migrate |
	// scale | resume | restart-retry | upload | cli | mcp | fork | sandbox.
	// See IsRelease for policy checks.
	Trigger       string `json:"trigger"`
	CommitSHA     string `json:"commit_sha,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`
	Image         string `json:"image,omitempty"`
	// ImageArch is the architecture a Berth build produced Image for (amd64, arm64). "":
	// unknown or a registry image (assumed multi-arch), placed on any worker.
	ImageArch  string `json:"image_arch,omitempty"`
	RollbackOf string `json:"rollback_of,omitempty"` // deployment id whose image is reused
	// BuildExecutor is the Service.Build executor the deployment was queued with ("" = berth,
	// or no build). Fixed at creation, so a settings change never moves a build in flight.
	BuildExecutor string    `json:"build_executor,omitempty"`
	Error         string    `json:"error,omitempty"` // human readable, no secrets
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	FinishedAt    time.Time `json:"finished_at,omitempty"`
	// LogsPruned: the build log and timeline were deleted by log retention; the row stays.
	LogsPruned bool `json:"logs_pruned"`
	// Writer is the DuckDB writer protocol the agent verified on this deployment's image ("" =
	// none verified). A later deployment overlaps this one's instances only under the same one.
	Writer string `json:"writer,omitempty"`
	// OverrideReason is set when an owner released past a freeze or the required approvals;
	// it is what they gave as the reason.
	OverrideReason string `json:"override_reason,omitempty"`
	// AwaitingApproval: the deployment is queued but held by its project's release policy
	// until enough approvers accepted it (since AwaitingSince). It stays queued, so everything
	// that cancels or supersedes a queued deployment applies to it unchanged; the orchestrator
	// just does not pick it up.
	AwaitingApproval bool      `json:"awaiting_approval,omitempty"`
	AwaitingSince    time.Time `json:"awaiting_since,omitzero"`
	// Static site bundle metadata (Kind == ServiceKindStatic).
	StaticBundleID       string               `json:"static_bundle_id,omitempty"`
	StaticBundleSHA256   string               `json:"static_bundle_sha256,omitempty"`
	StaticBundleSize     int64                `json:"static_bundle_size,omitempty"`
	StaticFileCount      int                  `json:"static_file_count,omitempty"`
	StaticStorageBackend StaticStorageBackend `json:"static_storage_backend,omitempty"`
	StaticStorageKey     string               `json:"-"`
	StaticRulesJSON      string               `json:"-"`
}

// DeployEvent is one line of a deployment's timeline.
type DeployEvent struct {
	DeploymentID string       `json:"deployment_id"`
	At           time.Time    `json:"at"`
	Status       DeployStatus `json:"status,omitempty"`
	Message      string       `json:"message"`
}

type InstanceState string

const (
	InstanceStarting InstanceState = "starting"
	InstanceHealthy  InstanceState = "healthy"
	InstanceDraining InstanceState = "draining"
	InstanceStopped  InstanceState = "stopped"
	InstanceFailed   InstanceState = "failed"
)

// Instance is one running container of a deployment.
type Instance struct {
	// DNSCode records the aliases requested when this container was created; empty on legacy instances.
	DNSCode         string `json:"-"`
	ServiceDNSLabel string `json:"-"`
	ID              string `json:"id"`
	OrgID           string `json:"org_id"`
	DeploymentID    string `json:"deployment_id"`
	ServiceID       string `json:"service_id"`
	EnvironmentID   string `json:"environment_id"`
	NodeID          string `json:"node_id"`
	ContainerID     string `json:"container_id"`
	BackendAddr     string `json:"backend_addr"` // host:port the ingress dials
	// ExtraBackends are the published addresses of further container ports (container port ->
	// host:port): a D2 member's replication port, which other nodes reach east-west.
	ExtraBackends map[int]string `json:"extra_backends,omitempty"`
	State         InstanceState  `json:"state"`
	Weight        int            `json:"weight"`              // routing weight, 0 = not routed
	Resources     *Resources     `json:"resources,omitempty"` // immutable allocation at creation; nil for legacy instances
	// Member is the database cluster member the instance runs (its volume and node); 0 for
	// every other service.
	Member int `json:"member,omitempty"`
	// Kind is the service kind the container was created as. Routing and health checks follow
	// it rather than the service row, so a kind edit changes nothing until a deployment
	// replaces the instance ("" on rows from before kinds: http).
	Kind ServiceKind `json:"kind,omitempty"`
	// Healthcheck: Berth set the container's Docker HEALTHCHECK (a background service's
	// health.command), so its Docker health status is the instance's liveness.
	Healthcheck bool `json:"healthcheck,omitempty"`
	// GRPCService is the health.grpc_service a grpc instance is probed with, fixed at creation
	// like Kind: a wrong name edited in later never fails (and restarts) running instances.
	GRPCService string `json:"grpc_service,omitempty"`
	// HealthReason is why a serving instance is not healthy right now (its runtime probe
	// failed and its traffic was withdrawn, its restart budget is spent, its container was
	// stopped outside Berth). Empty: nothing is wrong. State stays healthy while it is set;
	// the console shows the instance as unhealthy with this text.
	HealthReason string    `json:"health_reason,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// ServiceKind is the kind the instance was created as (http for rows from before kinds).
func (i Instance) ServiceKind() ServiceKind {
	if i.Kind == "" {
		return ServiceHTTP
	}
	return i.Kind
}

// DBRole is a database cluster member's replication role.
type DBRole string

const (
	DBPrimary DBRole = "primary"
	DBReplica DBRole = "replica"
	// DBSyncing is a new member copying the primary's data; it serves nothing yet.
	DBSyncing DBRole = "syncing"
)

// DBMember is one stable slot of a clustered database in an environment: its own volume on one
// node, kept across deployments (containers come and go, the member and its data stay). Exactly
// one member of a cluster is the primary.
type DBMember struct {
	PromotionPending bool      `json:"promotion_pending,omitempty"`
	OrgID            string    `json:"org_id"`
	ServiceID        string    `json:"service_id"`
	EnvironmentID    string    `json:"environment_id"`
	Ordinal          int       `json:"ordinal"`
	NodeID           string    `json:"node_id"`
	Role             DBRole    `json:"role"`
	CreatedAt        time.Time `json:"created_at"`
}

type Variable struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"org_id"`
	ProjectID     string    `json:"project_id"`
	EnvironmentID string    `json:"environment_id"`
	ServiceID     string    `json:"service_id,omitempty"` // empty: all services of the env
	Key           string    `json:"key"`
	Ciphertext    []byte    `json:"-"`
	Nonce         []byte    `json:"-"`
	Last4         string    `json:"last4"`
	BuildTime     bool      `json:"build_time"` // also available as a build secret
	UpdatedBy     string    `json:"updated_by,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// OrgVariable is an organization-wide value that services inherit below their environment
// and service variables (service > environment > org). It is encrypted with the org DEK like
// a Variable and leaves the server only as metadata. A service receives it when it is in a
// listed project or is a listed service (both lists empty: every project), and its environment
// class is allowed: production by Production, previews only by Previews (rule 7).
type OrgVariable struct {
	ID         string    `json:"id"`
	OrgID      string    `json:"org_id"`
	Key        string    `json:"key"`
	Ciphertext []byte    `json:"-"`
	Nonce      []byte    `json:"-"`
	Last4      string    `json:"last4"`
	BuildTime  bool      `json:"build_time"`
	Production bool      `json:"production"`
	Previews   bool      `json:"previews"`
	ProjectIDs []string  `json:"project_ids"`
	ServiceIDs []string  `json:"service_ids"`
	UpdatedBy  string    `json:"updated_by,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// AppliesTo reports whether the variable reaches svc in env. Platform and database services
// never inherit org variables: their variables are credentials Berth generates.
func (v *OrgVariable) AppliesTo(env *Environment, svc *Service) bool {
	if env == nil || svc == nil || svc.Platform != "" || svc.Source.Type == SourceDatabase || svc.ProjectID != env.ProjectID {
		return false
	}
	switch env.Kind {
	case EnvProduction:
		if !v.Production {
			return false
		}
	case EnvPreview:
		if !v.Previews {
			return false
		}
	default:
		return false
	}
	if len(v.ProjectIDs) == 0 && len(v.ServiceIDs) == 0 {
		return true
	}
	if slices.Contains(v.ProjectIDs, svc.ProjectID) {
		return true
	}
	return slices.Contains(v.ServiceIDs, svc.ID)
}

type OrgKey struct {
	OrgID      string    `json:"org_id"`
	WrappedDEK []byte    `json:"-"`
	KEKVersion int       `json:"kek_version"`
	CreatedAt  time.Time `json:"created_at"`
}

type Domain struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"org_id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	Hostname      string    `json:"hostname"`
	Generated     bool      `json:"generated"`   // platform-assigned name
	CertStatus    string    `json:"cert_status"` // waiting_dns | pending | issuing | deploying | issued | failed
	CertError     string    `json:"cert_error,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	// StorageBucket maps a public download hostname to one bucket. Empty preserves S3 paths.
	StorageBucket   string `json:"storage_bucket,omitempty"`
	StorageEndpoint bool   `json:"storage_endpoint,omitempty"`
	StorageCustom   bool   `json:"storage_custom,omitempty"` // user-assigned S3 endpoint
	// DNS is the last DNS verification of a custom hostname (ARCHITECTURE §6 "Custom domain
	// DNS"). Nil until the first check; generated names never get one.
	DNS *DomainDNS `json:"dns,omitempty"`
	// DNSAuto is the automatic record setup of a custom hostname through the organization's
	// own DNS provider (ARCHITECTURE "Automatic DNS records for custom domains"). Nil until
	// the first pass; generated names never get one.
	DNSAuto *DomainDNSAuto `json:"dns_auto,omitempty"`
}

// Automatic DNS record statuses of a custom domain (DomainDNSAuto.Status).
const (
	DNSAutoOff          = "off"           // a member turned it off for this domain
	DNSAutoNoProvider   = "no_provider"   // none of the organization's own providers manages the zone
	DNSAutoAmbiguous    = "ambiguous"     // more than one provider manages it with the same zone
	DNSAutoPending      = "pending"       // a provider matches; the records are being written
	DNSAutoCreated      = "created"       // Berth wrote the records and keeps them current
	DNSAutoExisting     = "existing"      // records someone else made already point at Berth
	DNSAutoConflict     = "conflict"      // other records at the name; Berth does not overwrite them
	DNSAutoNoPermission = "no_permission" // the provider refused: no edit right, or no access to the zone
	DNSAutoFailed       = "failed"        // a call failed otherwise; retried automatically
)

// DomainDNSAuto is the outcome of the last automatic record pass of a custom domain. It is
// written by the certificate manager only; messages are safe to show and never hold secrets.
type DomainDNSAuto struct {
	// Off: a member turned automatic records off for this domain (default on).
	Off    bool   `json:"off,omitempty"`
	Status string `json:"status"`
	// Reason refines no_permission: "edit" (the credentials may not change records) or
	// "zone" (they cannot see the zone at all).
	Reason       string `json:"reason,omitempty"`
	ProviderID   string `json:"provider_id,omitempty"`
	ProviderName string `json:"provider_name,omitempty"`
	ProviderKind string `json:"provider_kind,omitempty"`
	Zone         string `json:"zone,omitempty"`
	// Records are the records Berth keeps at the name (created) or found there (existing).
	Records []DomainDNSRecord `json:"records,omitempty"`
	// Conflicts are records at the name that Berth did not create (conflict).
	Conflicts []DomainDNSRecord `json:"conflicts,omitempty"`
	Message   string            `json:"message,omitempty"`
	UpdatedAt time.Time         `json:"updated_at"`
	// VerifiedAt is when the records were last read back from the provider.
	VerifiedAt time.Time `json:"verified_at,omitzero"`
}

// Domain DNS verification statuses. Only DomainDNSValid and DomainDNSProxied let a first
// HTTP-01 certificate order start; renewals of a still valid certificate are never held.
const (
	DomainDNSVerifying    = "verifying"     // not checked yet (new or migrated domain)
	DomainDNSNotFound     = "not_found"     // no A/AAAA answer (NXDOMAIN, no records, dangling CNAME)
	DomainDNSInvalid      = "invalid"       // answers point somewhere that does not reach Berth
	DomainDNSProxyBlocked = "proxy_blocked" // a recognized proxy answers, but not with Berth's challenge
	DomainDNSValid        = "valid"         // reaches an ingress (direct, CNAME target or HTTP proof)
	DomainDNSProxied      = "proxied"       // behind a recognized proxy whose HTTP path reaches Berth
	DomainDNSError        = "error"         // lookups failed (SERVFAIL, timeout)
	DomainDNSExempt       = "exempt"        // DNS-01 certificate: HTTP checks are not needed
)

// DomainDNSRecord is one DNS record: what to create (expected) or what resolvers returned
// (found). Name is relative to the registrable domain ("@" for the apex).
type DomainDNSRecord struct {
	Type  string `json:"type"` // A | AAAA | CNAME
	Name  string `json:"name"`
	Value string `json:"value"`
	Node  string `json:"node,omitempty"` // ingress node name for expected addresses
	// Region is that node's region, and Placement how the node relates to where the service
	// runs ("local", "region", "remote"; "" when not known): set on the targets a service's
	// domain may point to, so the nearest ingress can be told from one in another region.
	Region    string `json:"region,omitempty"`
	Placement string `json:"placement,omitempty"`
}

// DomainDNSWarning is a non-blocking finding (an AAAA lookup failure while A matches, a
// proxy that needs the HTTP challenge path left open, DNS that no longer reaches Berth while a
// certificate is still valid).
type DomainDNSWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DomainDNS is the stored outcome of the last DNS verification. Messages are safe to show and
// never contain secrets.
type DomainDNS struct {
	Status string `json:"status"`
	// Reason is a stable code for clients: nxdomain, no_records, cname_dangling, mismatch,
	// no_ingress, lookup_failed, challenge_blocked, https_redirect, unreachable, wrong_response.
	Reason string `json:"reason,omitempty"`
	// Verification says how a passing check was proven: direct, cname, http_probe, proxy.
	Verification string             `json:"verification,omitempty"`
	Message      string             `json:"message"`
	Apex         bool               `json:"apex"`
	Expected     []DomainDNSRecord  `json:"expected"`
	Found        []DomainDNSRecord  `json:"found"`
	Warnings     []DomainDNSWarning `json:"warnings,omitempty"`
	CheckedAt    time.Time          `json:"checked_at"`
	NextCheckAt  time.Time          `json:"next_check_at"`
}

// Passing reports whether a first certificate order may start.
func (d *DomainDNS) Passing() bool {
	return d != nil && (d.Status == DomainDNSValid || d.Status == DomainDNSProxied)
}

type NodeStatus string

const (
	NodeOnline  NodeStatus = "online"
	NodeOffline NodeStatus = "offline"
	NodePending NodeStatus = "pending"
)

// Container engines a node's agent can drive (Node.ContainerEngine).
const (
	EngineDocker = "docker"
	EnginePodman = "podman"
)

// NodeOfflineState is where taking a node out of service stands.
type NodeOfflineState string

const (
	NodeInService     NodeOfflineState = ""
	NodeOfflineMoving NodeOfflineState = "moving"  // services are moving to other nodes
	NodeOfflineDone   NodeOfflineState = "offline" // no tenant workload or route uses it
	NodeOfflineFailed NodeOfflineState = "failed"  // a move failed; the rest stayed in place
)

type Node struct {
	Region string `json:"region"` // admin-owned deployment region; never overwritten by agents
	// ShortEnvironmentDNS is advertised by Hello, never inferred from a version string.
	ShortServiceDNS     bool       `json:"-"`
	ShortEnvironmentDNS bool       `json:"-"`
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	Status              NodeStatus `json:"status"`
	Ingress             bool       `json:"ingress"`
	IngressPhase        string     `json:"ingress_phase,omitempty"` // admin-owned promotion progress
	IngressError        string     `json:"ingress_error,omitempty"`
	// IngressBackends is the last per-hostname backend verification from this node (ingress
	// manager; GET /nodes/{node}/ingress shows it). Admin-owned, cleared with a rollback or a
	// new promotion. Never written by agents.
	IngressBackends []IngressHostname `json:"-"`
	Worker          bool              `json:"worker"`
	BackendIP       string            `json:"backend_ip"` // 127.0.0.1 single-node, mesh IP in P1
	// PublicIP is what the agent reports: its --public-ip, else a public default-route
	// interface address, else the cloud metadata address.
	PublicIP string `json:"public_ip,omitempty"`
	// PublicAddress is a platform admin's override (IP or DNS name) shown to users as the
	// node's public host (database external access). Empty: PublicIP. Agents never write it.
	PublicAddress string `json:"public_address"`
	MeshRelayed   bool   `json:"mesh_relayed"`
	Runsc         bool   `json:"runsc"`
	Version       string `json:"version"`
	CPUMilli      int    `json:"cpu_milli"`
	MemoryMB      int    `json:"memory_mb"`
	// Warnings are human-readable problems of the node the operator should fix (mesh traffic
	// relayed, container isolation not enforced, no gVisor). Set from Hello and Heartbeats.
	Warnings []string `json:"warnings"`
	// ExternalAllowlist: the agent enforces the allow_cidrs of database external ports
	// (BERTH-EXTERNAL chains, needs root). ExternalPorts counts the ports it publishes.
	ExternalAllowlist      bool   `json:"external_allowlist"`
	ExternalAllowlistError string `json:"external_allowlist_error,omitempty"`
	ExternalPorts          int    `json:"external_ports"`
	// EdgeProxy: an ingress node's edge proxy (preview protection and toolbar) is listening,
	// as its agent last reported. False (older agents, --edge off, port busy): routing sends it
	// no hostname through the edge; protected ones answer 503 there. EdgePort is the edge's
	// loopback listen port (also when it is not running: the port is the agent's), which no
	// database external port may use on this node.
	EdgeProxy bool `json:"edge_proxy"`
	EdgePort  int  `json:"edge_port,omitempty"`
	// ContainerEngine is the engine the agent drives ("docker" or "podman") and EngineVersion
	// its version, from Hello. An agent that predates the fields counts as "docker".
	ContainerEngine string `json:"container_engine"`
	EngineVersion   string `json:"engine_version"`
	// TailscaleVersion is the node's Tailscale client ("1.104.7"), from Hello and Heartbeat.
	// "": none, not readable, or an older agent.
	TailscaleVersion string `json:"tailscale_version"`
	// Arch is the agent's GOARCH from its Hello (amd64, arm64). "": older agent, unknown.
	Arch string `json:"arch"`
	// Builder: the node runs builds and is preferred for them (a Mac mini or NAS at home).
	// With Worker false it runs no workloads; its images then need the registry to run
	// anywhere. Admin-owned like PublicAddress: agents never write it.
	Builder bool `json:"builder"`
	// Cordoned: the node takes no new work (builds, new placements). Work pinned to it (its
	// volumes, a database external port, an image only it holds) still lands, so a cordoned
	// node's stateful services keep deploying in place. Admin-owned.
	Cordoned bool `json:"cordoned"`
	// DatabaseIngress: a platform admin authorized the node to host database external ingress
	// listeners (ARCHITECTURE §14 "Multi-ingress"). Without it no tenant can put a database
	// listener, or squat a port, on the node. Admin-owned: agents never write it.
	DatabaseIngress bool `json:"database_ingress"`
	// Runner: the node may run ephemeral GitHub Actions runners (gVisor sandbox by default).
	// Admin-owned or set by cloud enrollment; agents never write it.
	Runner bool `json:"runner"`
	// DedicatedCI: the node is a dedicated CI-only static host (must have Worker=false and
	// Ingress=false) allowed to run full-Docker CI workloads when the agent also opts in.
	DedicatedCI bool `json:"dedicated_ci"`
	// Ephemeral: cloud-provisioned temporary node managed by internal/panel/machines. Stateful
	// workloads (volumes, databases, external port reservations) are never scheduled here.
	Ephemeral bool `json:"ephemeral"`
	// MachineID links a cloud-provisioned node to its machine_instances row (empty for static nodes).
	MachineID string `json:"machine_id,omitempty"`
	// CostTier orders nodes for cost-first scheduling (0 = free/static preferred, higher = more expensive).
	CostTier int `json:"cost_tier"`
	// OfflineState: a platform admin took the node out of service (POST /nodes/{node}/offline,
	// ARCHITECTURE "Taking a node offline"). Implies Cordoned. Admin-owned: agents never write
	// it. OfflineError is a safe, value-free reason when the state is NodeOfflineFailed.
	OfflineState NodeOfflineState `json:"offline_state"`
	OfflineError string           `json:"offline_error,omitempty"`
	OfflineAt    *time.Time       `json:"offline_at,omitempty"`
	CertSerial   string           `json:"-"`
	LastSeen     time.Time        `json:"last_seen"`
	// CapacityReportedAt records the last Hello with hardware capacity; heartbeats only
	// advance LastSeen. Zero means the report time is unknown (including older rows).
	CapacityReportedAt time.Time `json:"capacity_reported_at"`
	CreatedAt          time.Time `json:"created_at"`
}

type JoinToken struct {
	ID          string    `json:"id"`
	TokenHash   []byte    `json:"-"`
	Ingress     bool      `json:"ingress"`
	Worker      *bool     `json:"worker,omitempty"` // nil defaults to true on enroll
	Builder     bool      `json:"builder,omitempty"`
	Runner      bool      `json:"runner,omitempty"`
	DedicatedCI bool      `json:"dedicated_ci,omitempty"`
	Ephemeral   bool      `json:"ephemeral,omitempty"`
	MachineID   string    `json:"machine_id,omitempty"`
	Region      string    `json:"region,omitempty"`
	CostTier    int       `json:"cost_tier,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	UsedAt      time.Time `json:"used_at,omitempty"`
	CreatedBy   string    `json:"created_by"`
}

type Certificate struct {
	DNSManaged bool      `json:"-"`
	OrgID      string    `json:"-"`
	ProjectID  string    `json:"-"`
	ID         string    `json:"id"`
	Domains    []string  `json:"domains"`
	CertPEM    []byte    `json:"-"`
	KeyCipher  []byte    `json:"-"` // private key encrypted with the KEK
	KeyNonce   []byte    `json:"-"`
	NotAfter   time.Time `json:"not_after"`
	RenewAfter time.Time `json:"renew_after"`
	UpdatedAt  time.Time `json:"updated_at"`
	Purpose    string    `json:"purpose,omitempty"` // "" for routing, "db-external" for database cert
}

type AuditEntry struct {
	ID      string    `json:"id"`
	OrgID   string    `json:"org_id"`
	ActorID string    `json:"actor_id"`
	Action  string    `json:"action"`         // e.g. variable.set, deployment.create, member.add
	Target  string    `json:"target"`         // type:id
	Meta    string    `json:"meta,omitempty"` // JSON, never contains secret values
	At      time.Time `json:"at"`
}

// GitHubInstallation links an org to a GitHub App installation (P1).
type GitHubInstallation struct {
	ID             string    `json:"id"`
	OrgID          string    `json:"org_id"`
	InstallationID int64     `json:"installation_id"`
	AccountLogin   string    `json:"account_login"`
	CreatedAt      time.Time `json:"created_at"`
}

// GitProvider is the kind of a Git connection.
type GitProvider string

const (
	GitProviderGitLab GitProvider = "gitlab"
	GitProviderGitea  GitProvider = "gitea" // Forgejo speaks the same API
)

// GitConnection is an org's link to a GitLab or Gitea instance through an access token. The
// token and webhook secret are sealed with the org's key and never leave the panel except to
// the instance itself (and the token to build agents over mTLS).
type GitConnection struct {
	ID       string      `json:"id"`
	OrgID    string      `json:"org_id"`
	Provider GitProvider `json:"provider"`
	// BaseURL is the instance's https origin, e.g. https://gitlab.com (no trailing slash).
	BaseURL string `json:"base_url"`
	Name    string `json:"name"` // display name; defaults to the host
	// Account is the login the token acts as (a bot user, or GitLab's token bot).
	Account    string `json:"account"`
	TokenLast4 string `json:"token_last4"`
	// TokenExpiresAt is zero when the token does not expire or the instance does not say.
	TokenExpiresAt time.Time `json:"token_expires_at,omitzero"`
	// TokenReminder is the last expiry reminder sent for the token: 0 none, 14 or 3 (days
	// before expiry), -1 expired. Not part of the API.
	TokenReminder int `json:"-"`
	// Status is "ok" or "error" (the last API call failed authentication); Problem says why.
	Status    string    `json:"status"`
	Problem   string    `json:"problem,omitempty"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	// Sealed with secrets.Box.SealOrgSecret (purposes "git-token" and "git-webhook").
	TokenCipher   []byte `json:"-"`
	TokenNonce    []byte `json:"-"`
	WebhookCipher []byte `json:"-"`
	WebhookNonce  []byte `json:"-"`
}

// Host is the connection's host[:port].
func (c GitConnection) Host() string {
	h := strings.TrimPrefix(c.BaseURL, "https://")
	h, _, _ = strings.Cut(h, "/")
	return strings.ToLower(h)
}

// GitRepoHook is the webhook Berth created on a repository of a connection, so it can be
// removed when the last service disconnects.
type GitRepoHook struct {
	OrgID        string    `json:"org_id"`
	ConnectionID string    `json:"connection_id"`
	RepoID       int64     `json:"repo_id"`
	HookID       int64     `json:"hook_id"`
	CreatedAt    time.Time `json:"created_at"`
}

// RemovalKind is what a Removal removes from a node.
type RemovalKind string

const (
	RemoveContainerKind RemovalKind = "container" // ContainerID (stop, then remove)
	RemoveInstanceKind  RemovalKind = "instance"  // every container of InstanceID (a start whose result is unknown)
	RemoveVolumesKind   RemovalKind = "volumes"   // the volumes of ServiceID (in EnvironmentID, or all when "")
	RemoveNetworkKind   RemovalKind = "network"   // the network of EnvironmentID
	RemoveJobKind       RemovalKind = "job"       // the RunJob container of run InstanceID (Cron, predeploy)
)

// Removal is one entry of the durable cleanup queue: something a stop, a delete or a teardown
// still has to remove from a node that could not be reached (or refused, e.g. a volume still in
// use). The panel retries it when the node connects (Hello) and every 30 s while it is
// connected. Containers are removed before volumes and networks.
type Removal struct {
	ID            string      `json:"id"` // deterministic per (kind, node, target): queueing twice is one entry
	OrgID         string      `json:"org_id"`
	NodeID        string      `json:"node_id"`
	Kind          RemovalKind `json:"kind"`
	ContainerID   string      `json:"container_id,omitempty"`
	InstanceID    string      `json:"instance_id,omitempty"`
	ServiceID     string      `json:"service_id,omitempty"`
	EnvironmentID string      `json:"environment_id,omitempty"`
	// To is the state the instance row (InstanceID) gets once its container is stopped.
	To        InstanceState `json:"to,omitempty"`
	Attempts  int           `json:"attempts"`
	LastError string        `json:"last_error,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
}

// RemovalID is the queue key of a removal.
func RemovalID(kind RemovalKind, nodeID string, target ...string) string {
	return string(kind) + ":" + nodeID + ":" + strings.Join(target, ":")
}

// MigrationState is where a ServiceMigration stands.
type MigrationState string

const (
	MigrationMoving MigrationState = "moving"
	MigrationDone   MigrationState = "done"
	MigrationFailed MigrationState = "failed"
)

// Phases of a ServiceMigration, in order. A panel restart reads the last one reached: before
// MigrationSwitched the source still holds the only data, from it on the destination does.
const (
	MigrationStopping = "stopping"
	MigrationCopying  = "copying"
	MigrationSwitched = "switched"
)

// ServiceMigration is one move of a service with volumes to another node: its writers stop, the
// volumes are copied and verified, the volume pin and a deployment switch to the destination
// together. The source volumes stay on the old node until SourceCleanupAt. Taking a node
// offline records the same row for every service whose data it moves (no SourceCleanupAt:
// those source volumes are kept), so a panel restart knows how far each move was.
type ServiceMigration struct {
	ID            string         `json:"id"`
	OrgID         string         `json:"org_id"`
	ServiceID     string         `json:"service_id"`
	EnvironmentID string         `json:"environment_id"`
	FromNodeID    string         `json:"from_node_id"`
	ToNodeID      string         `json:"to_node_id"`
	State         MigrationState `json:"state"`
	Phase         string         `json:"phase"`
	Reason        string         `json:"reason"`
	// Volumes are the Docker volume names copied; after a done move they are what is left on
	// the source node.
	Volumes []string `json:"volumes"`
	// CopiedBytes is how much of the volumes' archives has reached the destination, over all
	// volumes of this move. There is no total: an archive is streamed, not measured first.
	CopiedBytes int64 `json:"copied_bytes"`
	// Dormant: the service ran nothing when the move began (a sleeping preview), so the move
	// stopped nothing and starts nothing. Set when the row is created.
	Dormant bool `json:"dormant"`
	// CreatedBy is the admin who asked for the move; "" for a move made by taking the source
	// node offline.
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	// Zero times are unset: not finished, no cleanup scheduled, source copies still there.
	FinishedAt      time.Time `json:"finished_at"`
	SourceCleanupAt time.Time `json:"source_cleanup_at"`
	SourceRemovedAt time.Time `json:"source_removed_at"`
}
