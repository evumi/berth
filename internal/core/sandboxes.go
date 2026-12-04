package core

import (
	"slices"
	"strings"
	"time"
)

// SandboxStatus is the lifecycle state of an ephemeral isolated sandbox container.
type SandboxStatus string

const (
	SandboxCreating SandboxStatus = "creating"
	SandboxRunning  SandboxStatus = "running"
	SandboxStopping SandboxStatus = "stopping"
	SandboxStopped  SandboxStatus = "stopped"
	SandboxExpired  SandboxStatus = "expired"
	SandboxFailed   SandboxStatus = "failed"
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
	DefaultSandboxPids               = 256
	MinSandboxPids                   = 32
	MaxSandboxPids                   = 2048
	DefaultSandboxIdleTimeoutSeconds = 300
	MinSandboxIdleTimeoutSeconds     = 60
	MaxSandboxIdleTimeoutSeconds     = 3600
	MaxSandboxHardLifetime           = 24 * time.Hour

	DefaultSandboxExecTimeoutMS = 60_000
	MinSandboxExecTimeoutMS     = 1_000
	MaxSandboxExecTimeoutMS     = 600_000

	MaxSandboxFileBytes         = 4 << 20   // 4 MiB
	MaxSandboxSyncOutputBytes   = 2 << 20   // 2 MiB
	MaxSandboxStreamOutputBytes = 32 << 20  // 32 MiB
	MaxSandboxStdinBytes        = 1 << 20   // 1 MiB
	MaxSandboxPreviewPorts      = 2
	MaxSandboxEgressDomains         = 64
	MaxSandboxSnapshotBytes         = 256 << 20 // 256 MiB
	MaxCustomSandboxTemplatesPerOrg = 50
	SandboxRetentionDays            = 7

	// Org quota defaults when neither the org nor the panel sets an explicit limit.
	DefaultMaxSandboxes       = 10
	DefaultMaxSandboxCPUMilli = 8000
	DefaultMaxSandboxMemoryMB = 8192
)

// SandboxEnvMeta stores the non-secret summary of one sandbox environment variable.
type SandboxEnvMeta struct {
	Key   string `json:"key"`
	Last4 string `json:"last4"`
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
	ID                   string               `json:"id"`
	OrgID                string               `json:"org_id"`
	ProjectID            string               `json:"project_id,omitempty"`
	CreatedBy            string               `json:"created_by,omitempty"`
	Name                 string               `json:"name,omitempty"`
	Template             string               `json:"template,omitempty"`
	Image                string               `json:"image"`
	RegistryCredentialID string               `json:"registry_credential_id,omitempty"`
	NodeID               string               `json:"node_id,omitempty"`
	ContainerID          string               `json:"container_id,omitempty"`
	Status               SandboxStatus        `json:"status"`
	CPUMilli             int                  `json:"cpu_milli"`
	MemoryMB             int                  `json:"memory_mb"`
	DiskMB               int                  `json:"disk_mb"`
	PidsLimit            int                  `json:"pids_limit"`
	NetworkMode          SandboxNetworkMode   `json:"network_mode"`
	EgressAllowlist      []string             `json:"egress_allowlist,omitempty"`
	RuntimeMode          SandboxRuntimeMode   `json:"runtime_mode"`
	RootfsMode           SandboxRootfsMode    `json:"rootfs_mode"`
	EnvCiphertext        []byte               `json:"-"`
	EnvNonce             []byte               `json:"-"`
	EnvMeta              []SandboxEnvMeta     `json:"env"`
	PreviewPorts         []SandboxPreviewPort `json:"preview_ports,omitempty"`
	FromSnapshotID       string               `json:"from_snapshot_id,omitempty"`
	IdleTimeoutSeconds   int                  `json:"idle_timeout_seconds"`
	LastActivityAt       time.Time            `json:"last_activity_at"`
	ExpiresAt            time.Time            `json:"expires_at"`
	HardExpiresAt        time.Time            `json:"hard_expires_at"`
	Error                string               `json:"error,omitempty"`
	Usage                *SandboxLiveUsage    `json:"usage,omitempty"`
	CreatedAt            time.Time            `json:"created_at"`
	StoppedAt            time.Time            `json:"stopped_at,omitempty"`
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

// IsActive reports whether the sandbox still holds or is allocating node resources.
func (s *Sandbox) IsActive() bool {
	if s == nil {
		return false
	}
	return s.Status == SandboxCreating || s.Status == SandboxRunning
}

// SandboxRef is the minimal cross-org reference returned by SystemStore maintenance queries.
type SandboxRef struct {
	ID          string
	OrgID       string
	NodeID      string
	ContainerID string
	Status      SandboxStatus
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
