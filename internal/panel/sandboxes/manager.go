package sandboxes

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/sandboxtoken"
)

const (
	// SystemSettingKey stores platform-wide sandbox policy under system_settings.
	SystemSettingKey = "sandbox_settings"

	sandboxEnvSecretPurpose    = "sandbox-env"
	sandboxEgressSecretPurpose = "sandbox-egress-secret"
	sandboxStartupEnvPurpose   = "sandbox-startup-env"
	registryCredSecretPurpose  = "registry-credential"
	defaultCreateTimeout       = 180 * time.Second
	defaultDestroyTimeout      = 45 * time.Second // as defaultStopTimeout
	defaultStopTimeout         = 45 * time.Second // the node waits up to 20 s for the startup process
	defaultFileOpTimeout       = 30 * time.Second
	defaultSnapshotTimeout     = 5 * time.Minute
	defaultPoolSyncTimeout     = 15 * time.Second
	defaultReaperInterval      = 15 * time.Second
	defaultListLimit           = 50
	maxListLimit               = 200
)

// InputError reports a client-safe input validation failure.
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Message }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// StateError reports a conflict with the sandbox's current lifecycle state.
type StateError struct {
	Message string
}

func (e *StateError) Error() string { return e.Message }
func (e *StateError) Unwrap() error { return core.ErrConflict }

// UnavailableError reports missing cluster capability or unavailable node/service.
type UnavailableError struct {
	Message string
	Err     error
}

func (e *UnavailableError) Error() string { return e.Message }
func (e *UnavailableError) Unwrap() error { return e.Err }

// Secrets seals and opens org-scoped secrets (*secrets.Box satisfies it).
type Secrets interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// AgentClient sends control commands and opens streaming execs on worker nodes (*agentsrv.Registry satisfies it).
type AgentClient interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	OpenSandboxExec(ctx context.Context, nodeID string, start *agentpb.SandboxExecStart) (core.SandboxExecStream, error)
	ConnectedNodes() []string
	Sandboxes(nodeID string) bool
}

// NodePicker selects a worker node for sandbox placement (*scheduler.Scheduler satisfies it).
type NodePicker interface {
	PickSandboxNode(ctx context.Context, req scheduler.SandboxPlacementRequest) (core.Node, error)
}

// QuotaChecker enforces per-org sandbox quotas.
type QuotaChecker interface {
	CheckSandbox(ctx context.Context, os store.OrgStore, cpuMilli, memoryMB int) error
}

// StorageQuotaChecker is optionally implemented alongside QuotaChecker to enforce retained
// sandbox storage (persistent volumes + memory checkpoints) and paused sandbox count quotas.
type StorageQuotaChecker interface {
	CheckSandboxStorage(ctx context.Context, os store.OrgStore, addStorageMB int64) error
	CheckSandboxPause(ctx context.Context, os store.OrgStore, addStorageMB int64) error
}

// RouteRefresher pushes updated Traefik routes to ingress nodes (*routing.Refresher satisfies it).
type RouteRefresher interface {
	RefreshRoutes(ctx context.Context) error
}

// SnapshotS3Target holds the resolved S3 target and optional encryption keys for one snapshot operation.
type SnapshotS3Target struct {
	Target         *agentpb.S3Target
	KeyPrefix      string
	Encryption     *agentpb.BackupEncryption
	DecryptionKeys []*agentpb.BackupEncryption
}

// SnapshotS3Resolver resolves an org's S3 object storage target and backup encryption keys for P1b snapshots.
type SnapshotS3Resolver interface {
	ResolveSnapshotS3(ctx context.Context, orgID, scopeID string) (*SnapshotS3Target, error)
}

// SnapshotS3Deleter is optionally implemented alongside SnapshotS3Resolver to remove the remote S3
// archive object when DeleteSnapshot removes a snapshot record.
type SnapshotS3Deleter interface {
	DeleteSnapshotObject(ctx context.Context, orgID, objectKey string) error
}

// AuditRecorder records org-scoped audit entries without secret values.
type AuditRecorder interface {
	Record(ctx context.Context, orgID, actorID, action, target string, meta map[string]any) error
}

type actorCtxKey struct{}
type projectScopeCtxKey struct{}

// WithActor attaches the acting user ID to ctx for audit entries on methods without an explicit actor parameter.
func WithActor(ctx context.Context, actorUserID string) context.Context {
	return context.WithValue(ctx, actorCtxKey{}, actorUserID)
}

func actorFromContext(ctx context.Context) string {
	id, _ := ctx.Value(actorCtxKey{}).(string)
	return id
}

// WithProjectScope marks ctx as restricted to projectID (used by project-scoped routes and members).
func WithProjectScope(ctx context.Context, projectID string) context.Context {
	return context.WithValue(ctx, projectScopeCtxKey{}, projectID)
}

func projectScopeFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(projectScopeCtxKey{}).(string)
	return id, ok
}

// Config configures a sandboxes Manager.
type Config struct {
	Store        store.Store
	Secrets      Secrets
	Agents       AgentClient
	Nodes        NodePicker
	Quota        QuotaChecker
	Routes       RouteRefresher
	Certs        core.CertRequester
	Snapshots    SnapshotS3Resolver
	Audit        AuditRecorder
	BaseDomain   string
	DataDomain   string
	PublicIP     string
	KeyRing      *sandboxtoken.KeyRing
	RegistryAddr func() string
	// ImageDigest resolves a tag of a public image to its digest. Nil leaves template images as tags.
	ImageDigest    func(ctx context.Context, image string) (string, error)
	CreateTimeout  time.Duration
	ReaperInterval time.Duration
	Now            func() time.Time
	Log            *slog.Logger
}

// CreateInput describes a request to create and start one isolated sandbox.
type CreateInput struct {
	Name                 string                          `json:"name,omitempty"`
	ProjectID            string                          `json:"project_id,omitempty"`
	Template             string                          `json:"template,omitempty"`
	TemplateID           string                          `json:"template_id,omitempty"`
	Image                string                          `json:"image,omitempty"`
	RegistryCredentialID string                          `json:"registry_credential_id,omitempty"`
	NodeID               string                          `json:"node_id,omitempty"`
	CPUMilli             int                             `json:"cpu_milli,omitempty"`
	MemoryMB             int                             `json:"memory_mb,omitempty"`
	DiskMB               int                             `json:"disk_mb,omitempty"`
	PidsLimit            int                             `json:"pids_limit,omitempty"`
	NetworkMode          core.SandboxNetworkMode         `json:"network_mode,omitempty"`
	EgressAllowlist      []string                        `json:"egress_allowlist,omitempty"`
	EgressSecrets        []core.SandboxEgressSecretInput `json:"egress_secrets,omitempty"`
	RuntimeMode          core.SandboxRuntimeMode         `json:"runtime_mode,omitempty"`
	RootfsMode           core.SandboxRootfsMode          `json:"rootfs_mode,omitempty"`
	StorageMode          core.SandboxStorageMode         `json:"storage_mode,omitempty"`
	WorkspaceMode        core.SandboxWorkspaceMode       `json:"workspace_mode,omitempty"`
	LifecycleMode        core.SandboxLifecycleMode       `json:"lifecycle_mode,omitempty"`
	IdleAction           core.SandboxIdleAction          `json:"idle_action,omitempty"`
	ExternalUserID       string                          `json:"external_user_id,omitempty"`
	IdleTimeoutSeconds   int                             `json:"idle_timeout_seconds,omitempty"`
	Env                  map[string]string               `json:"env,omitempty"`
	FromSnapshotID       string                          `json:"from_snapshot_id,omitempty"`
	Startup              *core.SandboxStartupInput       `json:"startup,omitempty"`
	ProjectScoped        bool                            `json:"-"`
}

