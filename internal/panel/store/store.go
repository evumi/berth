// Package store defines the panel's persistence contract. The SQLite implementation lives in
// store/sqlite. Tenant data is reachable only through Org(orgID); see AGENTS.md rule 2.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Store is the root. It is safe for concurrent use.
type Store interface {
	// Org returns a view whose every query is constrained to orgID. It does not check that the
	// org exists; the first query returns core.ErrNotFound if it does not.
	Org(orgID string) OrgStore
	// System gives access to non-tenant tables.
	System() SystemStore
	// Tx runs fn in a transaction. The Store passed to fn must be used for all work inside.
	Tx(ctx context.Context, fn func(Store) error) error
	Close() error
}

// BrowserCheckRetention is how long hourly browser check counts are kept.
const BrowserCheckRetention = 90 * 24 * time.Hour

// SystemStore covers platform-wide tables. Callers must never pass tenant input to it without
// first resolving the org through an authenticated membership.
type SystemStore interface {
	// PlatformIPBlocks are the addresses a platform administrator blocks everywhere.
	PlatformIPBlocks() WAFIPBlockStore
	PlatformHTTPS(context.Context) (*HTTPSConfig, error)
	PutPlatformHTTPS(context.Context, *HTTPSConfig) error
	// HTTPSOrgs lists only org identities for the certificate reconciler (new in T1).
	HTTPSOrgs(context.Context) ([]string, error)
	// ListOrgs lists every organization (id, name, slug, created_at), sorted by name then id.
	// It backs the platform admin UI's organization picker (T7, GET /platform/orgs) and is not
	// paginated: the API caller truncates past its own safety limit.
	ListOrgs(context.Context) ([]core.Org, error)
	// HTTPSProjects is deprecated; kept for backward compat in T1, will be removed in T2.
	HTTPSProjects(context.Context) ([][2]string, error)
	CreateUser(ctx context.Context, u *core.User) error
	UserByID(ctx context.Context, id string) (*core.User, error)
	UserByEmail(ctx context.Context, email string) (*core.User, error)
	CountUsers(ctx context.Context) (int, error)
	ListUsers(ctx context.Context, search string, limit, offset int) ([]core.User, error)
	PutPasswordReset(ctx context.Context, userID string, hash []byte, expires time.Time) error
	ResetPassword(ctx context.Context, tokenHash []byte, passwordHash string, at time.Time) (string, error)
	// FirstOrgID is the org created by /setup; its owners are platform admins.
	FirstOrgID(ctx context.Context) (string, error)

	CreateSession(ctx context.Context, tokenHash []byte, userID string, expires time.Time) error
	SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (*core.User, error)
	DeleteSession(ctx context.Context, tokenHash []byte) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) error

	// ConsumeAnalyticsAuthTx looks up the authorization by state hash and marks it consumed in
	// one statement, only while it is unconsumed and unexpired. A second call, an unknown state
	// and an expired one all return core.ErrNotFound.
	ConsumeAnalyticsAuthTx(ctx context.Context, stateHash []byte, now time.Time) (*core.AnalyticsAuthTx, error)
	CreateAnalyticsAuthTx(ctx context.Context, tx *core.AnalyticsAuthTx) error
	DeleteExpiredAnalyticsAuthTx(ctx context.Context, now time.Time) error

	// CreateOrg creates the org, its owner membership and its data key in one transaction.
	CreateOrg(ctx context.Context, o *core.Org, ownerID string, key *core.OrgKey) error
	OrgsForUser(ctx context.Context, userID string) ([]core.Org, []core.Membership, error)
	UserProjectMembershipsAll(ctx context.Context, userID string) ([]core.ProjectMembership, error)
	Membership(ctx context.Context, orgID, userID string) (*core.Membership, error)
	OrgKey(ctx context.Context, orgID string) (*core.OrgKey, error)

	// Nodes and enrollment.
	CreateJoinToken(ctx context.Context, t *core.JoinToken) error
	UseJoinToken(ctx context.Context, tokenHash []byte, now time.Time) (*core.JoinToken, error)
	UpsertNode(ctx context.Context, n *core.Node) error
	// UpdateNodeIfSerial writes an existing node only while its stored cert serial is still
	// serial (CAS): core.ErrNotFound once the node was removed, core.ErrConflict once its
	// certificate was revoked or renewed meanwhile. Writes that follow an authenticated agent
	// call use it, so a removal in between is never undone.
	UpdateNodeIfSerial(ctx context.Context, n *core.Node, serial string) error
	Node(ctx context.Context, id string) (*core.Node, error)
	ListNodes(ctx context.Context) ([]core.Node, error)
	SetNodeStatus(ctx context.Context, id string, status core.NodeStatus, lastSeen time.Time) error
	// SetNodePublicAddress stores an admin's public address override ("" clears it).
	// UpsertNode inserts it but never changes it on conflict, and UpdateNodeIfSerial never
	// writes it, so an agent cannot overwrite the override.
	SetNodePublicAddress(ctx context.Context, id, addr string) error
	SetNodeRegion(ctx context.Context, id, region string) error
	SetNodeIngressPhase(ctx context.Context, id, expected, phase, message string) error
	// SetNodeIngressBackends stores the node's per-hostname backend verification (nil or empty
	// clears it) and writes nothing else. SetNodeIngressPhase clears it when a promotion starts
	// over, rolls back or fails. Missing node: core.ErrNotFound.
	SetNodeIngressBackends(ctx context.Context, id string, hosts []core.IngressHostname) error
	// SetNodeScheduling stores the admin's roles and cordon of a node. Like the public address,
	// UpsertNode never changes builder/cordoned on conflict and UpdateNodeIfSerial never writes
	// worker, builder or cordoned, so an agent reconnecting cannot undo the change. Missing
	// node: core.ErrNotFound.
	SetNodeScheduling(ctx context.Context, id string, s NodeScheduling) error
	// SetNodeCompute stores admin-owned compute flags (runner, dedicated_ci, cost_tier).
	// UpsertNode and UpdateNodeIfSerial never overwrite them on conflict.
	SetNodeCompute(ctx context.Context, id string, c NodeCompute) error
	// SetNodeDatabaseIngress stores whether the node may host database external ingress
	// listeners (admin-owned like the scheduling flags; UpsertNode and UpdateNodeIfSerial never
	// write it). Missing node: core.ErrNotFound.
	SetNodeDatabaseIngress(ctx context.Context, id string, on bool) error
	// SetNodeOffline stores where taking the node out of service stands (state, safe error,
	// time it was requested; nil clears it) and writes nothing else. UpsertNode and
	// UpdateNodeIfSerial never write these columns. Missing node: core.ErrNotFound.
	SetNodeOffline(ctx context.Context, id string, state core.NodeOfflineState, errMsg string, at *time.Time) error
	// SetNodeWarning adds (on) or removes one warning of the node and writes nothing else, so
	// it never undoes a concurrent status, address or Hello write. Missing node: core.ErrNotFound.
	SetNodeWarning(ctx context.Context, id, warning string, on bool) error
	// DeleteNode also drops the node's cleanup queue (the node is gone with what it ran).
	DeleteNode(ctx context.Context, id string) error

	// Node connectivity history (agentsrv writes it; the node list and the node alert rules read
	// it). AddNodeDisconnect records that a node's control stream ended; EndNodeDisconnects
	// stamps the time the node connected again on its open rows. NodeDisconnects lists every
	// node's rows that began at or after since, oldest first. Rows are kept
	// NodeDisconnectRetention and go with the node (DeleteNode).
	AddNodeDisconnect(ctx context.Context, d NodeDisconnect) error
	EndNodeDisconnects(ctx context.Context, nodeID string, backAt time.Time) error
	NodeDisconnects(ctx context.Context, since time.Time) ([]NodeDisconnect, error)
	PruneNodeDisconnects(ctx context.Context, before time.Time) error

	// Certificates are platform-owned: one cert can cover hostnames of several orgs only for the
	// platform base domain; tenant custom domains always get their own cert.
	UpsertCertificate(ctx context.Context, c *core.Certificate) error
	Certificates(ctx context.Context) ([]core.Certificate, error)
	// CertificatesMeta lists certificate metadata and public PEM without encrypted private key blobs.
	CertificatesMeta(ctx context.Context) ([]core.Certificate, error)
	PutACMEToken(ctx context.Context, token, keyAuth string, expires time.Time) error
	ACMEToken(ctx context.Context, token string, now time.Time) (string, error)

	// System settings: platform-wide values a platform admin changes at runtime, by key, as
	// a JSON document of the package that owns the key ("panel_domain": paneldomain).
	// SystemSetting of an unset key is core.ErrNotFound; DeleteSystemSetting of one is nil.
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
	DeleteSystemSetting(ctx context.Context, key string) error

	// Work queue: deployments waiting for the orchestrator across all orgs. Returns (orgID,
	// deploymentID) pairs; the orchestrator then loads them through Org(orgID).
	QueuedDeployments(ctx context.Context, limit int) ([][2]string, error)
	// ActiveDeployments are those in dispatching|waiting_runner|building|artifact_ready|starting|
	// healthy|switching (restart recovery).
	ActiveDeployments(ctx context.Context) ([][2]string, error)
	// AllLiveInstances backs the route table, which spans orgs by nature (one Traefik).
	AllLiveInstances(ctx context.Context) ([]core.Instance, error)
	// LiveInstance is one instance of AllLiveInstances by id (core.ErrNotFound when it is not
	// live): agent container events name the instance, whatever its org.
	LiveInstance(ctx context.Context, id string) (*core.Instance, error)
	AllDomains(ctx context.Context) ([]core.Domain, error)

	// Per-container metrics, 1-minute points, pruned after 7 days.
	PutMetrics(ctx context.Context, points []MetricPoint) error
	// PruneMetrics also prunes node metrics.
	PruneMetrics(ctx context.Context, before time.Time) error
	// PruneEdgeTraffic deletes hourly edge traffic rollups older than before (30-day retention).
	PruneEdgeTraffic(ctx context.Context, before time.Time) error
	// PruneBrowserCheckCounts deletes browser check counts of hours before the cutoff.
	PruneBrowserCheckCounts(ctx context.Context, before time.Time) error
	// Per-node memory by owner, 1-minute points, pruned with PruneMetrics. A point for the same
	// node and minute replaces the stored one; one for a node that no longer exists is dropped.
	// DeleteNode drops the node's points.
	PutNodeMetrics(ctx context.Context, points []NodeMetricPoint) error
	// NodeMetrics returns the node's points at or after since, oldest first.
	NodeMetrics(ctx context.Context, nodeID string, since time.Time) ([]NodeMetricPoint, error)
	// LatestNodeMetrics returns each node's newest point at or after since, by node id.
	LatestNodeMetrics(ctx context.Context, since time.Time) (map[string]NodeMetricPoint, error)

	EdgeLogSystemStore
	RuntimeLogSystemStore
	OTelSystemStore
	SandboxSystemStore

	// GitHub App installations by GitHub's installation id (webhooks arrive without an org).
	InstallationByGitHubID(ctx context.Context, installationID int64) (*core.GitHubInstallation, error)

	// P2 (data.go).
	DataSystemStore
	// Database point-in-time recovery (pitr.go).
	PitrSystemStore
	// Project config (config.go).
	ConfigSystemStore
	// Project capabilities and Valkey (capabilities.go).
	CapabilitySystemStore
	ObjectStorageSystemStore
	StaticSystemStore
	// Cron (cron.go).
	CronSystemStore
	// Alerts and uptime monitors (alerts.go).
	AlertSystemStore
	// Autoscaling and release controls (scale.go).
	ScaleSystemStore
	ReleaseSystemStore
	// Project API tokens (apitokens.go).
	APITokenSystemStore
	// CI/CD machine tokens and service deploy hooks (ci.go).
	CISystemStore
	// Public status pages (statuspage.go).
	StatusPageSystemStore
	// OAuth grants and tokens (oauth.go).
	OAuthSystemStore
	// Passkeys, SSO identities, step-up and sign-in flows (accountsecurity.go).
	AccountSecuritySystemStore
	// Optional TOTP two-factor sign-in (totp.go).
	TOTPSystemStore
	// ChatOps user identity links and pairing codes (chat.go).
	ChatIdentitySystemStore
	// GitHub Actions builds (remotebuilds.go).
	GitHubOutboxSystemStore
	RemoteBuildSystemStore
	// Unified cloud compute & GitHub Actions runners (machines.go, ghrunner.go).
	MachineSystemStore
	RunnerSystemStore
	// GitConnectionOrg is the org owning a connection: a provider webhook names only the
	// connection, and the row itself is then read through that org's OrgStore.
	GitConnectionOrg(ctx context.Context, id string) (string, error)

	// P1 GitHub + previews.
	// ClaimWebhookDelivery starts processing a GitHub delivery. It is not fresh (a replay) when
	// the delivery id or the SHA-256 of the signed body was seen in the last 24 h and is done.
	// While a matching claim is still processing (claimed after staleBefore) it returns
	// ErrDeliveryInProgress, so the caller can ask GitHub to retry instead of dropping the
	// delivery. A claim must be finished with FinishWebhookDelivery.
	ClaimWebhookDelivery(ctx context.Context, deliveryID, bodySHA256 string, now, staleBefore time.Time) (fresh bool, err error)
	// FinishWebhookDelivery marks a claimed delivery done, or forgets it when processing failed
	// so a redelivery (same id and body) is processed again.
	FinishWebhookDelivery(ctx context.Context, deliveryID string, ok bool, now time.Time) error
	// PreviewEnvironments lists preview environments that are not deleted, across orgs (sleep
	// sweeper); callers reload each through Org(e.OrgID) before changing it.
	PreviewEnvironments(ctx context.Context) ([]core.Environment, error)
	// RevokedShareLinks are the ids of share links revoked before their expiry that have not
	// expired yet at now (the edge proxies' deny list).
	RevokedShareLinks(ctx context.Context, now time.Time) ([]string, error)
	// DeployLogScopes are the (org, service, environment) triples where r would prune
	// something, across orgs (the retention sweep); callers prune each through
	// Org(s.OrgID).PruneDeployLogs.
	DeployLogScopes(ctx context.Context, r DeployLogRetention) ([]DeployScope, error)
	// RetainedImages are the distinct images node cleanup must keep, across orgs: those of
	// deployments that are not terminal, live, or still have a starting, healthy or draining
	// instance, and of the keep newest superseded deployments (earlier lives: rollback targets) of
	// every service and environment.
	RetainedImages(ctx context.Context, keep int) ([]string, error)
	// VolumeScopes are every (org, service, environment) whose volumes may exist: services not
	// being deleted, with each environment of their project that keeps its data.
	VolumeScopes(ctx context.Context) ([]DeployScope, error)
	// PendingServiceMigrations are the migrations with work left, across orgs (the orchestrator
	// resumes and cleans up per node): those still moving, and the done ones whose source
	// volumes are not removed yet.
	PendingServiceMigrations(ctx context.Context) ([]core.ServiceMigration, error)

	// The durable cleanup queue (core.Removal): node-local leftovers of stops, deletes and
	// teardowns, across orgs (the orchestrator runs it per node). PutRemoval inserts or
	// replaces by ID; DeleteRemoval of a missing ID is nil; Removals lists one node's entries
	// ("" every node's), oldest first. Each entry names its org; the agent command it becomes is
	// scoped to that org's resources.
	PutRemoval(ctx context.Context, r *core.Removal) error
	DeleteRemoval(ctx context.Context, id string) error
	Removals(ctx context.Context, nodeID string) ([]core.Removal, error)
	// DeletingServices and DeletingProjects are the (org, id) pairs of tombstoned deletes that
	// did not finish (a crash); the orchestrator finishes them at startup.
	DeletingServices(ctx context.Context) ([][2]string, error)
	DeletingProjects(ctx context.Context) ([][2]string, error)
	// PausedServices are the (org, id) pairs of paused services that are not being deleted;
	// the orchestrator stops whatever still runs of them (a pause a crash interrupted).
	PausedServices(ctx context.Context) ([][2]string, error)
	// Platform-wide feature flags managed by platform admins (flags.go).
	PlatformFlagStore
}

