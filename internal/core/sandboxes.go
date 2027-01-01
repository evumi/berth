package core

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// SandboxStatus is the lifecycle state of an ephemeral isolated sandbox container.
type SandboxStatus string

const (
	SandboxCreating SandboxStatus = "creating"
	SandboxRunning  SandboxStatus = "running"
	SandboxPausing  SandboxStatus = "pausing"
	SandboxPaused   SandboxStatus = "paused"
	SandboxResuming SandboxStatus = "resuming"
	SandboxStarting SandboxStatus = "starting"
	SandboxStopping SandboxStatus = "stopping"
	SandboxStopped  SandboxStatus = "stopped"
	SandboxExpired  SandboxStatus = "expired"
	SandboxFailed   SandboxStatus = "failed"
)

// SandboxStorageMode controls where /home/user lives.
type SandboxStorageMode string

const (
	// SandboxStorageTmpfs mounts /home/user as a RAM-backed bounded tmpfs (default).
	SandboxStorageTmpfs SandboxStorageMode = "tmpfs"
	// SandboxStorageVolume mounts a persistent named volume on /home/user (survives stop/start).
	SandboxStorageVolume SandboxStorageMode = "volume"
)

// SandboxWorkspaceMode controls write access to /home/user inside the sandbox.
type SandboxWorkspaceMode string

const (
	// SandboxWorkspaceWrite allows writing inside /home/user and /tmp (default).
	SandboxWorkspaceWrite SandboxWorkspaceMode = "workspace-write"
	// SandboxWorkspaceReadOnly mounts /home/user read-only for code review / audit agents.
	SandboxWorkspaceReadOnly SandboxWorkspaceMode = "read-only"
)

// SandboxLifecycleMode controls whether a sandbox obeys the 24h ephemeral cap or persists.
type SandboxLifecycleMode string

const (
	SandboxLifecycleEphemeral  SandboxLifecycleMode = "ephemeral"
	SandboxLifecyclePersistent SandboxLifecycleMode = "persistent"
)

// SandboxIdleAction controls what happens when an idle sandbox reaches expires_at.
type SandboxIdleAction string

const (
	SandboxIdleKill  SandboxIdleAction = "kill"
	SandboxIdleStop  SandboxIdleAction = "stop"
	SandboxIdlePause SandboxIdleAction = "pause"
)

// SandboxCheckpointState tracks the latest memory checkpoint for a sandbox.
type SandboxCheckpointState string

const (
	SandboxCheckpointNone     SandboxCheckpointState = "none"
	SandboxCheckpointLocal    SandboxCheckpointState = "local"
	SandboxCheckpointArchived SandboxCheckpointState = "archived"
)

// SandboxNetworkMode controls outbound network reachability for a sandbox container.
type SandboxNetworkMode string

const (
	// SandboxNetworkIsolated attaches no network (Docker NetworkMode "none").
	SandboxNetworkIsolated SandboxNetworkMode = "isolated"
	// SandboxNetworkInternet attaches the node's isolated bsx-egress bridge (public internet only).
	SandboxNetworkInternet SandboxNetworkMode = "internet"
	// SandboxNetworkAllowlist routes outbound HTTP/HTTPS through the node's domain allowlist proxy.
	SandboxNetworkAllowlist SandboxNetworkMode = "allowlist"
)

// SandboxRuntimeMode controls the OCI runtime used to run the sandbox container.
type SandboxRuntimeMode string

const (
	SandboxRuntimeRunsc    SandboxRuntimeMode = "runsc"
	SandboxRuntimeStandard SandboxRuntimeMode = "standard"
)

// SandboxRootfsMode controls whether the sandbox container root filesystem is read-only.
type SandboxRootfsMode string

const (
	SandboxRootfsReadonly SandboxRootfsMode = "readonly"
	SandboxRootfsWritable SandboxRootfsMode = "writable"
)