// ExecResult is the aggregated output of one synchronous sandbox exec.
type ExecResult struct {
	ExitCode     int    `json:"exit_code"`
	Stdout       string `json:"stdout"`
	Stderr       string `json:"stderr"`
	DurationMS   int64  `json:"duration_ms"`
	TimedOut     bool   `json:"timed_out"`
	Truncated    bool   `json:"truncated"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// ExposePortResult is returned when a temporary HTTPS preview port is exposed on a sandbox.
type ExposePortResult struct {
	Port        core.SandboxPreviewPort `json:"port"`
	URL         string                  `json:"url"`
	AccessToken string                  `json:"access_token,omitempty"`
}

type sandboxLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Manager coordinates sandbox lifecycle, exec streams, file ops, preview ports, snapshots, and reaping.
type Manager struct {
	store          store.Store
	secrets        Secrets
	agents         AgentClient
	nodes          NodePicker
	quota          QuotaChecker
	routes         RouteRefresher
	certsMu        sync.RWMutex
	certs          core.CertRequester
	snapshots      SnapshotS3Resolver
	audit          AuditRecorder
	baseDomain     string
	dataDomain     string
	publicIP       string
	keyRing        *sandboxtoken.KeyRing
	revocations    *sandboxtoken.RevocationList
	revHydrateMu   sync.Mutex
	revHydrated    bool
	registryAddr   func() string
	imageDigest    func(ctx context.Context, image string) (string, error)
	createTimeout  time.Duration
	reaperInterval time.Duration
	now            func() time.Time
	log            *slog.Logger

	creatingMu sync.Mutex
	creating   map[string]struct{}

	sbxLocksMu sync.Mutex
	sbxLocks   map[string]*sandboxLockEntry

	pendingMu   sync.Mutex
	pending     map[string]*pendingTransition
	pendingWake chan struct{}

	removing         sync.Map // IDs of sandboxes whose recorded removal is being sent
	retryingRemovals atomic.Bool

	idleRetryMu sync.Mutex
	idleRetry   map[string]int // consecutive failed idle stops or pauses

	meter meteringState
}

// New constructs a sandboxes Manager.
func New(cfg Config) *Manager {
	if cfg.CreateTimeout <= 0 {
		cfg.CreateTimeout = defaultCreateTimeout
	}
	if cfg.ReaperInterval <= 0 {
		cfg.ReaperInterval = defaultReaperInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	kr := cfg.KeyRing
	if kr == nil {
		var err error
		kr, err = sandboxtoken.NewEphemeralKeyRing()
		if err != nil {
			cfg.Log.Warn("generate ephemeral sandbox token key ring", "err", err)
		}
	}
	return &Manager{
		store:          cfg.Store,
		secrets:        cfg.Secrets,
		agents:         cfg.Agents,
		nodes:          cfg.Nodes,
		quota:          cfg.Quota,
		routes:         cfg.Routes,
		certs:          cfg.Certs,
		snapshots:      cfg.Snapshots,
		audit:          cfg.Audit,
		baseDomain:     strings.TrimSpace(cfg.BaseDomain),
		dataDomain:     strings.TrimSpace(cfg.DataDomain),
		publicIP:       strings.TrimSpace(cfg.PublicIP),
		keyRing:        kr,
		revocations:    sandboxtoken.NewRevocationList(),
		registryAddr:   cfg.RegistryAddr,
		imageDigest:    cfg.ImageDigest,
		createTimeout:  cfg.CreateTimeout,
		reaperInterval: cfg.ReaperInterval,
		now:            func() time.Time { return cfg.Now().UTC() },
		log:            cfg.Log,
		creating:       map[string]struct{}{},
		sbxLocks:       map[string]*sandboxLockEntry{},
		pending:        map[string]*pendingTransition{},
		pendingWake:    make(chan struct{}, 1),
		idleRetry:      map[string]int{},
	}
}

// SetCerts wires the certificate requester so preview port changes trigger TLS issuance.
func (m *Manager) SetCerts(c core.CertRequester) {
	m.certsMu.Lock()
	m.certs = c
	m.certsMu.Unlock()
}

func (m *Manager) notifyCerts() {
	m.certsMu.RLock()
	c := m.certs
	m.certsMu.RUnlock()
	if c != nil {
		c.DomainsChanged()
	}
}

func (m *Manager) currentRegistryAddr() string {
	if m.registryAddr == nil {
		return ""
	}
	return strings.TrimSpace(m.registryAddr())
}

func (m *Manager) markCreating(id string) func() {
	m.creatingMu.Lock()
	if m.creating == nil {
		m.creating = map[string]struct{}{}
	}
	m.creating[id] = struct{}{}
	m.creatingMu.Unlock()
	return func() {
		m.creatingMu.Lock()
		delete(m.creating, id)
		m.creatingMu.Unlock()
	}
}

func (m *Manager) isCreating(id string) bool {
	m.creatingMu.Lock()
	_, ok := m.creating[id]
	m.creatingMu.Unlock()
	return ok
}

// lockSandbox acquires a per-sandbox mutex and releases + prunes the map entry when refcount drops to 0.
func (m *Manager) lockSandbox(id string) func() {
	m.sbxLocksMu.Lock()
	if m.sbxLocks == nil {
		m.sbxLocks = map[string]*sandboxLockEntry{}
	}
	e := m.sbxLocks[id]
	if e == nil {
		e = &sandboxLockEntry{}
		m.sbxLocks[id] = e
	}
	e.refs++
	m.sbxLocksMu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		m.sbxLocksMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(m.sbxLocks, id)
		}
		m.sbxLocksMu.Unlock()
	}
}

// Templates returns the built-in sandbox runtime template catalog.
func (m *Manager) Templates() []core.SandboxTemplate { return Templates() }

// PlatformSettings loads the platform-wide sandbox policy.
func (m *Manager) PlatformSettings(ctx context.Context) (core.SandboxPlatformSettings, error) {
	raw, err := m.store.System().SystemSetting(ctx, SystemSettingKey)
	if errors.Is(err, core.ErrNotFound) {
		return core.SandboxPlatformSettings{}, nil
	}
	if err != nil {
		return core.SandboxPlatformSettings{}, fmt.Errorf("load sandbox platform settings: %w", err)
	}
	var out core.SandboxPlatformSettings
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return core.SandboxPlatformSettings{}, fmt.Errorf("decode sandbox platform settings: %w", err)
		}
	}
	return out, nil
}

// UpdatePlatformSettings validates and persists platform-wide sandbox settings and pushes
// SandboxPoolSync to connected sandbox-capable workers.
func (m *Manager) UpdatePlatformSettings(ctx context.Context, settings core.SandboxPlatformSettings) error {
	var prepull []string
	for _, raw := range settings.PrepullTemplates {
		tpl, ok := LookupTemplate(raw)
		if !ok {
			return invalid("prepull_templates", fmt.Sprintf("unknown sandbox template %q", raw))
		}
		if !slices.Contains(prepull, tpl.Key) {
			prepull = append(prepull, tpl.Key)
		}
	}
	sort.Strings(prepull)

	warmPool := map[string]int{}
	for rawKey, count := range settings.WarmPool {
		tpl, ok := LookupTemplate(rawKey)
		if !ok {
			return invalid("warm_pool", fmt.Sprintf("unknown sandbox template %q", rawKey))
		}
		if count < 0 || count > maxWarmPoolPerTpl {
			return invalid("warm_pool", fmt.Sprintf("warm pool count for %q must be between 0 and %d", tpl.Key, maxWarmPoolPerTpl))
		}
		if count > 0 {
			warmPool[tpl.Key] = count
		}
	}
	if len(warmPool) == 0 {
		warmPool = nil
	}
	normalized := core.SandboxPlatformSettings{
		AllowStandardRuntime: settings.AllowStandardRuntime,
		PrepullTemplates:     prepull,
		WarmPool:             warmPool,
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("encode sandbox platform settings: %w", err)
	}
	if err := m.store.System().PutSystemSetting(ctx, SystemSettingKey, b); err != nil {
		return fmt.Errorf("save sandbox platform settings: %w", err)
	}
	m.syncPoolAllNodes(ctx, normalized)
	return nil
}

// Create validates input, checks org quota, places a sandbox on an eligible worker node,
// persists encrypted environment variables, and starts the container synchronously.
func (m *Manager) Create(ctx context.Context, orgID, actorUserID string, in CreateInput) (*core.Sandbox, error) {
	name := strings.TrimSpace(in.Name)
	if !validSandboxName(name) {
		return nil, invalid("name", fmt.Sprintf("name must be at most %d characters with no control characters", maxSandboxNameLen))
	}
	extUserID := strings.TrimSpace(in.ExternalUserID)
	if !validExternalUserID(extUserID) {
		return nil, invalid("external_user_id", "external_user_id must be at most 128 characters with no control characters")
	}

	os := m.store.Org(orgID)

	// Validate org-scoped ProjectID before policy/quota/placement checks so a cross-org ID
	// always returns 404 (Hard Rule 2) and tombstoned projects cannot gain new sandboxes.
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID != "" {
		p, err := os.Project(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if p.Deleting {
			return nil, &StateError{Message: "project is being deleted"}
		}
	}

	// Optional P1b snapshot restore source (loaded early so omitting both template and image
	// can inherit the snapshot's template/image).
	scopedProj, ctxProjectScoped := projectScopeFromContext(ctx)
	projectScoped := in.ProjectScoped || ctxProjectScoped
	if projectScoped && projectID == "" {
		projectID = scopedProj
	}
	fromSnapID := strings.TrimSpace(in.FromSnapshotID)
	var snap *core.SandboxSnapshot
	if fromSnapID != "" {
		var err error
		snap, err = os.SandboxSnapshot(ctx, fromSnapID)
		if err != nil {
			return nil, err
		}
		if projectScoped && (projectID == "" || snap.ProjectID != projectID) {
			return nil, fmt.Errorf("sandbox snapshot: %w", core.ErrNotFound)
		}
	}

	tplKey := strings.TrimSpace(in.Template)
	tplID := strings.TrimSpace(in.TemplateID)
	image := strings.TrimSpace(in.Image)
	if tplID == "" && strings.HasPrefix(tplKey, ids.SandboxTemplate+"_") {
		tplID = tplKey
		tplKey = ""
	}
	if projectScoped && tplID != "" {
		return nil, fmt.Errorf("sandbox template: %w", core.ErrNotFound)
	}
	if tplKey == "" && tplID == "" && image == "" && snap != nil {
		if snap.Template != "" {
			// Only inherit a built-in template when the snapshot's image actually matches it,
			// so custom-template/custom-image snapshots never silently boot a built-in image or egress policy.
			if tpl, ok := LookupTemplate(snap.Template); ok && isTemplateImage(tpl, snap.Image) {
				tplKey = tpl.Key
			} else {
				image = snap.Image
			}
		} else {
			image = snap.Image
		}
	}
	sel, err := m.selectImage(ctx, os, tplKey, tplID, image, in.RegistryCredentialID, "")
	if err != nil {
		return nil, err
	}
	customTpl, builtinTpl := sel.custom, sel.builtin
	tplKey, image = sel.template, sel.image
	regCredID := sel.registryCredentialID
	agentTemplate := ""
	if builtinTpl != nil {
		agentTemplate = builtinTpl.Key
	}

	cpuMilli := in.CPUMilli
	if cpuMilli == 0 && customTpl != nil {
		cpuMilli = customTpl.CPUMilli
	}
	if cpuMilli == 0 && builtinTpl != nil {
		cpuMilli = builtinTpl.DefaultCPUMilli
	}
	if cpuMilli == 0 {
		cpuMilli = core.DefaultSandboxCPUMilli
	}
	if cpuMilli < core.MinSandboxCPUMilli || cpuMilli > core.MaxSandboxCPUMilliLimit {
		return nil, invalid("cpu_milli", fmt.Sprintf("cpu_milli must be between %d and %d", core.MinSandboxCPUMilli, core.MaxSandboxCPUMilliLimit))
	}

	memoryMB := in.MemoryMB
	if memoryMB == 0 && customTpl != nil {
		memoryMB = customTpl.MemoryMB
	}
	if memoryMB == 0 && builtinTpl != nil {
		memoryMB = builtinTpl.DefaultMemoryMB
	}
	if memoryMB == 0 {
		memoryMB = core.DefaultSandboxMemoryMB
	}
	if memoryMB < core.MinSandboxMemoryMB || memoryMB > core.MaxSandboxMemoryMBLimit {
		return nil, invalid("memory_mb", fmt.Sprintf("memory_mb must be between %d and %d", core.MinSandboxMemoryMB, core.MaxSandboxMemoryMBLimit))
	}

	storageMode := in.StorageMode
	if storageMode == "" && builtinTpl != nil {
		storageMode = builtinTpl.DefaultStorageMode
	}
	if storageMode == "" {
		storageMode = core.SandboxStorageTmpfs
	}
	if !core.ValidSandboxStorageMode(storageMode) {
		return nil, invalid("storage_mode", "storage_mode must be tmpfs or volume")
	}

	workspaceMode := in.WorkspaceMode
	if workspaceMode == "" {
		workspaceMode = core.SandboxWorkspaceWrite
	}
	if !core.ValidSandboxWorkspaceMode(workspaceMode) {
		return nil, invalid("workspace_mode", "workspace_mode must be workspace-write or read-only")
	}
	if workspaceMode == core.SandboxWorkspaceReadOnly && storageMode == core.SandboxStorageTmpfs && snap != nil {
		return nil, invalid("workspace_mode", "workspace_mode=read-only with from_snapshot_id requires storage_mode=volume")
	}

	lifecycleMode := in.LifecycleMode
	if lifecycleMode == "" && builtinTpl != nil {
		lifecycleMode = builtinTpl.DefaultLifecycleMode
	}
	if lifecycleMode == "" {
		lifecycleMode = core.SandboxLifecycleEphemeral
	}
	if !core.ValidSandboxLifecycleMode(lifecycleMode) {
		return nil, invalid("lifecycle_mode", "lifecycle_mode must be ephemeral or persistent")
	}

	idleAction := in.IdleAction
	if idleAction == "" {
		if lifecycleMode == core.SandboxLifecyclePersistent && storageMode == core.SandboxStorageVolume {
			idleAction = core.SandboxIdleStop
		} else {
			idleAction = core.SandboxIdleKill
		}
	}
	if !core.ValidSandboxIdleAction(idleAction) {
		return nil, invalid("idle_action", "idle_action must be kill, stop, or pause")
	}
	if idleAction == core.SandboxIdleStop && storageMode != core.SandboxStorageVolume {
		return nil, invalid("idle_action", "idle_action=stop requires storage_mode=volume")
	}

	diskMB := in.DiskMB
	explicitDisk := in.DiskMB > 0
	if diskMB == 0 && customTpl != nil {
		diskMB = customTpl.DiskMB
	}
	if diskMB == 0 && builtinTpl != nil {
		diskMB = builtinTpl.DefaultDiskMB
	}
	if diskMB == 0 {
		if storageMode == core.SandboxStorageVolume {
			diskMB = 2048
		} else {
			diskMB = core.DefaultSandboxDiskMB
		}
	}
	if storageMode == core.SandboxStorageVolume {
		if diskMB < core.MinSandboxVolumeDiskMB || diskMB > core.MaxSandboxVolumeDiskMBLimit {
			return nil, invalid("disk_mb", fmt.Sprintf("disk_mb for volume storage must be between %d and %d", core.MinSandboxVolumeDiskMB, core.MaxSandboxVolumeDiskMBLimit))
		}
	} else {
		if diskMB < core.MinSandboxDiskMB || diskMB > core.MaxSandboxDiskMBLimit {
			return nil, invalid("disk_mb", fmt.Sprintf("disk_mb must be between %d and %d", core.MinSandboxDiskMB, core.MaxSandboxDiskMBLimit))
		}
		if maxTmpfs := core.MaxSandboxTmpfsDiskMB(memoryMB); diskMB > maxTmpfs {
			if !explicitDisk {
				diskMB = maxTmpfs
			} else {
				return nil, invalid("disk_mb", fmt.Sprintf("disk_mb (%d MB) exceeds the tmpfs limit (%d MB, 75%% of %d MB memory_mb); increase memory_mb or use storage_mode=volume", diskMB, maxTmpfs, memoryMB))
			}
		}
	}

	pidsLimit := in.PidsLimit
	if pidsLimit == 0 && customTpl != nil {
		pidsLimit = customTpl.PidsLimit
	}
	if pidsLimit == 0 {
		pidsLimit = core.DefaultSandboxPids
	}
	if pidsLimit < core.MinSandboxPids || pidsLimit > core.MaxSandboxPids {
		return nil, invalid("pids_limit", fmt.Sprintf("pids_limit must be between %d and %d", core.MinSandboxPids, core.MaxSandboxPids))
	}

	egressSecrets, egressSecMeta, egressSecHosts, egressSecRedact, err := validateEgressSecrets(in.EgressSecrets)
	if err != nil {
		return nil, err
	}

	networkMode := in.NetworkMode
	if networkMode == "" && len(egressSecrets) > 0 {
		networkMode = core.SandboxNetworkAllowlist
	}
	if networkMode == "" && customTpl != nil {
		networkMode = customTpl.NetworkMode
	}
	if networkMode == "" && builtinTpl != nil && builtinTpl.DefaultNetworkMode != "" {
		networkMode = builtinTpl.DefaultNetworkMode
	}
	if networkMode == "" {
		networkMode = core.SandboxNetworkIsolated
	}
	if !core.ValidSandboxNetworkMode(networkMode) {
		return nil, invalid("network_mode", "network_mode must be isolated, internet, or allowlist")
	}
	if len(egressSecrets) > 0 && networkMode != core.SandboxNetworkAllowlist {
		return nil, invalid("egress_secrets", "egress_secrets requires network_mode=allowlist")
	}
	rawAllowlist := in.EgressAllowlist
	if len(rawAllowlist) == 0 && networkMode == core.SandboxNetworkAllowlist {
		if customTpl != nil {
			rawAllowlist = customTpl.EgressAllowlist
		} else if builtinTpl != nil {
			rawAllowlist = builtinTpl.DefaultEgressAllowlist
		}
	}
	if len(egressSecHosts) > 0 {
		rawAllowlist = append(slices.Clone(rawAllowlist), egressSecHosts...)
	}
	allowlist := core.NormalizeEgressAllowlist(rawAllowlist)
	if networkMode == core.SandboxNetworkAllowlist {
		if len(allowlist) == 0 {
			return nil, invalid("egress_allowlist", "egress_allowlist requires at least one domain when network_mode is allowlist")
		}
		if len(allowlist) > core.MaxSandboxEgressDomains {
			return nil, invalid("egress_allowlist", fmt.Sprintf("at most %d egress domains are allowed", core.MaxSandboxEgressDomains))
		}
		for _, dom := range allowlist {
			if !validEgressPattern(dom) {
				return nil, invalid("egress_allowlist", fmt.Sprintf("invalid egress domain pattern %q", dom))
			}
		}
	} else if len(allowlist) > 0 {
		return nil, invalid("egress_allowlist", "egress_allowlist is only allowed when network_mode is allowlist")
	}

	runtimeMode := in.RuntimeMode
	if runtimeMode == "" && customTpl != nil {
		runtimeMode = customTpl.RuntimeMode
	}
	if runtimeMode == "" {
		runtimeMode = core.SandboxRuntimeRunsc
	}
	if !core.ValidSandboxRuntimeMode(runtimeMode) {
		return nil, invalid("runtime_mode", "runtime_mode must be runsc or standard")
	}
	if runtimeMode == core.SandboxRuntimeStandard {
		settings, err := m.PlatformSettings(ctx)
		if err != nil {
			return nil, err
		}
		if !settings.AllowStandardRuntime {
			return nil, fmt.Errorf("standard runtime is disabled by platform policy: %w", core.ErrForbidden)
		}
	}

	rootfsMode := in.RootfsMode
	if rootfsMode == "" && customTpl != nil {
		rootfsMode = customTpl.RootfsMode
	}
	if rootfsMode == "" {
		rootfsMode = core.SandboxRootfsReadonly
	}
	if !core.ValidSandboxRootfsMode(rootfsMode) {
		return nil, invalid("rootfs_mode", "rootfs_mode must be readonly or writable")
	}

	idleSec := in.IdleTimeoutSeconds
	if idleSec == 0 && customTpl != nil {
		idleSec = customTpl.IdleTimeoutSeconds
	}
	if idleSec == 0 {
		idleSec = core.DefaultSandboxIdleTimeoutSeconds
	}
	if idleSec < core.MinSandboxIdleTimeoutSeconds || idleSec > core.MaxSandboxIdleTimeoutSeconds {
		return nil, invalid("idle_timeout_seconds", fmt.Sprintf("idle_timeout_seconds must be between %d and %d", core.MinSandboxIdleTimeoutSeconds, core.MaxSandboxIdleTimeoutSeconds))
	}

	startupIn := in.Startup
	if startupIn == nil && builtinTpl != nil {
		startupIn = builtinTpl.DefaultStartup
	}
	startup, err := newStartup(startupIn)
	if err != nil {
		return nil, err
	}

	mergedEnv := map[string]string{}
	if customTpl != nil && len(customTpl.EnvCiphertext) > 0 {
		tplEnv, err := m.openCustomTemplateEnv(ctx, orgID, customTpl)
		if err != nil {
			return nil, err
		}
		for k, v := range tplEnv {
			mergedEnv[k] = v
		}
	}
	for k, v := range in.Env {
		mergedEnv[k] = v
	}
	if len(mergedEnv) == 0 {
		mergedEnv = nil
	}
	envMeta, redactVals, err := validateEnv(mergedEnv, "env")
	if err != nil {
		return nil, err
	}

	// Optional org-scoped private registry credential.
	regAuth, err := m.openRegistryAuth(ctx, os, orgID, image, regCredID)
	if err != nil {
		return nil, err
	}

	var snapS3 *SnapshotS3Target
	var snapS3Secrets []string
	if snap != nil {
		if m.snapshots == nil {
			return nil, &UnavailableError{Message: "sandbox snapshot restore requires object storage"}
		}
		snapS3, err = m.snapshots.ResolveSnapshotS3(ctx, orgID, snap.ID)
		if err != nil {
			return nil, err
		}
		snapS3Secrets = collectS3Secrets(snapS3)
		defer clearSnapshotS3(snapS3)
	}

	redactVals = append(slices.Clone(redactVals), startup.redact...)
	createSecrets := make([]string, 0, len(redactVals)+len(egressSecRedact)+len(snapS3Secrets)+2)
	createSecrets = append(createSecrets, redactVals...)
	createSecrets = append(createSecrets, egressSecRedact...)
	createSecrets = append(createSecrets, snapS3Secrets...)
	if regAuth != nil && regAuth.Password != "" {
		createSecrets = append(createSecrets, regAuth.Password, regAuth.Username+":"+regAuth.Password)
	}
	if len(egressSecRedact) > 0 {
		redactVals = append(slices.Clone(redactVals), egressSecRedact...)
	}

	sbxID := ids.New(ids.Sandbox)
	var envCT, envNonce []byte
	if len(mergedEnv) > 0 {
		if m.secrets == nil {
			return nil, &UnavailableError{Message: "secret encryption is unavailable"}
		}
		rawEnv, err := json.Marshal(mergedEnv)
		if err != nil {
			return nil, fmt.Errorf("encode sandbox env: %w", err)
		}
		envCT, envNonce, err = m.secrets.SealOrgSecret(ctx, orgID, sandboxEnvSecretPurpose, sbxID, rawEnv)
		clear(rawEnv)
		if err != nil {
			return nil, fmt.Errorf("seal sandbox env: %w", err)
		}
	}
	var esCT, esNonce []byte
	if len(egressSecrets) > 0 {
		if m.secrets == nil {
			return nil, &UnavailableError{Message: "secret encryption is unavailable"}
		}
		rawES, err := json.Marshal(egressSecrets)
		if err != nil {
			return nil, fmt.Errorf("encode sandbox egress secrets: %w", err)
		}
		esCT, esNonce, err = m.secrets.SealOrgSecret(ctx, orgID, sandboxEgressSecretPurpose, sbxID, rawES)
		clear(rawES)
		if err != nil {
			return nil, fmt.Errorf("seal sandbox egress secrets: %w", err)
		}
	}

	suCT, suNonce, err := m.sealStartupEnv(ctx, orgID, sbxID, startup)
	if err != nil {
		return nil, err
	}

	if m.nodes == nil || m.agents == nil {
		return nil, &UnavailableError{Message: "sandbox scheduling is unavailable"}
	}
	node, err := m.nodes.PickSandboxNode(ctx, scheduler.SandboxPlacementRequest{
		OrgID:                  orgID,
		NodeID:                 strings.TrimSpace(in.NodeID),
		MemoryMB:               memoryMB,
		RequireRunsc:           runtimeMode == core.SandboxRuntimeRunsc,
		RequireEgressIsolation: networkMode != core.SandboxNetworkIsolated,
		Persistent:             lifecycleMode == core.SandboxLifecyclePersistent || storageMode == core.SandboxStorageVolume,
		Architectures:          imageArchitectures(image),
		RequireStartup:         startup.spec != nil,
	})
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		return nil, &UnavailableError{Message: sandboxPlacementMessage(err), Err: err}
	}

	now := m.now()
	idleDur := time.Duration(idleSec) * time.Second
	var hardExp time.Time
	if lifecycleMode != core.SandboxLifecyclePersistent {
		hardExp = now.Add(core.MaxSandboxHardLifetime)
	}
	volumeName := ""
	if storageMode == core.SandboxStorageVolume {
		volumeName = sandboxVolumeName(orgID, sbxID)
	}
	creatingDur := max(idleDur, m.createTimeout+reconcileCreatingGrace)
	sbx := &core.Sandbox{
		ID:                      sbxID,
		OrgID:                   orgID,
		ProjectID:               projectID,
		CreatedBy:               actorUserID,
		Name:                    name,
		Template:                tplKey,
		Image:                   image,
		RegistryCredentialID:    regCredID,
		NodeID:                  node.ID,
		Status:                  core.SandboxCreating,
		CPUMilli:                cpuMilli,
		MemoryMB:                memoryMB,
		DiskMB:                  diskMB,
		PidsLimit:               pidsLimit,
		NetworkMode:             networkMode,
		EgressAllowlist:         allowlist,
		RuntimeMode:             runtimeMode,
		RootfsMode:              rootfsMode,
		StorageMode:             storageMode,
		WorkspaceMode:           workspaceMode,
		LifecycleMode:           lifecycleMode,
		IdleAction:              idleAction,
		VolumeName:              volumeName,
		ExternalUserID:          extUserID,
		TokenEpoch:              1,
		CheckpointState:         core.SandboxCheckpointNone,
		EnvCiphertext:           envCT,
		EnvNonce:                envNonce,
		EnvMeta:                 envMeta,
		EgressSecretsCiphertext: esCT,
		EgressSecretsNonce:      esNonce,
		EgressSecretsMeta:       egressSecMeta,
		Startup:                 startup.spec,
		StartupEnvCiphertext:    suCT,
		StartupEnvNonce:         suNonce,
		FromSnapshotID:          fromSnapID,
		IdleTimeoutSeconds:      idleSec,
		LastActivityAt:          now,
		ExpiresAt:               clampExpiry(now.Add(creatingDur), hardExp),
		HardExpiresAt:           hardExp,
		CreatedAt:               now,
	}

	// Register in-flight creation BEFORE persisting the creating row or invoking the agent
	// so a concurrent ReconcileHello never destroys the container or fails the row mid-create.
	unmarkCreating := m.markCreating(sbx.ID)
	defer unmarkCreating()

	// Hold per-org quota lock only across CheckSandbox + CreateSandbox row persistence so
	// concurrent creates cannot bypass MaxSandboxes while slow image pulls run in parallel.
	unlock := quota.Lock(orgID)
	if m.quota != nil {
		if err := m.quota.CheckSandbox(ctx, os, cpuMilli, memoryMB); err != nil {
			unlock()
			return nil, err
		}
		if storageMode == core.SandboxStorageVolume {
			if sq, ok := m.quota.(StorageQuotaChecker); ok {
				if err := sq.CheckSandboxStorage(ctx, os, int64(diskMB)); err != nil {
					unlock()
					return nil, err
				}
			}
		}
	}
	if err := os.CreateSandbox(ctx, sbx); err != nil {
		unlock()
		return nil, fmt.Errorf("create sandbox record: %w", err)
	}
	unlock()

	var pbEgressSecrets []*agentpb.SandboxEgressSecret
	for _, es := range egressSecrets {
		pbEgressSecrets = append(pbEgressSecrets, &agentpb.SandboxEgressSecret{
			Name:           es.Name,
			TargetBaseUrl:  es.TargetBaseURL,
			HeaderName:     es.HeaderName,
			HeaderPrefix:   es.HeaderPrefix,
			SecretValue:    es.Value,
			EnvBaseUrl:     es.EnvBaseURL,
			EnvPlaceholder: es.EnvPlaceholder,
		})
	}
	var hardDeadlineUnix int64
	if !hardExp.IsZero() {
		hardDeadlineUnix = hardExp.Unix()
	}
	createReq := &agentpb.CreateSandbox{
		SandboxId:        sbx.ID,
		OrgId:            orgID,
		Image:            image,
		RegistryAuth:     regAuth,
		CpuMilli:         int32(cpuMilli),
		MemoryMb:         int32(memoryMB),
		DiskMb:           int32(diskMB),
		PidsLimit:        int32(pidsLimit),
		NetworkMode:      string(networkMode),
		EgressAllowlist:  allowlist,
		EgressSecrets:    pbEgressSecrets,
		UseRunsc:         runtimeMode == core.SandboxRuntimeRunsc,
		ReadonlyRootfs:   rootfsMode == core.SandboxRootfsReadonly,
		Env:              mergedEnv,
		Redact:           redactVals,
		HardDeadlineUnix: hardDeadlineUnix,
		Template:         agentTemplate,
		StorageMode:      string(storageMode),
		WorkspaceMode:    string(workspaceMode),
		VolumeName:       volumeName,
		TokenEpoch:       int32(sbx.TokenEpoch),
		Persistent:       lifecycleMode == core.SandboxLifecyclePersistent,
		Startup:          startup.proto(),
		NestedSandbox:    imageNestsSandbox(image),
	}
	if snap != nil && snapS3 != nil {
		createReq.SnapshotS3 = snapS3.Target
		createReq.SnapshotKey = snap.StorageKey
		createReq.SnapshotEncryption = snapS3.Encryption
		createReq.SnapshotDecryptionKeys = snapS3.DecryptionKeys
	}

	callCtx, cancel := context.WithTimeout(ctx, m.createTimeout)
	res, sendErr := m.agents.Send(callCtx, node.ID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: createReq},
	})
	cancel()

	if sendErr != nil || !res.GetOk() {
		rawErr := ""
		if sendErr != nil {
			rawErr = sendErr.Error()
		} else {
			rawErr = res.GetError()
		}
		rawErr = scrubSecrets(rawErr, createSecrets...)
		safeMsg, errField := classifyCreateError(image, regAuth != nil, rawErr)
		safeMsg = scrubSecrets(safeMsg, createSecrets...)
		// Best-effort cleanup of any partially created container on timeout/failure.
		m.bestEffortDestroy(node.ID, orgID, sbx.ID)
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		unlockSbx := m.lockSandbox(sbx.ID)
		if cur, cerr := os.Sandbox(cleanCtx, sbx.ID); cerr == nil && cur.IsActive() {
			_ = os.UpdateSandboxState(cleanCtx, sbx.ID, core.SandboxFailed, "", safeMsg, m.now())
		}
		_ = os.ClearSandboxSecrets(cleanCtx, sbx.ID)
		unlockSbx()
		cleanCancel()

		if sendErr != nil {
			if isSandboxCmdNotDispatched(sendErr) {
				return nil, &UnavailableError{Message: scrubSecrets(sendErr.Error(), createSecrets...), Err: sendErr}
			}
			if errors.Is(sendErr, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				return nil, &UnavailableError{Message: "sandbox creation timed out waiting for the worker node", Err: sendErr}
			}
			return nil, &UnavailableError{Message: "worker node could not start sandbox: " + safeMsg, Err: sendErr}
		}
		if errField != "" {
			return nil, &InputError{Field: errField, Message: safeMsg}
		}
		return nil, &UnavailableError{Message: safeMsg}
	}

	containerID := res.GetCreateSandbox().GetContainerId()
	startedAt := m.now()
	expiresAt := clampExpiry(startedAt.Add(idleDur), hardExp)
	if err := os.UpdateSandboxRunning(ctx, sbx.ID, node.ID, containerID, expiresAt); err != nil {
		m.bestEffortDestroy(node.ID, orgID, sbx.ID)
		safeErr := scrubSecrets(err.Error(), createSecrets...)
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		unlockSbx := m.lockSandbox(sbx.ID)
		if cur, cerr := os.Sandbox(cleanCtx, sbx.ID); cerr == nil && cur.IsActive() {
			_ = os.UpdateSandboxState(cleanCtx, sbx.ID, core.SandboxFailed, "", "mark sandbox running: "+safeErr, m.now())
		}
		_ = os.ClearSandboxSecrets(cleanCtx, sbx.ID)
		unlockSbx()
		cleanCancel()
		if errors.Is(err, core.ErrNotFound) {
			return nil, &StateError{Message: "sandbox was terminated before startup completed"}
		}
		if safeErr != err.Error() {
			return nil, fmt.Errorf("mark sandbox running: %s", safeErr)
		}
		return nil, fmt.Errorf("mark sandbox running: %w", err)
	}
	sbx.Status = core.SandboxRunning
	sbx.ContainerID = containerID
	sbx.ExpiresAt = expiresAt
	sbx.EnvCiphertext = nil
	sbx.EnvNonce = nil
	sbx.EgressSecretsCiphertext = nil
	sbx.EgressSecretsNonce = nil
	sbx.StartupEnvCiphertext = nil
	sbx.StartupEnvNonce = nil
	sbx.DataURL = m.sandboxDataURL(sbx.NodeID, sbx.ID)

	m.recordAudit(ctx, orgID, actorUserID, "sandbox.create", audit.Target("sandbox", sbx.ID), map[string]any{
		"template":         sbx.Template,
		"image":            sbx.Image,
		"network_mode":     string(sbx.NetworkMode),
		"runtime_mode":     string(sbx.RuntimeMode),
		"rootfs_mode":      string(sbx.RootfsMode),
		"storage_mode":     string(sbx.StorageMode),
		"workspace_mode":   string(sbx.WorkspaceMode),
		"lifecycle_mode":   string(sbx.LifecycleMode),
		"idle_action":      string(sbx.IdleAction),
		"external_user_id": sbx.ExternalUserID,
		"node_id":          sbx.NodeID,
		"cpu_milli":        sbx.CPUMilli,
		"memory_mb":        sbx.MemoryMB,
		"disk_mb":          sbx.DiskMB,
		"from_snapshot_id": sbx.FromSnapshotID,
		"startup":          sbx.Startup != nil,
	})
	return sbx, nil
}

func sandboxVolumeName(orgID, sandboxID string) string {
	clean := func(s string) string {
		var b strings.Builder
		for _, r := range strings.ToLower(s) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	return "berth-sbx-" + clean(orgID) + "-" + clean(sandboxID)
}

type sandboxUsageSource interface {
	SandboxUsage(nodeID, sandboxID string) (core.SandboxLiveUsage, bool)
}

func (m *Manager) attachLiveUsage(sbx *core.Sandbox) {
	if sbx == nil || sbx.Status != core.SandboxRunning || sbx.NodeID == "" {
		return
	}
	src, ok := m.agents.(sandboxUsageSource)
	if !ok {
		return
	}
	if u, found := src.SandboxUsage(sbx.NodeID, sbx.ID); found {
		sbx.Usage = &u
	}
}

func defaultSandboxMounts(sbx *core.Sandbox) []core.SandboxMountUsage {
	diskMB := sbx.DiskMB
	if diskMB <= 0 {
		diskMB = core.DefaultSandboxDiskMB
	}
	tmpMB := min(256, max(32, diskMB/2))
	wsFS := "tmpfs"
	if sbx.StorageMode == core.SandboxStorageVolume {
		wsFS = "volume"
	}
	return []core.SandboxMountUsage{
		{Path: "/home/user", Label: "workspace", FSType: wsFS, ReadOnly: sbx.WorkspaceMode == core.SandboxWorkspaceReadOnly, UsedBytes: -1, LimitBytes: int64(diskMB) << 20},
		{Path: "/tmp", Label: "tmp", FSType: "tmpfs", ReadOnly: false, UsedBytes: -1, LimitBytes: int64(tmpMB) << 20},
		{Path: "/", Label: "rootfs", FSType: "overlay", ReadOnly: sbx.RootfsMode != core.SandboxRootfsWritable, UsedBytes: -1, LimitBytes: 0},
	}
}

// List returns sandboxes owned by orgID, newest first.
func (m *Manager) List(ctx context.Context, orgID, status, nodeID string, limit int) ([]core.Sandbox, error) {
	return m.ListFiltered(ctx, orgID, store.SandboxFilter{
		Status: status,
		NodeID: nodeID,
		Limit:  limit,
	})
}

// ListFiltered returns sandboxes owned by orgID filtered by optional status/node/project/external_user_id.
func (m *Manager) ListFiltered(ctx context.Context, orgID string, f store.SandboxFilter) ([]core.Sandbox, error) {
	f.Status = strings.TrimSpace(f.Status)
	if f.Status != "" {
		switch core.SandboxStatus(f.Status) {
		case core.SandboxCreating, core.SandboxRunning, core.SandboxPausing, core.SandboxPaused,
			core.SandboxResuming, core.SandboxStarting, core.SandboxStopping, core.SandboxStopped,
			core.SandboxExpired, core.SandboxFailed:
		default:
			return nil, invalid("status", fmt.Sprintf("unknown sandbox status %q", f.Status))
		}
	}
	if f.Limit <= 0 {
		f.Limit = defaultListLimit
	}
	if f.Limit > maxListLimit {
		f.Limit = maxListLimit
	}
	f.NodeID = strings.TrimSpace(f.NodeID)
	f.ProjectID = strings.TrimSpace(f.ProjectID)
	f.ExternalUserID = strings.TrimSpace(f.ExternalUserID)
	list, err := m.store.Org(orgID).SandboxesFiltered(ctx, f)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].EnvCiphertext = nil
		list[i].EnvNonce = nil
		list[i].EgressSecretsCiphertext = nil
		list[i].EgressSecretsNonce = nil
		list[i].StartupEnvCiphertext = nil
		list[i].StartupEnvNonce = nil
		list[i].DataURL = m.sandboxDataURL(list[i].NodeID, list[i].ID)
		m.attachLiveUsage(&list[i])
	}
	return list, nil
}

// Get loads one org-scoped sandbox by ID.
func (m *Manager) Get(ctx context.Context, orgID, sandboxID string) (*core.Sandbox, error) {
	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	sbx.EnvCiphertext = nil
	sbx.EnvNonce = nil
	sbx.EgressSecretsCiphertext = nil
	sbx.EgressSecretsNonce = nil
	sbx.StartupEnvCiphertext = nil
	sbx.StartupEnvNonce = nil
	sbx.DataURL = m.sandboxDataURL(sbx.NodeID, sbx.ID)
	m.attachLiveUsage(sbx)
	return sbx, nil
}

// Stats returns live CPU/RAM metrics and /home/user, /tmp, and / mount usage for one org-scoped sandbox.
// For non-running sandboxes or when an older agent cannot report live mount usage, it degrades cleanly
// to the configured mount limits with used_bytes = -1.
func (m *Manager) Stats(ctx context.Context, orgID, sandboxID string) (*core.SandboxStats, error) {
	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	out := &core.SandboxStats{
		Mounts: defaultSandboxMounts(sbx),
	}
	if sbx.Status != core.SandboxRunning || sbx.NodeID == "" {
		return out, nil
	}
	var hbUsage *core.SandboxLiveUsage
	if src, ok := m.agents.(sandboxUsageSource); ok {
		if u, found := src.SandboxUsage(sbx.NodeID, sbx.ID); found {
			hbUsage = &u
			out.CPUMilli = u.CPUMilli
			out.MemoryMB = u.MemoryMB
			out.NetRxBytes = u.NetRxBytes
			out.NetTxBytes = u.NetTxBytes
			out.SampledAt = u.SampledAt
		}
	}
	if m.agents == nil {
		return out, nil
	}
	sctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	res, err := m.agents.Send(sctx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxUsage{
			SandboxUsage: &agentpb.SandboxUsage{
				SandboxId: sbx.ID,
				OrgId:     orgID,
			},
		},
	})
	if err != nil || res == nil || !res.GetOk() || res.GetSandboxUsage() == nil {
		return out, nil
	}
	su := res.GetSandboxUsage()
	out.CPUMilli = int(su.GetCpuMilli())
	if out.CPUMilli == 0 && hbUsage != nil && hbUsage.CPUMilli > 0 && !hbUsage.SampledAt.IsZero() {
		if age := m.now().Sub(hbUsage.SampledAt); age >= 0 && age < 20*time.Second {
			out.CPUMilli = hbUsage.CPUMilli
		}
	}
	out.MemoryMB = int(su.GetMemoryMb())
	out.NetRxBytes = su.GetNetRxBytes()
	out.NetTxBytes = su.GetNetTxBytes()
	out.SampledAt = m.now()
	if mounts := su.GetMounts(); len(mounts) > 0 {
		out.Mounts = make([]core.SandboxMountUsage, len(mounts))
		for i, mt := range mounts {
			out.Mounts[i] = core.SandboxMountUsage{
				Path:       mt.GetPath(),
				Label:      mt.GetLabel(),
				FSType:     mt.GetFstype(),
				ReadOnly:   mt.GetReadOnly(),
				UsedBytes:  mt.GetUsedBytes(),
				LimitBytes: mt.GetLimitBytes(),
			}
		}
	}
	return out, nil
}

// OpenExecStream validates the request, touches sandbox activity, and opens a streaming non-TTY exec.
func (m *Manager) OpenExecStream(ctx context.Context, orgID, sandboxID string, req core.SandboxExecRequest) (core.SandboxExecStream, error) {
	return m.openExecStream(ctx, orgID, sandboxID, req, true)
}

func (m *Manager) openExecStream(ctx context.Context, orgID, sandboxID string, req core.SandboxExecRequest, auditOpen bool) (core.SandboxExecStream, error) {
	hasArgv := len(req.Argv) > 0
	hasCmd := strings.TrimSpace(req.Cmd) != ""
	if hasArgv == hasCmd {
		return nil, invalid("cmd", "specify either argv or cmd, not both")
	}
	if hasArgv {
		if len(req.Argv) > maxExecArgs {
			return nil, invalid("argv", fmt.Sprintf("at most %d arguments are allowed", maxExecArgs))
		}
		if req.Argv[0] == "" {
			return nil, invalid("argv", "argv[0] must not be empty")
		}
		total := 0
		for _, a := range req.Argv {
			if strings.ContainsRune(a, 0) {
				return nil, invalid("argv", "argv contains a NUL byte")
			}
			total += len(a)
			if total > maxExecCmdBytes {
				return nil, invalid("argv", "argv exceeds maximum size")
			}
		}
	} else {
		if len(req.Cmd) > maxExecCmdBytes {
			return nil, invalid("cmd", "cmd exceeds maximum size")
		}
		if strings.ContainsRune(req.Cmd, 0) {
			return nil, invalid("cmd", "cmd contains a NUL byte")
		}
	}

	cwd := req.Cwd
	if cwd == "" {
		cwd = "/home/user"
	} else {
		cleanCwd, err := cleanSandboxPath(cwd)
		if err != nil {
			return nil, invalid("cwd", err.Error())
		}
		cwd = cleanCwd
	}

	timeoutMS := req.TimeoutMS
	if timeoutMS == 0 {
		timeoutMS = core.DefaultSandboxExecTimeoutMS
	}
	if timeoutMS < core.MinSandboxExecTimeoutMS || timeoutMS > core.MaxSandboxExecTimeoutMS {
		return nil, invalid("timeout_ms", fmt.Sprintf("timeout_ms must be between %d and %d", core.MinSandboxExecTimeoutMS, core.MaxSandboxExecTimeoutMS))
	}
	if len(req.Stdin) > core.MaxSandboxStdinBytes {
		return nil, invalid("stdin", fmt.Sprintf("stdin must be at most %d bytes", core.MaxSandboxStdinBytes))
	}
	maxOut := req.MaxOutputBytes
	if maxOut == 0 {
		maxOut = core.MaxSandboxStreamOutputBytes
	}
	if maxOut < 0 || maxOut > core.MaxSandboxStreamOutputBytes {
		return nil, invalid("max_output_bytes", fmt.Sprintf("max_output_bytes must be between 1 and %d", core.MaxSandboxStreamOutputBytes))
	}
	if len(req.Env) > 0 {
		if _, _, err := validateEnv(req.Env, "env"); err != nil {
			return nil, err
		}
	}

	sbx, err := m.loadRunningSandbox(ctx, orgID, sandboxID)
	if err != nil {
		return nil, err
	}
	if err := m.touchActivity(ctx, orgID, sbx); err != nil {
		return nil, err
	}
	if m.agents == nil {
		return nil, &UnavailableError{Message: "agent client unavailable"}
	}

	stream, err := m.agents.OpenSandboxExec(ctx, sbx.NodeID, &agentpb.SandboxExecStart{
		SandboxId:      sbx.ID,
		OrgId:          orgID,
		Argv:           req.Argv,
		Cmd:            req.Cmd,
		Cwd:            cwd,
		Env:            req.Env,
		Stdin:          req.Stdin,
		TimeoutMs:      int32(timeoutMS),
		MaxOutputBytes: int32(maxOut),
	})
	if err != nil {
		if errors.Is(err, agentsrv.ErrNodeOffline) || errors.Is(err, agentsrv.ErrSandboxesUnsupported) {
			return nil, &UnavailableError{Message: err.Error(), Err: err}
		}
		return nil, err
	}

	if auditOpen {
		m.RecordPanelExecDelta(sandboxID)
		m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.exec", audit.Target("sandbox", sbx.ID), map[string]any{
			"command": auditExecSummary(req),
			"cwd":     cwd,
			"stream":  true,
		})
	}
	return stream, nil
}

// Exec runs one command synchronously inside a running sandbox, collecting stdout and stderr
// up to core.MaxSandboxSyncOutputBytes.
func (m *Manager) Exec(ctx context.Context, orgID, sandboxID string, req core.SandboxExecRequest) (*ExecResult, error) {
	maxBytes := req.MaxOutputBytes
	if maxBytes <= 0 || maxBytes > core.MaxSandboxSyncOutputBytes {
		maxBytes = core.MaxSandboxSyncOutputBytes
	}
	req.MaxOutputBytes = maxBytes

	started := m.now()
	stream, err := m.openExecStream(ctx, orgID, sandboxID, req, false)
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	totalBytes := 0
	truncated := false
	var end *core.SandboxExecEnd

	for {
		select {
		case <-ctx.Done():
			stream.Cancel()
			return nil, ctx.Err()
		case ev, ok := <-stream.Events():
			if !ok {
				goto done
			}
			if ev.End != nil {
				end = ev.End
				continue
			}
			if len(ev.Data) == 0 {
				continue
			}
			rem := maxBytes - totalBytes
			if rem <= 0 {
				truncated = true
				continue
			}
			chunk := ev.Data
			if len(chunk) > rem {
				chunk = chunk[:rem]
				truncated = true
			}
			if ev.Stream == "stderr" {
				stderrBuf.Write(chunk)
			} else {
				stdoutBuf.Write(chunk)
			}
			totalBytes += len(chunk)
		}
	}

done:
	res := &ExecResult{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		Truncated:  truncated,
		DurationMS: m.now().Sub(started).Milliseconds(),
	}
	if end != nil {
		res.ExitCode = end.ExitCode
		res.TimedOut = end.TimedOut
		res.Truncated = res.Truncated || end.Truncated
		res.ErrorCode = end.ErrorCode
		res.ErrorMessage = end.ErrorMessage
		if end.DurationMS > 0 {
			res.DurationMS = end.DurationMS
		}
	} else {
		res.ExitCode = -1
	}

	m.RecordPanelExecDelta(sandboxID)
	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.exec", audit.Target("sandbox", sandboxID), map[string]any{
		"command":     auditExecSummary(req),
		"exit_code":   res.ExitCode,
		"timed_out":   res.TimedOut,
		"duration_ms": res.DurationMS,
	})
	return res, nil
}

// ReadFile reads one file (up to 4 MiB) inside a running sandbox as UID 1000:1000.
func (m *Manager) ReadFile(ctx context.Context, orgID, sandboxID, filePath string) (*core.SandboxFileResult, error) {
	clean, err := cleanSandboxPath(filePath)
	if err != nil {
		return nil, err
	}
	if !validReadPath(clean) {
		return nil, invalid("path", "file access is restricted to /home/user and /tmp")
	}
	res, err := m.runFileOp(ctx, orgID, sandboxID, &agentpb.SandboxFileOp{
		Op:   "read",
		Path: clean,
	})
	if err != nil {
		return nil, err
	}
	size := res.Size
	if size == 0 && len(res.Data) > 0 {
		size = int64(len(res.Data))
	}
	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.file_read", audit.Target("sandbox", sandboxID), map[string]any{
		"sandbox_id": sandboxID,
		"path":       clean,
		"size":       size,
	})
	return res, nil
}

// WriteFile writes one file (up to 4 MiB) inside a running sandbox as UID 1000:1000.
func (m *Manager) WriteFile(ctx context.Context, orgID, sandboxID, filePath string, data []byte, mode int) (*core.SandboxFileResult, error) {
	clean, err := cleanSandboxPath(filePath)
	if err != nil {
		return nil, err
	}
	if !validWritePath(clean) {
		return nil, invalid("path", "write is restricted to paths inside /home/user/ or /tmp/")
	}
	if len(data) > core.MaxSandboxFileBytes {
		return nil, invalid("content", fmt.Sprintf("file exceeds maximum size of %d bytes", core.MaxSandboxFileBytes))
	}
	if mode < 0 || mode > 0o777 {
		return nil, invalid("mode", "mode must be a valid POSIX permission between 0 and 0777")
	}
	return m.runFileOp(ctx, orgID, sandboxID, &agentpb.SandboxFileOp{
		Op:   "write",
		Path: clean,
		Data: data,
		Mode: int32(mode),
	})
}

// ListFiles lists directory entries inside a running sandbox (depth 1..4).
func (m *Manager) ListFiles(ctx context.Context, orgID, sandboxID, dirPath string, depth int) (*core.SandboxFileResult, error) {
	if dirPath == "" {
		dirPath = "/home/user"
	}
	clean, err := cleanSandboxPath(dirPath)
	if err != nil {
		return nil, err
	}
	if !validReadPath(clean) {
		return nil, invalid("path", "file access is restricted to /home/user and /tmp")
	}
	if depth == 0 {
		depth = 1
	}
	if depth < 1 || depth > 4 {
		return nil, invalid("depth", "depth must be between 1 and 4")
	}
	return m.runFileOp(ctx, orgID, sandboxID, &agentpb.SandboxFileOp{
		Op:    "list",
		Path:  clean,
		Depth: int32(depth),
	})
}

// DeleteFile deletes a file or directory under /home/user or /tmp inside a running sandbox.
func (m *Manager) DeleteFile(ctx context.Context, orgID, sandboxID, filePath string) error {
	clean, err := cleanSandboxPath(filePath)
	if err != nil {
		return err
	}
	if !validDeletePath(clean) {
		return invalid("path", "delete is restricted to paths inside /home/user/ or /tmp/")
	}
	_, err = m.runFileOp(ctx, orgID, sandboxID, &agentpb.SandboxFileOp{
		Op:   "delete",
		Path: clean,
	})
	return err
}

func (m *Manager) runFileOp(ctx context.Context, orgID, sandboxID string, op *agentpb.SandboxFileOp) (*core.SandboxFileResult, error) {
	sbx, err := m.loadRunningSandbox(ctx, orgID, sandboxID)
	if err != nil {
		return nil, err
	}
	if (op.GetOp() == "write" || op.GetOp() == "delete") && sbx.WorkspaceMode == core.SandboxWorkspaceReadOnly &&
		(op.GetPath() == "/home/user" || strings.HasPrefix(op.GetPath(), "/home/user/")) {
		return nil, &StateError{Message: "workspace /home/user is read-only"}
	}
	if err := m.touchActivity(ctx, orgID, sbx); err != nil {
		return nil, err
	}
	if m.agents == nil {
		return nil, &UnavailableError{Message: "agent client unavailable"}
	}
	op.SandboxId = sbx.ID
	op.OrgId = orgID

	callCtx, cancel := context.WithTimeout(ctx, defaultFileOpTimeout)
	defer cancel()
	res, err := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxFileOp{SandboxFileOp: op},
	})
	if err != nil {
		if errors.Is(err, agentsrv.ErrNodeOffline) || errors.Is(err, agentsrv.ErrSandboxesUnsupported) {
			return nil, &UnavailableError{Message: err.Error(), Err: err}
		}
		return nil, err
	}
	if !res.GetOk() {
		return nil, mapAgentFileError(res.GetError())
	}
	fr := res.GetSandboxFile()
	out := &core.SandboxFileResult{
		Data:      fr.GetData(),
		Size:      fr.GetSize(),
		Truncated: fr.GetTruncated(),
	}
	if entries := fr.GetEntries(); len(entries) > 0 {
		out.Entries = make([]core.SandboxFileEntry, 0, len(entries))
		for _, e := range entries {
			entry := core.SandboxFileEntry{
				Name:  e.GetName(),
				Path:  e.GetPath(),
				IsDir: e.GetIsDir(),
				Size:  e.GetSize(),
				Mode:  e.GetMode(),
			}
			if ts := e.GetModTimeUnix(); ts > 0 {
				entry.ModTime = time.Unix(ts, 0).UTC()
			}
			out.Entries = append(out.Entries, entry)
		}
	}
	return out, nil
}

func mapAgentFileError(msg string) error {
	low := strings.ToLower(strings.TrimSpace(msg))
	if strings.Contains(low, "no such file") || strings.Contains(low, "not found") {
		return fmt.Errorf("%s: %w", msg, core.ErrNotFound)
	}
	if strings.Contains(low, "lacks required") || strings.Contains(low, "too large") || strings.Contains(low, "invalid") {
		return invalid("path", msg)
	}
	if msg == "" {
		msg = "sandbox file operation failed"
	}
	return errors.New(msg)
}

// ExtendTimeout updates idle_timeout_seconds and extends expires_at clamped to hard_expires_at.
func (m *Manager) ExtendTimeout(ctx context.Context, orgID, sandboxID string, idleTimeoutSec int) (*core.Sandbox, error) {
	if idleTimeoutSec < core.MinSandboxIdleTimeoutSeconds || idleTimeoutSec > core.MaxSandboxIdleTimeoutSeconds {
		return nil, invalid("idle_timeout_seconds", fmt.Sprintf("idle_timeout_seconds must be between %d and %d", core.MinSandboxIdleTimeoutSeconds, core.MaxSandboxIdleTimeoutSeconds))
	}
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if !sbx.IsActive() {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s and cannot be extended", sbx.Status)}
	}
	now := m.now()
	newExp := clampExpiry(now.Add(time.Duration(idleTimeoutSec)*time.Second), sbx.HardExpiresAt)
	updated, err := os.TouchSandbox(ctx, sbx.ID, now, newExp, idleTimeoutSec)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, &StateError{Message: "sandbox is no longer active"}
		}
		return nil, err
	}
	return m.sanitizeSandbox(updated), nil
}

// Kill destroys the sandbox container (best-effort if the node is offline), marks the row stopped,
// clears sealed secrets and preview ports, and refreshes ingress routes when preview ports existed.
func (m *Manager) Kill(ctx context.Context, orgID, sandboxID, reason string) (*core.Sandbox, error) {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()
	return m.killLocked(ctx, orgID, sandboxID, reason)
}

func (m *Manager) killLocked(ctx context.Context, orgID, sandboxID, reason string) (*core.Sandbox, error) {
	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if !sbx.IsActive() && sbx.Status != core.SandboxStopping && sbx.Status != core.SandboxPaused && sbx.Status != core.SandboxPausing {
		return m.sanitizeSandbox(sbx), nil
	}
	// Waiting for the node can outlast the client; what follows the release must still be done.
	ctx = context.WithoutCancel(ctx)
	m.settleBeforeTransition(ctx, sbx)
	m.forgetMeteringState(sbx.ID)
	m.clearIdleRetry(sbx.ID)
	if err := m.releaseVolume(ctx, os, sbx, core.SandboxStopped, strings.TrimSpace(reason)); err != nil {
		return nil, fmt.Errorf("release sandbox volume: %w", err)
	}
	if sbx.NodeID != "" {
		m.bestEffortDestroy(sbx.NodeID, orgID, sbx.ID)
	}
	if sbx.CheckpointKey != "" {
		if del, ok := m.snapshots.(SnapshotS3Deleter); ok {
			_ = del.DeleteSnapshotObject(context.WithoutCancel(ctx), orgID, sbx.CheckpointKey)
		}
		_ = os.UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointNone, "", "", 0, "")
	}
	hadPreview := len(sbx.PreviewPorts) > 0
	now := m.now()
	reason = strings.TrimSpace(reason)
	if err := os.UpdateSandboxState(ctx, sbx.ID, core.SandboxStopped, sbx.ContainerID, reason, now); err != nil {
		return nil, fmt.Errorf("mark sandbox stopped: %w", err)
	}
	if err := os.ClearSandboxSecrets(ctx, sbx.ID); err != nil {
		m.log.Warn("clear sandbox secrets", "sandbox", sbx.ID, "err", err)
	}
	if hadPreview {
		if err := os.UpdateSandboxPreviewPorts(ctx, sbx.ID, nil); err != nil {
			m.log.Warn("clear sandbox preview ports", "sandbox", sbx.ID, "err", err)
		}
		m.bestEffortRefreshRoutes(ctx)
	}
	sbx.Status = core.SandboxStopped
	sbx.Error = reason
	sbx.StoppedAt = now
	sbx.PreviewPorts = nil

	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.kill", audit.Target("sandbox", sbx.ID), map[string]any{
		"node_id": sbx.NodeID,
		"reason":  reason,
	})
	return m.sanitizeSandbox(sbx), nil
}

// Delete destroys an active sandbox if needed and deletes its persistence record.
func (m *Manager) Delete(ctx context.Context, orgID, sandboxID string) error {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // as in killLocked: a half-done delete must not keep the record
	if sbx.IsActive() || sbx.Status == core.SandboxStopping || sbx.IsRetainedStorage() || sbx.VolumeName != "" {
		if sbx.IsActive() || sbx.Status == core.SandboxStopping || sbx.Status == core.SandboxPaused || sbx.Status == core.SandboxPausing {
			if _, err := m.killLocked(ctx, orgID, sandboxID, "deleted"); err != nil {
				return err
			}
		} else {
			// Stopped persistent volume sandbox: settle retained storage and destroy volume/checkpoints on worker.
			m.settleBeforeTransition(ctx, sbx)
			m.forgetMeteringState(sbx.ID)
			if err := m.releaseVolume(ctx, os, sbx, core.SandboxStopped, "deleted"); err != nil {
				return fmt.Errorf("release sandbox volume: %w", err)
			}
			if sbx.NodeID != "" {
				m.bestEffortDestroy(sbx.NodeID, orgID, sbx.ID)
			}
			if sbx.CheckpointKey != "" {
				if del, ok := m.snapshots.(SnapshotS3Deleter); ok {
					_ = del.DeleteSnapshotObject(context.WithoutCancel(ctx), orgID, sbx.CheckpointKey)
				}
			}
		}
	}
	m.forgetMeteringState(sandboxID)
	if m.revocations != nil {
		m.revocations.ForgetSandbox(sandboxID)
	}
	if err := os.DeleteSandbox(ctx, sandboxID); err != nil {
		return err
	}
	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.delete", audit.Target("sandbox", sandboxID), map[string]any{
		"node_id": sbx.NodeID,
	})
	return nil
}

// ExposePort exposes one temporary HTTPS preview port on a running non-isolated sandbox (P1a).
func (m *Manager) ExposePort(ctx context.Context, orgID, sandboxID string, containerPort int, protected bool) (*ExposePortResult, error) {
	if containerPort < 1 || containerPort > 65535 {
		return nil, invalid("container_port", "container_port must be between 1 and 65535")
	}
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	sbx, err := m.loadRunningSandbox(ctx, orgID, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.NetworkMode == core.SandboxNetworkIsolated {
		return nil, invalid("container_port", "cannot expose preview ports on an isolated sandbox; use network_mode internet or allowlist")
	}

	os := m.store.Org(orgID)
	for i, existing := range sbx.PreviewPorts {
		if existing.ContainerPort == containerPort {
			var accessToken string
			if existing.Protected != protected {
				ports := slices.Clone(sbx.PreviewPorts)
				ports[i].Protected = protected
				if protected {
					var tokenHash string
					accessToken, tokenHash, err = generatePreviewToken()
					if err != nil {
						return nil, err
					}
					ports[i].TokenHash = tokenHash
				} else {
					ports[i].TokenHash = ""
				}
				if err := os.UpdateSandboxPreviewPorts(ctx, sbx.ID, ports); err != nil {
					if errors.Is(err, core.ErrNotFound) {
						return nil, &StateError{Message: "sandbox is no longer running"}
					}
					return nil, err
				}
				m.bestEffortRefreshRoutes(ctx)
				existing = ports[i]
			}
			return &ExposePortResult{Port: existing, URL: "https://" + existing.Hostname, AccessToken: accessToken}, nil
		}
	}
	if len(sbx.PreviewPorts) >= core.MaxSandboxPreviewPorts {
		return nil, invalid("container_port", fmt.Sprintf("at most %d preview ports can be exposed per sandbox", core.MaxSandboxPreviewPorts))
	}

	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	hostname, err := previewHostname(sbx.ID, containerPort, org.Slug, m.baseDomain, m.publicIP)
	if err != nil {
		return nil, err
	}
	if m.agents == nil {
		return nil, &UnavailableError{Message: "agent client unavailable"}
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultFileOpTimeout)
	res, err := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxExposePort{
			SandboxExposePort: &agentpb.SandboxExposePort{
				SandboxId:     sbx.ID,
				OrgId:         orgID,
				Op:            "expose",
				ContainerPort: int32(containerPort),
			},
		},
	})
	cancel()
	if err != nil {
		if errors.Is(err, agentsrv.ErrNodeOffline) || errors.Is(err, agentsrv.ErrSandboxesUnsupported) {
			return nil, &UnavailableError{Message: err.Error(), Err: err}
		}
		return nil, err
	}
	if !res.GetOk() {
		return nil, errors.New(res.GetError())
	}
	ep := res.GetSandboxExposePort()
	if ep.GetBackendAddr() == "" {
		m.bestEffortUnexpose(sbx.NodeID, orgID, sbx.ID, containerPort)
		return nil, errors.New("agent returned empty preview backend address")
	}

	var accessToken, tokenHash string
	if protected {
		accessToken, tokenHash, err = generatePreviewToken()
		if err != nil {
			m.bestEffortUnexpose(sbx.NodeID, orgID, sbx.ID, containerPort)
			return nil, err
		}
	}

	port := core.SandboxPreviewPort{
		ContainerPort: containerPort,
		HostPort:      int(ep.GetHostPort()),
		BackendAddr:   ep.GetBackendAddr(),
		Hostname:      hostname,
		Protected:     protected,
		TokenHash:     tokenHash,
		CreatedAt:     m.now(),
	}
	ports := append(slices.Clone(sbx.PreviewPorts), port)
	if err := os.UpdateSandboxPreviewPorts(ctx, sbx.ID, ports); err != nil {
		m.bestEffortUnexpose(sbx.NodeID, orgID, sbx.ID, containerPort)
		if errors.Is(err, core.ErrNotFound) {
			return nil, &StateError{Message: "sandbox is no longer running"}
		}
		return nil, fmt.Errorf("persist sandbox preview port: %w", err)
	}
	_ = m.touchActivity(ctx, orgID, sbx)
	m.bestEffortRefreshRoutes(ctx)
	m.notifyCerts()
	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.expose_port", audit.Target("sandbox", sbx.ID), map[string]any{
		"container_port": containerPort,
		"hostname":       hostname,
		"protected":      protected,
	})
	return &ExposePortResult{Port: port, URL: "https://" + hostname, AccessToken: accessToken}, nil
}

// UnexposePort removes one previously exposed preview port and refreshes ingress routes (P1a).
func (m *Manager) UnexposePort(ctx context.Context, orgID, sandboxID string, containerPort int) error {
	if containerPort < 1 || containerPort > 65535 {
		return invalid("container_port", "container_port must be between 1 and 65535")
	}
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return err
	}
	idx := -1
	for i, p := range sbx.PreviewPorts {
		if p.ContainerPort == containerPort {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("preview port %d: %w", containerPort, core.ErrNotFound)
	}

	if sbx.Status == core.SandboxRunning && sbx.NodeID != "" && m.agents != nil {
		callCtx, cancel := context.WithTimeout(ctx, defaultDestroyTimeout)
		_, sendErr := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
			Cmd: &agentpb.PanelMessage_SandboxExposePort{
				SandboxExposePort: &agentpb.SandboxExposePort{
					SandboxId:     sbx.ID,
					OrgId:         orgID,
					Op:            "unexpose",
					ContainerPort: int32(containerPort),
				},
			},
		})
		cancel()
		if sendErr != nil {
			m.log.Warn("unexpose sandbox port on agent", "sandbox", sbx.ID, "port", containerPort, "err", sendErr)
		}
	}

	remaining := slices.Delete(slices.Clone(sbx.PreviewPorts), idx, idx+1)
	if err := os.UpdateSandboxPreviewPorts(ctx, sbx.ID, remaining); err != nil {
		return fmt.Errorf("update sandbox preview ports: %w", err)
	}
	m.bestEffortRefreshRoutes(ctx)
	m.notifyCerts()
	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.unexpose_port", audit.Target("sandbox", sbx.ID), map[string]any{
		"container_port": containerPort,
	})
	return nil
}

// CreateSnapshot packs /home/user from a running sandbox and uploads an encrypted archive to org S3 (P1b).
func (m *Manager) CreateSnapshot(ctx context.Context, orgID, actorUserID, sandboxID, name string) (*core.SandboxSnapshot, error) {
	name = strings.TrimSpace(name)
	if name == "" || !validSandboxName(name) {
		return nil, invalid("name", fmt.Sprintf("snapshot name must be 1..%d characters with no control characters", maxSandboxNameLen))
	}
	sbx, err := m.loadRunningSandbox(ctx, orgID, sandboxID)
	if err != nil {
		return nil, err
	}
	if m.snapshots == nil {
		return nil, &UnavailableError{Message: "sandbox snapshots require configured object storage"}
	}
	if m.agents == nil {
		return nil, &UnavailableError{Message: "agent client unavailable"}
	}

	snapID := ids.New(ids.SandboxSnapshot)
	s3Cfg, err := m.snapshots.ResolveSnapshotS3(ctx, orgID, snapID)
	if err != nil {
		return nil, err
	}
	s3Secrets := collectS3Secrets(s3Cfg)
	defer clearSnapshotS3(s3Cfg)

	ext := ".tar.gz"
	if s3Cfg.Encryption != nil {
		ext = ".tar.gz.enc"
	}
	objectKey := fmt.Sprintf("sandboxes/%s/%s%s", orgID, snapID, ext)
	if p := strings.Trim(s3Cfg.KeyPrefix, "/"); p != "" {
		objectKey = p + "/" + objectKey
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultSnapshotTimeout)
	res, err := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxSnapshotOp{
			SandboxSnapshotOp: &agentpb.SandboxSnapshotOp{
				SandboxId:  sbx.ID,
				OrgId:      orgID,
				SnapshotId: snapID,
				Target:     s3Cfg.Target,
				ObjectKey:  objectKey,
				Encryption: s3Cfg.Encryption,
				MaxBytes:   core.MaxSandboxSnapshotBytes,
			},
		},
	})
	cancel()
	if err != nil {
		safeErr := scrubSecrets(err.Error(), s3Secrets...)
		if errors.Is(err, agentsrv.ErrNodeOffline) || errors.Is(err, agentsrv.ErrSandboxesUnsupported) {
			return nil, &UnavailableError{Message: safeErr, Err: err}
		}
		if safeErr != err.Error() {
			return nil, errors.New(safeErr)
		}
		return nil, err
	}
	if !res.GetOk() {
		return nil, errors.New(scrubSecrets(res.GetError(), s3Secrets...))
	}
	sr := res.GetSandboxSnapshot()
	snap := &core.SandboxSnapshot{
		ID:         snapID,
		OrgID:      orgID,
		SandboxID:  sbx.ID,
		ProjectID:  sbx.ProjectID,
		Name:       name,
		Template:   sbx.Template,
		Image:      sbx.Image,
		StorageKey: objectKey,
		SHA256:     sr.GetSha256(),
		SizeBytes:  sr.GetSizeBytes(),
		CreatedBy:  actorUserID,
		CreatedAt:  m.now(),
	}
	if err := m.store.Org(orgID).CreateSandboxSnapshot(ctx, snap); err != nil {
		if del, ok := m.snapshots.(SnapshotS3Deleter); ok {
			delCtx, delCancel := context.WithTimeout(context.Background(), defaultDestroyTimeout)
			if derr := del.DeleteSnapshotObject(delCtx, orgID, objectKey); derr != nil {
				m.log.Warn("cleanup orphan sandbox snapshot object from s3", "org", orgID, "snapshot", snapID, "err", scrubSecrets(derr.Error(), s3Secrets...))
			}
			delCancel()
		}
		safeErr := scrubSecrets(err.Error(), s3Secrets...)
		if safeErr != err.Error() {
			return nil, fmt.Errorf("persist sandbox snapshot: %s", safeErr)
		}
		return nil, fmt.Errorf("persist sandbox snapshot: %w", err)
	}
	_ = m.touchActivity(ctx, orgID, sbx)
	m.recordAudit(ctx, orgID, actorUserID, "sandbox.snapshot_create", audit.Target("sandbox_snapshot", snap.ID), map[string]any{
		"sandbox_id": sbx.ID,
		"name":       snap.Name,
		"size_bytes": snap.SizeBytes,
	})
	return snap, nil
}

// ListSnapshots lists workspace snapshots owned by orgID (P1b).
func (m *Manager) ListSnapshots(ctx context.Context, orgID string) ([]core.SandboxSnapshot, error) {
	return m.store.Org(orgID).SandboxSnapshots(ctx)
}

// DeleteSnapshot deletes one org-scoped workspace snapshot record and best-effort removes its S3 object (P1b).
func (m *Manager) DeleteSnapshot(ctx context.Context, orgID, snapID string) error {
	os := m.store.Org(orgID)
	snap, err := os.SandboxSnapshot(ctx, snapID)
	if err != nil {
		return err
	}
	if err := os.DeleteSandboxSnapshot(ctx, snap.ID); err != nil {
		return err
	}
	if snap.StorageKey != "" {
		if del, ok := m.snapshots.(SnapshotS3Deleter); ok {
			delCtx, cancel := context.WithTimeout(context.Background(), defaultDestroyTimeout)
			if derr := del.DeleteSnapshotObject(delCtx, orgID, snap.StorageKey); derr != nil {
				m.log.Warn("delete sandbox snapshot object from s3", "org", orgID, "snapshot", snap.ID, "err", derr)
			}
			cancel()
		}
	}
	m.recordAudit(ctx, orgID, actorFromContext(ctx), "sandbox.snapshot_delete", audit.Target("sandbox_snapshot", snap.ID), map[string]any{
		"name": snap.Name,
	})
	return nil
}

// sandboxPlacementMessage maps scheduler placement errors to generic tenant-safe messages
// without exposing node labels, live free memory, cordoned state, or other-org topology.
func sandboxPlacementMessage(err error) string {
	switch {
	case errors.Is(err, scheduler.ErrNoSandboxNode):
		return scheduler.ErrNoSandboxNode.Error()
	case errors.Is(err, scheduler.ErrNoRunscNode):
		return scheduler.ErrNoRunscNode.Error()
	case errors.Is(err, scheduler.ErrNoSandboxEgressNode):
		return scheduler.ErrNoSandboxEgressNode.Error()
	case errors.Is(err, scheduler.ErrNoSandboxArchNode):
		return scheduler.ErrNoSandboxArchNode.Error()
	case errors.Is(err, scheduler.ErrNoSandboxStartupNode):
		return scheduler.ErrNoSandboxStartupNode.Error()
	case errors.Is(err, scheduler.ErrInsufficientSandboxMemory):
		return scheduler.ErrInsufficientSandboxMemory.Error()
	case errors.Is(err, scheduler.ErrOutsideRegions):
		return scheduler.ErrOutsideRegions.Error()
	case errors.Is(err, scheduler.ErrRegionUnavailable):
		return scheduler.ErrRegionUnavailable.Error()
	case errors.Is(err, scheduler.ErrNotIsolated):
		return scheduler.ErrNotIsolated.Error()
	case errors.Is(err, scheduler.ErrNoNode):
		return scheduler.ErrNoNode.Error()
	default:
		return "no eligible sandbox worker node is available"
	}
}

func (m *Manager) loadRunningSandbox(ctx context.Context, orgID, sandboxID string) (*core.Sandbox, error) {
	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.Status != core.SandboxRunning {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s, not running", sbx.Status)}
	}
	return sbx, nil
}

func (m *Manager) touchActivity(ctx context.Context, orgID string, sbx *core.Sandbox) error {
	now := m.now()
	idle := time.Duration(sbx.IdleTimeoutSeconds) * time.Second
	if idle <= 0 {
		idle = time.Duration(core.DefaultSandboxIdleTimeoutSeconds) * time.Second
	}
	newExp := clampExpiry(now.Add(idle), sbx.HardExpiresAt)
	if _, err := m.store.Org(orgID).TouchSandbox(ctx, sbx.ID, now, newExp, 0); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return &StateError{Message: "sandbox is no longer active"}
		}
		return err
	}
	return nil
}

// bestEffortDestroy removes the container and volume on the node. A removal recorded by
// releaseVolume is forgotten only once the node confirms it; until then every Hello and the reaper repeat it.
func (m *Manager) bestEffortDestroy(nodeID, orgID, sandboxID string) {
	if m.agents == nil || nodeID == "" {
		return
	}
	dctx, cancel := context.WithTimeout(context.Background(), defaultDestroyTimeout)
	defer cancel()
	res, err := m.agents.Send(dctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_DestroySandbox{
			DestroySandbox: &agentpb.DestroySandbox{SandboxId: sandboxID, OrgId: orgID},
		},
	})
	switch {
	case errors.Is(err, agentsrv.ErrNodeOffline):
	case err != nil:
		m.log.Warn("destroy sandbox on agent", "node", nodeID, "sandbox", sandboxID, "err", err)
	case !res.GetOk():
		m.log.Warn("destroy sandbox on agent", "node", nodeID, "sandbox", sandboxID, "err", res.GetError())
	default:
		if err := m.store.Org(orgID).FinishSandboxRemoval(dctx, sandboxID); err != nil {
			m.log.Warn("finish sandbox removal", "sandbox", sandboxID, "err", err)
		}
	}
}

func (m *Manager) bestEffortRefreshRoutes(ctx context.Context) {
	if m.routes == nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := m.routes.RefreshRoutes(rctx); err != nil {
		m.log.Warn("refresh routes after sandbox preview change", "err", err)
	}
}

func (m *Manager) recordAudit(ctx context.Context, orgID, actorID, action, target string, meta map[string]any) {
	if m.audit != nil {
		if err := m.audit.Record(ctx, orgID, actorID, action, target, meta); err != nil {
			m.log.Warn("record sandbox audit", "action", action, "target", target, "err", err)
		}
		return
	}
	if m.store != nil {
		if err := audit.Record(ctx, m.store.Org(orgID), actorID, action, target, meta); err != nil {
			m.log.Warn("record sandbox audit", "action", action, "target", target, "err", err)
		}
	}
}

func clampExpiry(candidate, hard time.Time) time.Time {
	if !hard.IsZero() && candidate.After(hard) {
		return hard
	}
	return candidate
}

func generatePreviewToken() (accessToken, tokenHash string, err error) {
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate sandbox preview token: %w", err)
	}
	accessToken = "bsx_" + base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(accessToken))
	return accessToken, hex.EncodeToString(sum[:]), nil
}

func (m *Manager) bestEffortUnexpose(nodeID, orgID, sandboxID string, containerPort int) {
	if m.agents == nil || nodeID == "" {
		return
	}
	uctx, cancel := context.WithTimeout(context.Background(), defaultDestroyTimeout)
	defer cancel()
	if _, err := m.agents.Send(uctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxExposePort{
			SandboxExposePort: &agentpb.SandboxExposePort{
				SandboxId:     sandboxID,
				OrgId:         orgID,
				Op:            "unexpose",
				ContainerPort: int32(containerPort),
			},
		},
	}); err != nil && !errors.Is(err, agentsrv.ErrNodeOffline) {
		m.log.Warn("rollback expose sandbox port on agent", "node", nodeID, "sandbox", sandboxID, "port", containerPort, "err", err)
	}
}

func collectS3Secrets(s3 *SnapshotS3Target) []string {
	if s3 == nil || s3.Target == nil {
		return nil
	}
	var out []string
	if s3.Target.SecretKey != "" {
		out = append(out, s3.Target.SecretKey)
	}
	if s3.Target.AccessKey != "" {
		out = append(out, s3.Target.AccessKey)
	}
	return out
}

func clearSnapshotS3(s3 *SnapshotS3Target) {
	if s3 == nil {
		return
	}
	if s3.Target != nil {
		s3.Target.SecretKey = ""
		s3.Target.AccessKey = ""
	}
	if s3.Encryption != nil {
		clear(s3.Encryption.Key)
		s3.Encryption.Key = nil
	}
	for _, k := range s3.DecryptionKeys {
		if k != nil {
			clear(k.Key)
			k.Key = nil
		}
	}
}