// DeploymentCursor is a position in a deployment list: the last deployment of the previous
// page. A zero cursor starts at the newest deployment.
type DeploymentCursor struct {
	At time.Time
	ID string
}

// DeploymentFilter narrows DeploymentPage. Empty fields match everything; Limit <= 0 means 50.
type DeploymentFilter struct {
	EnvironmentID string
	Statuses      []core.DeployStatus
	Before        DeploymentCursor
	Limit         int
}

// DeployLogRetention is the build log and deploy event retention rule, per (service,
// environment): a deployment keeps its logs while it is among the Keep newest deployments and
// was created at or after Since. Deployments that are not terminal, and live ones, always
// keep theirs. Batch bounds the deployments pruned per transaction (<= 0 means 100).
type DeployLogRetention struct {
	Keep  int
	Since time.Time
	Batch int
}

// DeployScope is one service in one environment of an org.
type DeployScope struct {
	OrgID         string
	ServiceID     string
	EnvironmentID string
}

// ErrDeliveryInProgress: a webhook delivery with the same id or body is still being processed.
// It wraps core.ErrConflict.
var ErrDeliveryInProgress = fmt.Errorf("the webhook delivery is still being processed: %w", core.ErrConflict)

// PreviewLink ties a preview environment to its pull request on GitHub, or (ConnectionID set)
// to its merge or pull request on a GitLab or Gitea connection.
type PreviewLink struct {
	OrgID          string `json:"org_id"`
	EnvironmentID  string `json:"environment_id"`
	ConnectionID   string `json:"connection_id,omitempty"`
	InstallationID int64  `json:"installation_id"`
	RepoID         int64  `json:"repo_id"`        // base repository
	RepoFullName   string `json:"repo_full_name"` // owner/name of the base repository
	HeadRepoID     int64  `json:"head_repo_id"`
	CommentID      int64  `json:"comment_id"` // the PR comment Berth keeps updated; 0 before the first
}