// Sandbox defaults and bounds (docs/proposals/sandboxes.md).
const (
	DefaultSandboxCPUMilli           = 1000
	MinSandboxCPUMilli               = 100
	MaxSandboxCPUMilliLimit          = 16000
	DefaultSandboxMemoryMB           = 512
	MinSandboxMemoryMB               = 128
	MaxSandboxMemoryMBLimit          = 16384
	DefaultSandboxDiskMB             = 256
	MinSandboxDiskMB                 = 64
	MaxSandboxDiskMBLimit            = 4096
	MinSandboxVolumeDiskMB           = 256
	MaxSandboxVolumeDiskMBLimit      = 51200 // 50 GiB
	DefaultSandboxPids               = 256
	MinSandboxPids                   = 32
	MaxSandboxPids                   = 2048
	DefaultSandboxIdleTimeoutSeconds = 300
	MinSandboxIdleTimeoutSeconds     = 60
	MaxSandboxIdleTimeoutSeconds     = 3600
	MaxSandboxHardLifetime           = 24 * time.Hour
	DefaultPersistentMaxLifetime     = 30 * 24 * time.Hour

	DefaultSandboxExecTimeoutMS = 60_000
	MinSandboxExecTimeoutMS     = 1_000
	MaxSandboxExecTimeoutMS     = 600_000

	MaxSandboxFileBytes             = 4 << 20   // 4 MiB (control-plane JSON API)
	DefaultSandboxStreamFileBytes   = 256 << 20 // 256 MiB (direct data plane default)
	MaxSandboxStreamFileBytes       = 1 << 30   // 1 GiB (direct data plane hard cap)
	MaxSandboxSyncOutputBytes       = 2 << 20   // 2 MiB
	MaxSandboxStreamOutputBytes     = 32 << 20  // 32 MiB
	MaxSandboxStdinBytes            = 1 << 20   // 1 MiB
	MaxSandboxPreviewPorts          = 2
	MaxSandboxEgressDomains         = 64
	MaxSandboxEgressSecrets         = 16
	MaxSandboxSnapshotBytes         = 2 << 30 // 2 GiB
	MaxSandboxCheckpointBytes       = 4 << 30 // 4 GiB
	MaxCustomSandboxTemplatesPerOrg = 50
	SandboxRetentionDays            = 7
	SandboxUsageSliceRetentionDays  = 90

	// Org quota defaults when neither the org nor the panel sets an explicit limit.
	DefaultMaxSandboxes        = 10
	DefaultMaxSandboxCPUMilli  = 8000
	DefaultMaxSandboxMemoryMB  = 8192
	DefaultMaxPausedSandboxes  = 50
	DefaultMaxSandboxStorageGB = 50
)

// SandboxEnvMeta stores the non-secret summary of one sandbox environment variable.
type SandboxEnvMeta struct {
	Key   string `json:"key"`
	Last4 string `json:"last4"`
}

// SandboxEgressSecretInput declares one host-side proxy credential injection rule.
// The real secret value is sealed with the org DEK and injected by the host egress proxy
// rather than entering the container environment or memory checkpoints.
type SandboxEgressSecretInput struct {
	Name           string `json:"name"`
	TargetBaseURL  string `json:"target_base_url"`
	HeaderName     string `json:"header_name"`
	HeaderPrefix   string `json:"header_prefix,omitempty"`
	Value          string `json:"secret_value"`
	EnvBaseURL     string `json:"env_base_url,omitempty"`
	EnvPlaceholder string `json:"env_placeholder,omitempty"`
}