// AuditCursor is a position in the audit log: the last entry of the previous page. With ID
// empty it means "strictly before At" (the pre-cursor `before=` time parameter).
type AuditCursor struct {
	At time.Time
	ID string
}

type MetricPoint struct {
	OrgID      string    `json:"org_id"`
	InstanceID string    `json:"instance_id"`
	NodeID     string    `json:"node_id"`
	At         time.Time `json:"at"`
	CPUMilli   int       `json:"cpu_milli"`
	MemoryMB   int       `json:"memory_mb"`
	NetRxBytes int64     `json:"net_rx_bytes"`
	NetTxBytes int64     `json:"net_tx_bytes"`
}

// NodeScheduling is what a platform admin decides about a node's work.
type NodeScheduling struct {
	Worker   bool
	Builder  bool
	Cordoned bool
}

// NodeDisconnectRetention is how long node connectivity history is kept.
const NodeDisconnectRetention = 30 * 24 * time.Hour

// NodeDisconnect is one time a node's control stream to the panel ended. BackAt is zero while
// the node is still away. Clean marks an orderly close (the agent closed its side before it
// stopped, the panel closed the stream or is stopping): it is not a link drop and does not
// count as flapping. A stream that was reset or whose connection went away is not clean,
// whatever gRPC code it ended with (agentsrv.recvEnd).
type NodeDisconnect struct {
	NodeID string
	LeftAt time.Time
	BackAt time.Time
	Reason string // disconnect reason as logged ("DeadlineExceeded: missed heartbeats")
	Path   string // mesh or public: the path the stream was on
	Clean  bool
}

// Away is how long the node was gone; for a row still open, until now.
func (d NodeDisconnect) Away(now time.Time) time.Duration {
	if d.BackAt.IsZero() {
		return now.Sub(d.LeftAt)
	}
	return d.BackAt.Sub(d.LeftAt)
}

// NodeMetricPoint is where a node's memory went during one minute (averages, MB). Detailed is
// false when the agent sent no breakdown (an older agent): only the totals and PanelMB are known.
type NodeMetricPoint struct {
	NodeID        string    `json:"node_id"`
	At            time.Time `json:"at"`
	Detailed      bool      `json:"detailed"`
	TotalMB       int       `json:"total_mb"`
	UsedMB        int       `json:"used_mb"`
	WorkloadsMB   int       `json:"workloads_mb"`
	BuildkitMB    int       `json:"buildkit_mb"`
	IngressMB     int       `json:"ingress_mb"`
	ProxiesMB     int       `json:"proxies_mb"`
	RegistryMB    int       `json:"registry_mb"`
	AgentMB       int       `json:"agent_mb"`
	PanelMB       int       `json:"panel_mb"`
	SystemOtherMB int       `json:"system_other_mb"` // other berth.system containers
	// HeadscaleMB is the mesh's Headscale. nil: the node runs none, or its agent is too old to
	// tell, which leaves it in OtherMB.
	HeadscaleMB *int `json:"headscale_mb"`
}

// OtherMB is used memory not attributed to any owner above: the OS and processes Berth does
// not run. Samples are taken at slightly different moments, so it is clamped at 0.
func (p NodeMetricPoint) OtherMB() int {
	var headscale int
	if p.HeadscaleMB != nil {
		headscale = *p.HeadscaleMB
	}
	return max(0, p.UsedMB-p.WorkloadsMB-p.BuildkitMB-p.IngressMB-p.ProxiesMB-p.RegistryMB-
		p.AgentMB-p.PanelMB-p.SystemOtherMB-headscale)
}

// OrgUpdate names the org fields to change; nil fields keep their stored value.
type OrgUpdate struct {
	Name                *string
	MaxServices         *int
	MaxMemoryMB         *int
	MaxCPUMilli         *int
	MaxPreviews         *int
	MaxStaticSites      *int
	MaxStaticMB         *int
	MaxPublicPorts      *int
	MaxSandboxes        *int
	MaxSandboxCPUMilli  *int
	MaxSandboxMemoryMB  *int
	MaxPausedSandboxes  *int
	MaxSandboxStorageGB *int
	TerminalForMembers  *bool
	DemoSandboxExempt   *bool
}

// StaticInventory is a batch of existing services and their production status.
type StaticInventory struct {
	Services     []core.Service
	Production   []core.Environment
	Latest, Live []core.Deployment
	Domains      []core.Domain
}