// UnmarshalJSON accepts both "secret_value" (canonical) and "value" (alias) so SDKs, Web UI,
// API callers, and previously sealed DB payloads all decode cleanly.
func (s *SandboxEgressSecretInput) UnmarshalJSON(data []byte) error {
	type wire struct {
		Name           string `json:"name"`
		TargetBaseURL  string `json:"target_base_url"`
		HeaderName     string `json:"header_name"`
		HeaderPrefix   string `json:"header_prefix"`
		SecretValue    string `json:"secret_value"`
		Value          string `json:"value"`
		EnvBaseURL     string `json:"env_base_url"`
		EnvPlaceholder string `json:"env_placeholder"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	val := w.SecretValue
	if val == "" {
		val = w.Value
	}
	*s = SandboxEgressSecretInput{
		Name:           w.Name,
		TargetBaseURL:  w.TargetBaseURL,
		HeaderName:     w.HeaderName,
		HeaderPrefix:   w.HeaderPrefix,
		Value:          val,
		EnvBaseURL:     w.EnvBaseURL,
		EnvPlaceholder: w.EnvPlaceholder,
	}
	return nil
}

// SandboxEgressSecretMeta is the non-secret API view of one host-side egress secret rule.
type SandboxEgressSecretMeta struct {
	Name           string `json:"name"`
	TargetBaseURL  string `json:"target_base_url"`
	HeaderName     string `json:"header_name"`
	HeaderPrefix   string `json:"header_prefix,omitempty"`
	EnvBaseURL     string `json:"env_base_url,omitempty"`
	EnvPlaceholder string `json:"env_placeholder,omitempty"`
	Last4          string `json:"last4"`
}

// SandboxTokenIssueResult is returned once when minting a per-sandbox scoped token (bst_v1.*).
type SandboxTokenIssueResult struct {
	Token        string    `json:"token"`
	JTI          string    `json:"jti"`
	ExpiresAt    time.Time `json:"expires_at"`
	Capabilities []string  `json:"capabilities"`
	Epoch        int       `json:"epoch"`
	DataURL      string    `json:"data_url,omitempty"`
	FallbackURL  string    `json:"fallback_url"`
}

// SandboxProcess describes one managed background process inside a running sandbox.
type SandboxProcess struct {
	ID         string    `json:"id"`
	Tag        string    `json:"tag,omitempty"`
	CmdSummary string    `json:"cmd_summary"`
	Status     string    `json:"status"` // "running" | "exited" | "killed" | "backoff" (startup process only)
	ExitCode   int       `json:"exit_code"`
	StartedAt  time.Time `json:"started_at"`
	ExitedAt   time.Time `json:"exited_at,omitzero"`
	// RestartCount and NextRestartAt are set only for the startup process.
	RestartCount  int       `json:"restart_count,omitempty"`
	NextRestartAt time.Time `json:"next_restart_at,omitzero"`
}

// SandboxCodeContext describes one stateful code interpreter kernel context.
type SandboxCodeContext struct {
	ID        string    `json:"id"`
	Language  string    `json:"language"`
	Cwd       string    `json:"cwd,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// SandboxCodeOutputItem carries rich MIME outputs from one code execution cell.
type SandboxCodeOutputItem struct {
	Text       string `json:"text,omitempty"`
	HTML       string `json:"html,omitempty"`
	Markdown   string `json:"markdown,omitempty"`
	SVG        string `json:"svg,omitempty"`
	PNGBase64  string `json:"png_base64,omitempty"`
	JPEGBase64 string `json:"jpeg_base64,omitempty"`
	JSON       string `json:"json,omitempty"`
}

// SandboxCodeError describes an uncaught exception from a code interpreter execution.
type SandboxCodeError struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Traceback string `json:"traceback,omitempty"`
}

// SandboxCodeRunResult is the structured result of one stateful code execution.
type SandboxCodeRunResult struct {
	ContextID      string                  `json:"context_id,omitempty"`
	Stdout         string                  `json:"stdout"`
	Stderr         string                  `json:"stderr"`
	Results        []SandboxCodeOutputItem `json:"results,omitempty"`
	Error          *SandboxCodeError       `json:"error,omitempty"`
	ExecutionCount int                     `json:"execution_count"`
	DurationMS     int64                   `json:"duration_ms"`
}

// SandboxUsageSlice is one immutable metering slice stored in sandbox_usage_slices.
type SandboxUsageSlice struct {
	OrgID             string             `json:"org_id"`
	ProjectID         string             `json:"project_id,omitempty"`
	SandboxID         string             `json:"sandbox_id"`
	ExternalUserID    string             `json:"external_user_id,omitempty"`
	Template          string             `json:"template,omitempty"`
	NodeID            string             `json:"node_id,omitempty"`
	State             SandboxStatus      `json:"state"`
	StorageMode       SandboxStorageMode `json:"storage_mode"`
	CPUMilli          int                `json:"cpu_milli"`
	MemoryMB          int                `json:"memory_mb"`
	DiskMB            int                `json:"disk_mb"`
	WindowStart       time.Time          `json:"window_start"`
	DurationSeconds   int64              `json:"duration_seconds"`
	VCPUSeconds       float64            `json:"vcpu_seconds"`
	CPUCoreSeconds    float64            `json:"cpu_core_seconds"`
	MemoryGiBSeconds  float64            `json:"memory_gib_seconds"`
	StorageGiBSeconds float64            `json:"storage_gib_seconds"`
	NetRxBytes        int64              `json:"net_rx_bytes"`
	NetTxBytes        int64              `json:"net_tx_bytes"`
	DataRxBytes       int64              `json:"data_rx_bytes"`
	DataTxBytes       int64              `json:"data_tx_bytes"`
	ExecCount         int64              `json:"exec_count"`
}

// SandboxUsageBucket is one aggregated metering row returned by GET /orgs/{org}/sandboxes/usage.
type SandboxUsageBucket struct {
	Bucket           string  `json:"bucket,omitempty"`
	ProjectID        string  `json:"project_id,omitempty"`
	ExternalUserID   string  `json:"external_user_id,omitempty"`
	Template         string  `json:"template,omitempty"`
	SandboxID        string  `json:"sandbox_id,omitempty"`
	ActiveSeconds    int64   `json:"active_seconds"`
	PausedSeconds    int64   `json:"paused_seconds"`
	StoppedSeconds   int64   `json:"stopped_seconds"`
	VCPUSeconds      float64 `json:"vcpu_seconds"`
	CPUCoreSeconds   float64 `json:"cpu_core_seconds"`
	MemoryGiBSeconds float64 `json:"memory_gib_seconds"`
	StorageGiBHours  float64 `json:"storage_gib_hours"`
	NetRxBytes       int64   `json:"net_rx_bytes"`
	NetTxBytes       int64   `json:"net_tx_bytes"`
	DataRxBytes      int64   `json:"data_rx_bytes"`
	DataTxBytes      int64   `json:"data_tx_bytes"`
	ExecCount        int64   `json:"exec_count"`
}

// SandboxPreviewPort is one temporary HTTPS preview port exposed on a running sandbox (P1a).
type SandboxPreviewPort struct {
	ContainerPort int       `json:"container_port"`
	HostPort      int       `json:"-"`
	BackendAddr   string    `json:"-"`
	Hostname      string    `json:"hostname"`
	Protected     bool      `json:"protected"`
	TokenHash     string    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
}

// Sandbox is one org-scoped ephemeral isolated execution container.
type Sandbox struct {
	ID                      string                    `json:"id"`
	OrgID                   string                    `json:"org_id"`
	ProjectID               string                    `json:"project_id,omitempty"`
	CreatedBy               string                    `json:"created_by,omitempty"`
	Name                    string                    `json:"name,omitempty"`
	Template                string                    `json:"template,omitempty"`
	Image                   string                    `json:"image"`
	RegistryCredentialID    string                    `json:"registry_credential_id,omitempty"`
	NodeID                  string                    `json:"node_id,omitempty"`
	ContainerID             string                    `json:"container_id,omitempty"`
	Status                  SandboxStatus             `json:"status"`
	CPUMilli                int                       `json:"cpu_milli"`
	MemoryMB                int                       `json:"memory_mb"`
	DiskMB                  int                       `json:"disk_mb"`
	PidsLimit               int                       `json:"pids_limit"`
	NetworkMode             SandboxNetworkMode        `json:"network_mode"`
	EgressAllowlist         []string                  `json:"egress_allowlist,omitempty"`
	RuntimeMode             SandboxRuntimeMode        `json:"runtime_mode"`
	RootfsMode              SandboxRootfsMode         `json:"rootfs_mode"`
	StorageMode             SandboxStorageMode        `json:"storage_mode,omitempty"`
	WorkspaceMode           SandboxWorkspaceMode      `json:"workspace_mode,omitempty"`
	LifecycleMode           SandboxLifecycleMode      `json:"lifecycle_mode,omitempty"`
	IdleAction              SandboxIdleAction         `json:"idle_action,omitempty"`
	VolumeName              string                    `json:"volume_name,omitempty"`
	ExternalUserID          string                    `json:"external_user_id,omitempty"`
	TokenEpoch              int                       `json:"token_epoch,omitempty"`
	CheckpointState         SandboxCheckpointState    `json:"checkpoint_state,omitempty"`
	CheckpointID            string                    `json:"checkpoint_id,omitempty"`
	CheckpointKey           string                    `json:"checkpoint_key,omitempty"`
	CheckpointSizeBytes     int64                     `json:"checkpoint_size_bytes,omitempty"`
	CheckpointCPUSig        string                    `json:"checkpoint_cpu_sig,omitempty"`
	LastMeteredAt           time.Time                 `json:"last_metered_at,omitzero"`
	EnvCiphertext           []byte                    `json:"-"`
	EnvNonce                []byte                    `json:"-"`
	EnvMeta                 []SandboxEnvMeta          `json:"env"`
	Startup                 *SandboxStartup           `json:"startup,omitempty"`
	StartupEnvCiphertext    []byte                    `json:"-"`
	StartupEnvNonce         []byte                    `json:"-"`
	EgressSecretsCiphertext []byte                    `json:"-"`
	EgressSecretsNonce      []byte                    `json:"-"`
	EgressSecretsMeta       []SandboxEgressSecretMeta `json:"egress_secrets,omitempty"`
	PreviewPorts            []SandboxPreviewPort      `json:"preview_ports,omitempty"`
	FromSnapshotID          string                    `json:"from_snapshot_id,omitempty"`
	IdleTimeoutSeconds      int                       `json:"idle_timeout_seconds"`
	LastActivityAt          time.Time                 `json:"last_activity_at"`
	ExpiresAt               time.Time                 `json:"expires_at"`
	HardExpiresAt           time.Time                 `json:"hard_expires_at,omitzero"`
	Error                   string                    `json:"error,omitempty"`
	Usage                   *SandboxLiveUsage         `json:"usage,omitempty"`
	DataURL                 string                    `json:"data_url,omitempty"`
	CreatedAt               time.Time                 `json:"created_at"`
	StoppedAt               time.Time                 `json:"stopped_at,omitzero"`
}

// SandboxRestartPolicy says when the agent relaunches a sandbox's startup process after it exits.
type SandboxRestartPolicy string

const (
	SandboxRestartNever     SandboxRestartPolicy = "never"
	SandboxRestartOnFailure SandboxRestartPolicy = "on-failure"
	SandboxRestartAlways    SandboxRestartPolicy = "always"
)

// SandboxStartupProcessID is the fixed process ID of the startup process in /processes.
const SandboxStartupProcessID = "startup"

// SandboxStartupInput is the startup process of a create request. Argv is stored and returned in
// plain text, so secrets belong in Env.
type SandboxStartupInput struct {
	Argv    []string             `json:"argv"`
	Cwd     string               `json:"cwd,omitempty"`
	Env     map[string]string    `json:"env,omitempty"`
	Restart SandboxRestartPolicy `json:"restart,omitempty"`
}

// SandboxStartup is the saved startup process of a sandbox. Env holds metadata only.
type SandboxStartup struct {
	Argv    []string             `json:"argv"`
	Cwd     string               `json:"cwd"`
	Env     []SandboxEnvMeta     `json:"env"`
	Restart SandboxRestartPolicy `json:"restart"`
	// Status is read from the node for a single sandbox; it is never stored or listed.
	Status *SandboxStartupStatus `json:"status,omitempty"`
}

// SandboxStartupStatus is the live state of a startup process.
type SandboxStartupStatus struct {
	// State is running, backoff, exited, killed, stopped (the sandbox is not running) or unknown
	// (the node did not answer).
	State         string    `json:"state"`
	ExitCode      *int      `json:"exit_code,omitempty"`
	RestartCount  int       `json:"restart_count"`
	StartedAt     time.Time `json:"started_at,omitzero"`
	ExitedAt      time.Time `json:"exited_at,omitzero"`
	NextRestartAt time.Time `json:"next_restart_at,omitzero"`
}

// SandboxLiveUsage is the latest ephemeral container CPU/RAM/network telemetry from the node agent.
type SandboxLiveUsage struct {
	CPUMilli   int       `json:"cpu_milli"`
	MemoryMB   int       `json:"memory_mb"`
	NetRxBytes int64     `json:"net_rx_bytes,omitempty"`
	NetTxBytes int64     `json:"net_tx_bytes,omitempty"`
	SampledAt  time.Time `json:"sampled_at,omitempty"`
}

// SandboxMountUsage describes one filesystem mount inside a running sandbox.
type SandboxMountUsage struct {
	Path       string `json:"path"`
	Label      string `json:"label"`
	FSType     string `json:"fstype"`
	ReadOnly   bool   `json:"read_only"`
	UsedBytes  int64  `json:"used_bytes"`  // -1 when unavailable
	LimitBytes int64  `json:"limit_bytes"` // 0 when unbounded or read-only image
}

// SandboxStats combines live container CPU/RAM telemetry with workspace and tmpfs mount usage.
type SandboxStats struct {
	CPUMilli   int                 `json:"cpu_milli"`
	MemoryMB   int                 `json:"memory_mb"`
	NetRxBytes int64               `json:"net_rx_bytes,omitempty"`
	NetTxBytes int64               `json:"net_tx_bytes,omitempty"`
	SampledAt  time.Time           `json:"sampled_at,omitempty"`
	Mounts     []SandboxMountUsage `json:"mounts"`
}

// IsActive reports whether the sandbox still holds or is allocating active compute resources.
func (s *Sandbox) IsActive() bool {
	if s == nil {
		return false
	}
	return s.Status == SandboxCreating || s.Status == SandboxRunning || s.Status == SandboxStarting || s.Status == SandboxResuming
}

// IsRetainedStorage reports whether the sandbox still owns a persistent volume or memory checkpoint.
func (s *Sandbox) IsRetainedStorage() bool {
	if s == nil {
		return false
	}
	if s.StorageMode == SandboxStorageVolume && (s.Status == SandboxStopped || s.Status == SandboxPaused || s.Status == SandboxPausing) {
		return true
	}
	return s.Status == SandboxPaused || s.Status == SandboxPausing
}

// ValidSandboxStorageMode reports whether m is a recognized storage mode.
func ValidSandboxStorageMode(m SandboxStorageMode) bool {
	return m == SandboxStorageTmpfs || m == SandboxStorageVolume
}

// ValidSandboxWorkspaceMode reports whether m is a recognized workspace mode.
func ValidSandboxWorkspaceMode(m SandboxWorkspaceMode) bool {
	return m == SandboxWorkspaceWrite || m == SandboxWorkspaceReadOnly
}

// ValidSandboxLifecycleMode reports whether m is a recognized lifecycle mode.
func ValidSandboxLifecycleMode(m SandboxLifecycleMode) bool {
	return m == SandboxLifecycleEphemeral || m == SandboxLifecyclePersistent
}

// ValidSandboxIdleAction reports whether a is a recognized idle timeout action.
func ValidSandboxIdleAction(a SandboxIdleAction) bool {
	return a == SandboxIdleKill || a == SandboxIdleStop || a == SandboxIdlePause
}

// SandboxRef is the minimal cross-org reference returned by SystemStore maintenance queries.
type SandboxRef struct {
	ID          string
	OrgID       string
	NodeID      string
	ContainerID string
	Status      SandboxStatus
	StorageMode SandboxStorageMode
	CreatedAt   time.Time
}

// SandboxPreviewRoute is one active sandbox preview port projected into the Traefik route table.
type SandboxPreviewRoute struct {
	SandboxID   string
	OrgID       string
	NodeID      string
	Hostname    string
	BackendAddr string
	Protected   bool
	TokenHash   string
}

// SandboxTemplate describes one built-in sandbox runtime image template.
type SandboxTemplate struct {
	Key                    string             `json:"key"`
	Name                   string             `json:"name"`
	Description            string             `json:"description"`
	Category               string             `json:"category,omitempty"`
	Image                  string             `json:"image"`
	DefaultCPUMilli        int                `json:"default_cpu_milli"`
	DefaultMemoryMB        int                `json:"default_memory_mb"`
	DefaultDiskMB          int                `json:"default_disk_mb"`
	DefaultNetworkMode     SandboxNetworkMode `json:"default_network_mode,omitempty"`
	DefaultEgressAllowlist []string           `json:"default_egress_allowlist,omitempty"`
	RecommendedEnvKeys     []string           `json:"recommended_env_keys,omitempty"`
	// DefaultStorageMode and DefaultLifecycleMode apply when the request names none.
	DefaultStorageMode   SandboxStorageMode   `json:"default_storage_mode,omitempty"`
	DefaultLifecycleMode SandboxLifecycleMode `json:"default_lifecycle_mode,omitempty"`
	// Architectures limits placement to nodes of these GOARCH names; empty means any.
	Architectures []string `json:"architectures,omitempty"`
	// DefaultStartup is used when the create request names no startup process.
	DefaultStartup *SandboxStartupInput `json:"default_startup,omitempty"`
}

// CustomSandboxTemplate is an org-scoped saved preset (image, resources, network policy, and
// encrypted default environment variables) that members can launch sandboxes from repeatedly.
type CustomSandboxTemplate struct {
	ID                   string             `json:"id"`
	OrgID                string             `json:"org_id"`
	CreatedBy            string             `json:"created_by,omitempty"`
	Name                 string             `json:"name"`
	Description          string             `json:"description,omitempty"`
	Image                string             `json:"image"`
	RegistryCredentialID string             `json:"registry_credential_id,omitempty"`
	CPUMilli             int                `json:"cpu_milli"`
	MemoryMB             int                `json:"memory_mb"`
	DiskMB               int                `json:"disk_mb"`
	PidsLimit            int                `json:"pids_limit"`
	NetworkMode          SandboxNetworkMode `json:"network_mode"`
	EgressAllowlist      []string           `json:"egress_allowlist,omitempty"`
	RuntimeMode          SandboxRuntimeMode `json:"runtime_mode"`
	RootfsMode           SandboxRootfsMode  `json:"rootfs_mode"`
	IdleTimeoutSeconds   int                `json:"idle_timeout_seconds"`
	EnvCiphertext        []byte             `json:"-"`
	EnvNonce             []byte             `json:"-"`
	EnvMeta              []SandboxEnvMeta   `json:"env"`
	CreatedAt            time.Time          `json:"created_at"`
	UpdatedAt            time.Time          `json:"updated_at"`
}

// SandboxSnapshot records one encrypted workspace snapshot stored in the org's object storage.
type SandboxSnapshot struct {
	ID         string    `json:"id"`
	OrgID      string    `json:"org_id"`
	SandboxID  string    `json:"sandbox_id,omitempty"`
	ProjectID  string    `json:"project_id,omitempty"`
	Name       string    `json:"name"`
	Template   string    `json:"template,omitempty"`
	Image      string    `json:"image"`
	StorageKey string    `json:"storage_key"`
	SHA256     string    `json:"sha256,omitempty"`
	SizeBytes  int64     `json:"size_bytes"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// SandboxPlatformSettings holds platform-wide sandbox policy stored under system setting "sandbox_settings".
type SandboxPlatformSettings struct {
	// AllowStandardRuntime allows explicit opt-in to standard runc/crun when no gVisor node is requested.
	AllowStandardRuntime bool `json:"allow_standard_runtime"`
	// PrepullTemplates lists template keys pre-pulled in the background on sandbox-capable workers (0 RAM).
	PrepullTemplates []string `json:"prepull_templates,omitempty"`
	// WarmPool configures per-node warm empty container count per template key. Default empty (0).
	WarmPool map[string]int `json:"warm_pool,omitempty"`
}

// SandboxExecRequest describes one non-TTY command execution inside a running sandbox.
type SandboxExecRequest struct {
	SandboxID      string            `json:"-"`
	OrgID          string            `json:"-"`
	Argv           []string          `json:"argv,omitempty"`
	Cmd            string            `json:"cmd,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Stdin          []byte            `json:"-"`
	TimeoutMS      int               `json:"timeout_ms,omitempty"`
	MaxOutputBytes int               `json:"max_output_bytes,omitempty"`
}

// SandboxExecEnd is the terminal summary of a sandbox command execution.
type SandboxExecEnd struct {
	ExitCode     int    `json:"exit_code"`
	TimedOut     bool   `json:"timed_out"`
	Truncated    bool   `json:"truncated"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	DurationMS   int64  `json:"duration_ms"`
}

// SandboxExecEvent is one chunk or terminal end event emitted by a streaming sandbox exec.
type SandboxExecEvent struct {
	Stream string          `json:"stream,omitempty"` // "stdout" | "stderr"
	Data   []byte          `json:"data,omitempty"`
	End    *SandboxExecEnd `json:"end,omitempty"`
}

// SandboxExecStream is one active streaming command execution relayed from a node agent.
type SandboxExecStream interface {
	Events() <-chan SandboxExecEvent
	Cancel()
	Close()
}

// SandboxFileEntry describes one file or directory returned by sandbox file listing.
type SandboxFileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mod_time,omitempty"`
}

// SandboxFileResult is the answer to one sandbox file read/write/list/delete operation.
type SandboxFileResult struct {
	Data      []byte             `json:"-"`
	Entries   []SandboxFileEntry `json:"entries,omitempty"`
	Size      int64              `json:"size"`
	Truncated bool               `json:"truncated,omitempty"`
}

// ValidSandboxNetworkMode reports whether m is a recognized network mode.
func ValidSandboxNetworkMode(m SandboxNetworkMode) bool {
	return m == SandboxNetworkIsolated || m == SandboxNetworkInternet || m == SandboxNetworkAllowlist
}

// ValidSandboxRuntimeMode reports whether m is a recognized runtime mode.
func ValidSandboxRuntimeMode(m SandboxRuntimeMode) bool {
	return m == SandboxRuntimeRunsc || m == SandboxRuntimeStandard
}

// ValidSandboxRootfsMode reports whether m is a recognized rootfs mode.
func ValidSandboxRootfsMode(m SandboxRootfsMode) bool {
	return m == SandboxRootfsReadonly || m == SandboxRootfsWritable
}

// MaxSandboxTmpfsDiskMB returns the maximum /home/user tmpfs size allowed for a sandbox with
// memoryMB of container RAM, reserving at least 25% of memory.max for Sentry and process overhead.
func MaxSandboxTmpfsDiskMB(memoryMB int) int {
	if memoryMB <= 0 {
		return DefaultSandboxDiskMB
	}
	return min(MaxSandboxDiskMBLimit, max(MinSandboxDiskMB, (memoryMB*3)/4))
}

// NormalizeEgressAllowlist canonicalizes and deduplicates domain patterns for allowlist mode.
func NormalizeEgressAllowlist(domains []string) []string {
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimSuffix(d, ".")
		if d == "" || slices.Contains(out, d) {
			continue
		}
		out = append(out, d)
	}
	return out
}