// OrgStore is every tenant query, already constrained to one org. IDs from other orgs yield
// core.ErrNotFound.
type OrgStore interface {
	CreateScriptWebhook(context.Context, *core.ScriptWebhook) error
	ScriptWebhook(context.Context, string) (*core.ScriptWebhook, error)
	ScriptWebhooks(context.Context, string) ([]core.ScriptWebhook, error)
	DeleteScriptWebhook(context.Context, string) error
	ClaimScriptDelivery(context.Context, string, string, time.Time) (bool, error)
	FinishScriptDelivery(context.Context, string, string, time.Time, bool) error
	CreateScriptVersion(context.Context, *core.ScriptVersion) error
	ScriptVersion(context.Context, string) (*core.ScriptVersion, error)
	ScriptVersions(context.Context, string) ([]core.ScriptVersion, error)
	ScriptBindings(context.Context, string) ([]core.ScriptBinding, error)
	PutScriptBinding(context.Context, core.ScriptBinding) error
	ScriptDecision(context.Context, string) (*core.ScriptDecision, error)
	PutScriptDecision(context.Context, core.ScriptDecision) error
	ServiceGeoRouting(context.Context, string) (*core.ServiceGeoRouting, error)
	PutServiceGeoRouting(context.Context, string, core.ServiceGeoRouting) error
	// ServiceEdgeCache is the service's edge response cache setting (docs/EDGE-CACHE.md);
	// a service without one is cached.
	ServiceEdgeCache(context.Context, string) (*core.ServiceEdgeCache, error)
	PutServiceEdgeCache(context.Context, string, core.ServiceEdgeCache) error
	WAFSettings(context.Context, string) (*core.WAFSettings, error)
	PutWAFSettings(context.Context, string, core.WAFSettings) error
	// UpdateWAFSettings reads the project's settings, lets fn change them and stores the
	// result in one transaction, so two writers cannot hand out the same rule code. fn's error
	// aborts and is returned as is. Returns the stored settings.
	UpdateWAFSettings(ctx context.Context, project string, fn func(*core.WAFSettings) error) (*core.WAFSettings, error)
	AddWAFEvents(context.Context, []core.WAFEvent) error
	WAFStats(context.Context, string) (core.WAFStats, error)
	WAFEvents(context.Context, core.WAFEventFilter) ([]core.WAFEvent, error)
	PruneWAFEvents(context.Context, time.Time) error
	// PutWAFDetection stores d under its ID, creating or replacing it. The project, environment
	// and service must be the organization's and belong together (else core.ErrNotFound), and so
	// must a stored detection with that ID. d.Blocked is not written: AddWAFDetectionHits is the
	// only writer of the count, so a late update cannot undo it.
	PutWAFDetection(ctx context.Context, d core.WAFDetection) error
	WAFDetection(ctx context.Context, id string) (*core.WAFDetection, error)
	// WAFDetections lists a project's detections, newest first (core.WAFDetectionFilter).
	WAFDetections(ctx context.Context, f core.WAFDetectionFilter) ([]core.WAFDetection, error)
	// WAFBans lists the organization's bans in force at now, newest first, at most limit.
	WAFBans(ctx context.Context, now time.Time, limit int) ([]core.WAFDetection, error)
	// WAFClientBans lists the enforced bans of client in one scope that started at or after
	// since, newest first, whether in force, over or released.
	WAFClientBans(ctx context.Context, scopeID, client string, since time.Time) ([]core.WAFDetection, error)
	// AddWAFDetectionHits adds n to the count of requests a ban refused.
	AddWAFDetectionHits(ctx context.Context, id string, n int64) error
	// ReleaseWAFDetection ends a ban in force at at. Any other detection of the organization is
	// core.ErrConflict. Returns the stored detection.
	ReleaseWAFDetection(ctx context.Context, id, by string, at time.Time) (*core.WAFDetection, error)
	// PruneWAFDetections deletes detections last updated before the cutoff, except bans in force.
	PruneWAFDetections(ctx context.Context, before time.Time) error
	WAFEventKeyStore
	WAFGatewayKeyStore
	WAFIPBlockStore

	HTTPSStore
	RuntimeLogStore
	OTelStore
	CIStore
	StatusPageStore
	OrgID() string
	Get(ctx context.Context) (*core.Org, error)
	// UpdateQuotas writes the org's name, quotas and settings (terminal_for_members).
	UpdateQuotas(ctx context.Context, o *core.Org) error
	// UpdateOrg writes only the fields set in u, so concurrent updates of different fields
	// do not undo each other (a read-modify-write of the whole row would).
	UpdateOrg(ctx context.Context, u OrgUpdate) error

	Members(ctx context.Context) ([]core.Membership, []core.User, error)
	CreateInvitation(ctx context.Context, invite *core.Invitation) error
	Invitations(ctx context.Context) ([]core.Invitation, error)
	Invitation(ctx context.Context, id string) (*core.Invitation, error)
	InvitationByToken(ctx context.Context, hash []byte, at time.Time) (*core.Invitation, error)
	RotateInvitation(ctx context.Context, id string, hash []byte, expires time.Time) error
	FinishInvitation(ctx context.Context, id, status string) error
	AddMember(ctx context.Context, userID string, role core.Role) error
	AddMemberWithScope(ctx context.Context, userID string, role core.Role, scope core.AccessScope) error
	SetMemberRole(ctx context.Context, userID string, role core.Role) error
	UpdateMember(ctx context.Context, userID string, role core.Role, scope core.AccessScope) error
	RemoveMember(ctx context.Context, userID string) error

	// Per-project memberships (project_memberships).
	ProjectMembers(ctx context.Context, projectID string) ([]core.ProjectMembership, []core.User, error)
	AllProjectMemberships(ctx context.Context) ([]core.ProjectMembership, error)
	UserProjectMemberships(ctx context.Context, userID string) ([]core.ProjectMembership, error)
	ProjectMembership(ctx context.Context, projectID, userID string) (*core.ProjectMembership, error)
	PutProjectMembership(ctx context.Context, pm *core.ProjectMembership) error
	DeleteProjectMembership(ctx context.Context, projectID, userID string) error

	// CreateProject also creates its production environment.
	CreateProject(ctx context.Context, p *core.Project) (*core.Environment, error)
	Project(ctx context.Context, id string) (*core.Project, error)
	Projects(ctx context.Context) ([]core.Project, error)
	UpdateProject(ctx context.Context, p *core.Project) error
	DeleteProject(ctx context.Context, id string) error
	WorkerDocument(ctx context.Context, projectID string) (*WorkerDocument, error)
	PutWorkerDocument(ctx context.Context, doc *WorkerDocument, expectedRevision string) error
	WorkerRevision(ctx context.Context, projectID, revision string) (*WorkerDocument, error)
	WorkerVersions(ctx context.Context, projectID string, limit int) ([]WorkerDocument, error)
	SetWorkerLockfile(ctx context.Context, projectID, revision, lockfile string) error
	// MarkProjectDeleting tombstones the project and every service in it (idempotent): no
	// service, environment or deployment is created in it any more.
	MarkProjectDeleting(ctx context.Context, id string) error
	// SetProjectDemoProtected writes only demo_protected; UpdateProject never overwrites it.
	SetProjectDemoProtected(ctx context.Context, id string, protected bool) error

	CreateEnvironment(ctx context.Context, e *core.Environment) error
	Environment(ctx context.Context, id string) (*core.Environment, error)
	Environments(ctx context.Context, projectID string) ([]core.Environment, error)
	// EnvironmentForPR finds the preview of pull request pr of repository repo (zero:
	// previews not tied to a repository).
	EnvironmentForPR(ctx context.Context, projectID string, repo core.RepoRef, pr int) (*core.Environment, error)
	UpdateEnvironment(ctx context.Context, e *core.Environment) error
	// UpdateEnvironmentIf writes e like UpdateEnvironment, but only while the stored status and
	// head_sha are still status and head (CAS; core.ErrConflict otherwise), so a webhook that
	// read the row never undoes a concurrent close or push.
	UpdateEnvironmentIf(ctx context.Context, e *core.Environment, status core.EnvStatus, head string) error
	// UpdateEnvironmentLastActive moves last_active forward to at (never back) and writes
	// nothing else, so traffic accounting never undoes a concurrent status change.
	UpdateEnvironmentLastActive(ctx context.Context, id string, at time.Time) error
	// UpdateEnvironmentStatus moves the status from `from` to `to` (CAS; core.ErrConflict when
	// the stored status differs). ifHead, when set, must also be the stored head_sha (an
	// approval never releases a commit pushed after it was reviewed). A non-zero lastActive is
	// written too; nothing else is.
	UpdateEnvironmentStatus(ctx context.Context, id string, from, to core.EnvStatus, ifHead string, lastActive time.Time) error

	CreateService(ctx context.Context, s *core.Service) error
	Service(ctx context.Context, id string) (*core.Service, error)
	StaticSites(ctx context.Context, projectIDs []string) (StaticInventory, error)
	Services(ctx context.Context, projectID string) ([]core.Service, error)
	// OrgServices and OrgEnvironments are every service and environment of the org in one read
	// each, for quota accounting. They include platform services and are not narrowed to a
	// caller's projects, so never answer a request from them.
	OrgServices(ctx context.Context) ([]core.Service, error)
	OrgEnvironments(ctx context.Context) ([]core.Environment, error)
	UpdateService(ctx context.Context, s *core.Service) error
	DeleteService(ctx context.Context, id string) error
	// MarkServiceDeleting tombstones the service (idempotent): CreateDeployment refuses it
	// (core.ErrNotFound) from then on.
	MarkServiceDeleting(ctx context.Context, id string) error
	// SetServicePaused writes only the pause mark: at is when the service was paused, the zero
	// time resumes it. While it is set CreateDeployment refuses the service
	// (core.ErrServicePaused). Idempotent.
	SetServicePaused(ctx context.Context, id string, at time.Time) error
	// SetServiceSleeping writes only the Scale-to-Zero sleep mark: non-zero puts the service
	// to sleep, zero wakes it. UpdateService never writes sleeping_at.
	SetServiceSleeping(ctx context.Context, id string, at time.Time) error
	// UpdateServiceLastActive moves services.last_active_at forward to at (never back) and
	// writes nothing else, so traffic accounting never undoes a concurrent config or sleep change.
	UpdateServiceLastActive(ctx context.Context, id string, at time.Time) error
	CountServices(ctx context.Context) (int, error)

	// SetVariable inserts or replaces by (environment, service, key).
	SetVariable(ctx context.Context, v *core.Variable) error
	Variable(ctx context.Context, id string) (*core.Variable, error)
	Variables(ctx context.Context, environmentID string) ([]core.Variable, error)
	DeleteVariable(ctx context.Context, id string) error

	// SetServiceFile inserts or replaces by (environment, service, path). The environment and
	// service must be this org's and the same project's (core.ErrNotFound otherwise); the
	// service's files stay within the core.ServiceFile limits (core.ErrInvalid otherwise).
	// f.ID is set to the row's id.
	SetServiceFile(ctx context.Context, f *core.ServiceFile) error
	ServiceFile(ctx context.Context, id string) (*core.ServiceFile, error)
	// ServiceFiles lists one service's files in one environment, ordered by path.
	ServiceFiles(ctx context.Context, environmentID, serviceID string) ([]core.ServiceFile, error)
	DeleteServiceFile(ctx context.Context, id string) error

	// SetOrgVariable inserts or replaces by key. Every scoped project and service must be this
	// org's (core.ErrNotFound otherwise). v.ID is set to the row's id (the existing one on update).
	SetOrgVariable(ctx context.Context, v *core.OrgVariable) error
	OrgVariable(ctx context.Context, id string) (*core.OrgVariable, error)
	OrgVariables(ctx context.Context) ([]core.OrgVariable, error)
	DeleteOrgVariable(ctx context.Context, id string) error

	CreateDomain(ctx context.Context, d *core.Domain) error
	Domain(ctx context.Context, id string) (*core.Domain, error)
	// Domains lists this org's domains; empty serviceID or environmentID matches all in the org.
	Domains(ctx context.Context, serviceID, environmentID string) ([]core.Domain, error)
	// ProjectDomains is Domains(service, "") of every service of the project, in Domains' order
	// within each service and environment.
	ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error)
	UpdateDomain(ctx context.Context, d *core.Domain) error
	DeleteDomain(ctx context.Context, id string) error
	// UpdateDomainDNSAuto stores the automatic DNS record state of one of this org's domains
	// (nil clears it). Like UpdateDomainDNS it touches no other column; UpdateDomain never
	// writes it.
	UpdateDomainDNSAuto(ctx context.Context, id string, st *core.DomainDNSAuto) error
	// OwnedDNSRecords lists the DNS records Berth created for this org's custom domains, in
	// creation order. They outlive the domain row, so a record whose domain was deleted is
	// still known and removed from the provider.
	OwnedDNSRecords(ctx context.Context) ([]OwnedDNSRecord, error)
	// AddOwnedDNSRecord remembers one record Berth created (OrgID is set by the store).
	AddOwnedDNSRecord(ctx context.Context, r *OwnedDNSRecord) error
	// DeleteOwnedDNSRecord forgets one record (gone already: nil).
	DeleteOwnedDNSRecord(ctx context.Context, providerID, recordID string) error

	CreateDeployment(ctx context.Context, d *core.Deployment) error
	Deployment(ctx context.Context, id string) (*core.Deployment, error)
	Deployments(ctx context.Context, serviceID, environmentID string, limit int) ([]core.Deployment, error)
	// UpdateDeploymentStatus moves status only if the current status is `from` (CAS).
	UpdateDeploymentStatus(ctx context.Context, id string, from, to core.DeployStatus, errMsg string, at time.Time) error
	SetDeploymentImage(ctx context.Context, id, image, commitSHA, commitMsg string) error
	// SetDeploymentArch records the architecture the deployment's image was built for.
	SetDeploymentArch(ctx context.Context, id, arch string) error
	// SetDeploymentWriter records the DuckDB writer protocol the agent verified on its image.
	SetDeploymentWriter(ctx context.Context, id, writer string) error
	LiveDeployment(ctx context.Context, serviceID, environmentID string) (*core.Deployment, error)
	// ProjectLatestDeployments is Deployments(service, environment, 1) of every pair of the
	// project's services that has a deployment, and ProjectLiveDeployments is LiveDeployment of
	// every pair that has one: one read for a project listing instead of one per pair.
	ProjectLatestDeployments(ctx context.Context, projectID string) ([]core.Deployment, error)
	ProjectLiveDeployments(ctx context.Context, projectID string) ([]core.Deployment, error)
	// OrgLiveDeployments is ProjectLiveDeployments across the org in one query.
	OrgLiveDeployments(ctx context.Context) ([]core.Deployment, error)
	AddDeployEvent(ctx context.Context, e *core.DeployEvent) error
	DeployEvents(ctx context.Context, deploymentID string) ([]core.DeployEvent, error)
	// AppendBuildLog and AddDeployEvent write nothing (and no error) once the deployment's logs
	// were pruned, so a late drain message cannot leave a stub timeline behind.
	AppendBuildLog(ctx context.Context, deploymentID string, chunk []byte) error // capped at 1 MB
	BuildLog(ctx context.Context, deploymentID string) ([]byte, error)
	// DeploymentPage lists a service's deployments newest first (created_at, then insertion
	// order), strictly after f.Before in that order, filtered by f.
	DeploymentPage(ctx context.Context, serviceID string, f DeploymentFilter) ([]core.Deployment, error)
	// PruneDeployLogs deletes the build logs and deploy events of the service's deployments in
	// one environment that r no longer keeps, and marks them LogsPruned. Deployment rows stay.
	// It returns how many deployments it pruned.
	PruneDeployLogs(ctx context.Context, serviceID, environmentID string, r DeployLogRetention) (int, error)

	CreateInstance(ctx context.Context, i *core.Instance) error
	// UpdateInstance writes the whole row. Code that holds a copy which may be stale (anything
	// running next to a deployment or an agent reconnect) uses the field-level writes below.
	UpdateInstance(ctx context.Context, i *core.Instance) error
	// UpdateInstanceAddr writes only the container id and backend address (a started
	// container, or a reconnected agent that republished a port). containerID "" keeps the
	// stored one.
	UpdateInstanceAddr(ctx context.Context, id, containerID, backendAddr string) error
	// UpdateInstanceExtraBackends writes only the extra published addresses (container port ->
	// host:port) of a started container; nil clears them.
	UpdateInstanceExtraBackends(ctx context.Context, id string, addrs map[int]string) error
	// SetInstanceHealthReason writes why a serving instance is not healthy ("" clears it). The
	// lifecycle state is untouched: it is what the API shows as the instance's health.
	SetInstanceHealthReason(ctx context.Context, id, reason string) error
	// UpdateInstanceRouting writes only state and weight, while the stored state is still
	// `from` (CAS; core.ErrConflict otherwise). from "" writes whatever the stored state is.
	UpdateInstanceRouting(ctx context.Context, id string, from, to core.InstanceState, weight int) error
	// UpdateInstanceIfState writes i only while the stored state is still `from` (CAS);
	// core.ErrConflict otherwise. Reverts use it so they never undo a concurrent stop.
	UpdateInstanceIfState(ctx context.Context, i *core.Instance, from core.InstanceState) error
	// Instance loads one instance of the org, any state.
	Instance(ctx context.Context, id string) (*core.Instance, error)
	Instances(ctx context.Context, deploymentID string) ([]core.Instance, error)
	ServiceInstances(ctx context.Context, serviceID, environmentID string) ([]core.Instance, error)
	// ProjectServiceInstances is ServiceInstances of every service of the project, all environments.
	ProjectServiceInstances(ctx context.Context, projectID string) ([]core.Instance, error)
	// ProjectDBMembers is DBMembers of every service of the project, all environments.
	ProjectDBMembers(ctx context.Context, projectID string) ([]core.DBMember, error)
	// DataNodeIDs includes volume pins and database members, even when their containers
	// are stopped. The machine reconciler must preserve every node that still holds data.
	DataNodeIDs(ctx context.Context) ([]string, error)
	// VolumeNode is the node recorded as holding the service's volumes in the environment
	// ("" when none is recorded). Volumes are node-local, so it pins every later copy.
	VolumeNode(ctx context.Context, serviceID, environmentID string) (string, error)
	// SetVolumeNode records (replaces) that node; "" forgets it.
	SetVolumeNode(ctx context.Context, serviceID, environmentID, nodeID string) error
	// VolumeGeneration returns the active volume generation for (service, env); 0 is the
	// original generation (berth-<org>-<svc>-<env>-<name>), N >= 1 appends -g<N>.
	VolumeGeneration(ctx context.Context, serviceID, environmentID string) (int, error)
	// SetVolumeGeneration records the active volume generation for (service, env).
	// The monotonic max_generation floor never decreases on rollback.
	SetVolumeGeneration(ctx context.Context, serviceID, environmentID string, gen int) error
	// AllocateVolumeGeneration atomically reserves the next never-used volume generation
	// (max(generation, max_generation) + 1) without changing the active generation, returning
	// (currentActive, allocatedNext).
	AllocateVolumeGeneration(ctx context.Context, serviceID, environmentID string) (current int, next int, err error)
	// CreateServiceMigration records a migration. One service and environment has at most one
	// moving migration: a second is core.ErrConflict. A service or environment of another org is
	// core.ErrNotFound.
	CreateServiceMigration(ctx context.Context, m *core.ServiceMigration) error
	// UpdateServiceMigration writes the migration's state, phase, reason, volumes, times and
	// copied bytes.
	UpdateServiceMigration(ctx context.Context, m *core.ServiceMigration) error
	// ServiceMigrations lists the service's migrations, newest first, at most limit.
	ServiceMigrations(ctx context.Context, serviceID string, limit int) ([]core.ServiceMigration, error)
	// DBMembers lists a clustered database's members in the environment by ordinal.
	DBMembers(ctx context.Context, serviceID, environmentID string) ([]core.DBMember, error)
	// PutDBMember creates or replaces member m.Ordinal (node and role).
	PutDBMember(ctx context.Context, m *core.DBMember) error
	// SetDBPrimary makes member ordinal the primary and every other member a replica, in one
	// write; core.ErrNotFound when the member does not exist.
	SetDBPrimary(ctx context.Context, serviceID, environmentID string, ordinal int) error
	DeleteDBMember(ctx context.Context, serviceID, environmentID string, ordinal int) error

	Metrics(ctx context.Context, instanceIDs []string, since time.Time) ([]MetricPoint, error)
	PutHTTPMetrics(ctx context.Context, points []HTTPMetric) error
	HTTPMetrics(ctx context.Context, serviceID, environmentID string, since time.Time, resolution time.Duration) ([]HTTPMetric, error)

	// Built-in privacy-preserving edge traffic analytics and service-level edge redirects.
	MergeEdgeTraffic(ctx context.Context, buckets []core.EdgeTrafficBucket) error
	EdgeTrafficBatch(ctx context.Context, targets map[string]string, from, to time.Time) ([]core.EdgeTrafficBucket, error)
	EdgeTraffic(ctx context.Context, serviceID, environmentID string, from, to time.Time) ([]core.EdgeTrafficBucket, error)
	// Browser check counts. AddBrowserCheckCounts adds to what is stored and takes the org from
	// this store, never from the entry; core.ErrNotFound (and nothing written) when an
	// environment is not this org's.
	AddBrowserCheckCounts(ctx context.Context, counts []core.BrowserCheckCount) error
	// BrowserCheckCounts sums a project's environments of one kind (production, or every other)
	// by hour and kind for hours in [from, to), oldest first.
	BrowserCheckCounts(ctx context.Context, projectID string, kind core.EnvKind, from, to time.Time) ([]core.BrowserCheckCount, error)
	// BrowserCheckSince is the oldest hour BrowserCheckCounts has, zero when it has none.
	BrowserCheckSince(ctx context.Context, projectID string, kind core.EnvKind) (time.Time, error)
	EdgeRedirects(ctx context.Context, serviceID string) ([]core.EdgeRedirect, error)
	UpsertEdgeRedirect(ctx context.Context, r *core.EdgeRedirect) error
	DeleteEdgeRedirect(ctx context.Context, serviceID, id string) error

	Audit(ctx context.Context, e *core.AuditEntry) error
	// AuditLog lists newest first (ties on At in reverse insertion order), strictly after the
	// cursor in that order; a zero cursor starts at the newest entry.
	AuditLog(ctx context.Context, limit int, before AuditCursor) ([]core.AuditEntry, error)

	AddInstallation(ctx context.Context, inst *core.GitHubInstallation) error
	Installations(ctx context.Context) ([]core.GitHubInstallation, error)
	// ServicesByRepo finds services connected to a repository (webhook fan-out): a GitHub
	// repository when repo.Connection is empty, else one of that GitLab or Gitea connection.
	ServicesByRepo(ctx context.Context, repo core.RepoRef) ([]core.Service, error)

	// P2: backups, database links, notifications (data.go).
	DataStore
	// Database dump import history (dbimport.go).
	DatabaseImportStore
	// Database point-in-time recovery (pitr.go).
	PitrStore
	// Project config documents, versions and tokens (config.go).
	ConfigStore
	// Project feature flag documents, versions and org platform flag assignments (flags.go).
	FlagStore
	// Project capabilities and the project's Valkey (capabilities.go).
	CapabilityStore
	ObjectStorageStore
	StaticStore
	SandboxStore
	// Queue definitions and environment platform secrets (queues.go).
	QueueStore
	// Project API tokens (apitokens.go).
	APITokenStore
	// GitHub Actions builds and registry credentials (remotebuilds.go).
	GitHubOutboxStore
	RemoteBuildStore
	// GitHub Actions runner profiles and jobs (ghrunner.go).
	RunnerOrgStore
	// Cron jobs, runs, cursors, deployment job configs, platform secrets (cron.go).
	CronStore
	// Alert rules, incidents and uptime monitors (alerts.go).
	AlertStore
	// In-place scaling, autoscaling and release controls (scale.go).
	ScaleStore
	ReleaseStore
	// P1 GitHub + previews.
	DeleteInstallation(ctx context.Context, installationID int64) error
	// PreviewCopyKeys are the production variable keys copied into each new preview
	// environment of the project (rule 7: nothing else is copied).
	PreviewCopyKeys(ctx context.Context, projectID string) ([]string, error)
	SetPreviewCopyKeys(ctx context.Context, projectID string, keys []string) error
	PreviewLink(ctx context.Context, environmentID string) (*PreviewLink, error)
	// SetPreviewLink inserts or replaces the link of a preview environment of this org.
	SetPreviewLink(ctx context.Context, l *PreviewLink) error
	// PushHead is the latest processed push to a branch of a repository (core.ErrNotFound
	// before the first).
	PushHead(ctx context.Context, repo core.RepoRef, branch string) (*PushHead, error)
	// SetPushHead records a processed push. It never moves the head back to an older push.
	SetPushHead(ctx context.Context, h *PushHead) error

	// Git connections to GitLab and Gitea instances (git.go).
	GitConnectionStore

	// Share links of protected environments (preview protection). CreateShareLink checks
	// that the environment belongs to this org.
	CreateShareLink(ctx context.Context, l *core.ShareLink) error
	ShareLink(ctx context.Context, id string) (*core.ShareLink, error)
	// ShareLinks lists an environment's links, newest first, without those that expired or were
	// revoked before since.
	ShareLinks(ctx context.Context, environmentID string, since time.Time) ([]core.ShareLink, error)
	// RevokeShareLink sets revoked_at once; revoking a revoked link changes nothing.
	RevokeShareLink(ctx context.Context, id string, at time.Time) error

	// Service analytics (BERTH-INTEGRATION.md section 2). Upserts keep the stored ID.
	// UpsertAnalyticsProvider matches on instance_id; DeleteAnalyticsProvider also removes the
	// bindings of its connections. DeleteAnalyticsConnection leaves bindings in place, unlinked.
	UpsertAnalyticsProvider(ctx context.Context, p *core.AnalyticsProvider) error
	// UpdateAnalyticsProvider rewrites the row with p.ID in place, instance and app URL included,
	// so a replaced managed instance keeps the connections the caller marks for reauth.
	UpdateAnalyticsProvider(ctx context.Context, p *core.AnalyticsProvider) error
	AnalyticsProvider(ctx context.Context, id string) (*core.AnalyticsProvider, error)
	AnalyticsProviderByURL(ctx context.Context, appURL string) (*core.AnalyticsProvider, error)
	AnalyticsProviders(ctx context.Context) ([]core.AnalyticsProvider, error)
	DeleteAnalyticsProvider(ctx context.Context, id string) error
	// UpsertAnalyticsConnection matches on (provider, grant) and updates that row on re-grant.
	UpsertAnalyticsConnection(ctx context.Context, c *core.AnalyticsConnection) error
	AnalyticsConnection(ctx context.Context, id string) (*core.AnalyticsConnection, error)
	AnalyticsConnections(ctx context.Context) ([]core.AnalyticsConnection, error)
	// SetAnalyticsConnectionTokens writes the sealed tokens and refresh time of c.ID only.
	SetAnalyticsConnectionTokens(ctx context.Context, c *core.AnalyticsConnection) error
	SetAnalyticsConnectionState(ctx context.Context, id, status, problemCode string) error
	SetAnalyticsConnectionSites(ctx context.Context, id, siteCacheJSON string) error
	DeleteAnalyticsConnection(ctx context.Context, id string) error
	// PutAnalyticsBinding inserts or replaces the binding of (service, environment). Only
	// production environments of the org's services take one.
	PutAnalyticsBinding(ctx context.Context, b *core.AnalyticsBinding) error
	AnalyticsBinding(ctx context.Context, serviceID, environmentID string) (*core.AnalyticsBinding, error)
	AnalyticsBindings(ctx context.Context) ([]core.AnalyticsBinding, error)
	DeleteAnalyticsBinding(ctx context.Context, serviceID, environmentID string) error
	PutAnalyticsDiscovery(ctx context.Context, d *core.AnalyticsDiscovery) error
	AnalyticsDiscovery(ctx context.Context, serviceID, environmentID string) (*core.AnalyticsDiscovery, error)
}

// OwnedDNSRecord is one DNS record Berth created in an organization's zone for a custom
// domain, identified by the provider's record id. Only these are ever changed or deleted.
type OwnedDNSRecord struct {
	OrgID      string    `json:"org_id"`
	Hostname   string    `json:"hostname"`
	ProviderID string    `json:"provider_id"`
	Zone       string    `json:"zone"`
	Type       string    `json:"type"` // A | AAAA | CNAME
	Value      string    `json:"value"`
	RecordID   string    `json:"record_id"`
	CreatedAt  time.Time `json:"created_at"`
}

// PushHead is the latest push webhook processed for a branch (P1).
type PushHead struct {
	OrgID        string    `json:"org_id"`
	ConnectionID string    `json:"connection_id,omitempty"` // empty: GitHub
	RepoID       int64     `json:"repo_id"`
	Branch       string    `json:"branch"`
	SHA          string    `json:"sha"`
	PushedAt     time.Time `json:"pushed_at"`
}
