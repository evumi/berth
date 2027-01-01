package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSandboxTimeout    = 90 * time.Second
	sandboxExecDefaultMS     = 60_000
	sandboxExecTimeoutBuffer = 30 * time.Second
	sandboxExecMaxTimeout    = 630 * time.Second
	sandboxLongOpTimeout     = 330 * time.Second
	maxSandboxRespBytes      = 16 << 20 // 16 MiB
)

// SandboxEgressSecretInput configures one host-side egress proxy credential injection rule.
type SandboxEgressSecretInput struct {
	Name           string `json:"name"`
	TargetBaseURL  string `json:"target_base_url"`
	HeaderName     string `json:"header_name"`
	HeaderPrefix   string `json:"header_prefix,omitempty"`
	SecretValue    string `json:"secret_value"`
	EnvBaseURL     string `json:"env_base_url,omitempty"`
	EnvPlaceholder string `json:"env_placeholder,omitempty"`
}

// SandboxEgressSecretMeta is the non-secret summary of one configured egress secret.
type SandboxEgressSecretMeta struct {
	Name           string `json:"name"`
	TargetBaseURL  string `json:"target_base_url"`
	HeaderName     string `json:"header_name"`
	HeaderPrefix   string `json:"header_prefix,omitempty"`
	EnvBaseURL     string `json:"env_base_url,omitempty"`
	EnvPlaceholder string `json:"env_placeholder,omitempty"`
	Last4          string `json:"last4"`
}

// SandboxEnvMeta is the non-secret summary of one sandbox environment variable.
type SandboxEnvMeta struct {
	Key   string `json:"key"`
	Last4 string `json:"last4"`
}

// SandboxStartupInput is the process a sandbox runs from every start. Argv is stored in plain
// text, so secrets belong in Env.
type SandboxStartupInput struct {
	Argv    []string          `json:"argv"`
	Cwd     string            `json:"cwd,omitempty"` // default /home/user
	Env     map[string]string `json:"env,omitempty"`
	Restart string            `json:"restart,omitempty"` // "always" (default) | "on-failure" | "never"
}

// SandboxStartup is the saved startup process of a sandbox. Env holds metadata only.
type SandboxStartup struct {
	Argv    []string         `json:"argv"`
	Cwd     string           `json:"cwd"`
	Env     []SandboxEnvMeta `json:"env,omitempty"`
	Restart string           `json:"restart"`
	// Status is set only by Get.
	Status *SandboxStartupStatus `json:"status,omitempty"`
}

// SandboxStartupStatus is the live state of a startup process.
type SandboxStartupStatus struct {
	State         string    `json:"state"` // "running" | "backoff" | "exited" | "killed" | "stopped" | "unknown"
	ExitCode      *int      `json:"exit_code,omitempty"`
	RestartCount  int       `json:"restart_count"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	ExitedAt      time.Time `json:"exited_at,omitempty"`
	NextRestartAt time.Time `json:"next_restart_at,omitempty"`
}

// SandboxPreviewPort describes one exposed temporary HTTPS preview port on a sandbox.
type SandboxPreviewPort struct {
	ContainerPort int       `json:"container_port"`
	HostPort      int       `json:"host_port,omitempty"`
	BackendAddr   string    `json:"backend_addr,omitempty"`
	Hostname      string    `json:"hostname"`
	Protected     bool      `json:"protected"`
	CreatedAt     time.Time `json:"created_at"`
}

// Sandbox is one org-scoped ephemeral isolated execution container.
type Sandbox struct {
	ID                   string                    `json:"id"`
	OrgID                string                    `json:"org_id"`
	ProjectID            string                    `json:"project_id,omitempty"`
	CreatedBy            string                    `json:"created_by,omitempty"`
	Name                 string                    `json:"name,omitempty"`
	Template             string                    `json:"template,omitempty"`
	Image                string                    `json:"image"`
	RegistryCredentialID string                    `json:"registry_credential_id,omitempty"`
	NodeID               string                    `json:"node_id,omitempty"`
	ContainerID          string                    `json:"container_id,omitempty"`
	Status               string                    `json:"status"`
	CPUMilli             int                       `json:"cpu_milli"`
	MemoryMB             int                       `json:"memory_mb"`
	DiskMB               int                       `json:"disk_mb"`
	PidsLimit            int                       `json:"pids_limit"`
	NetworkMode          string                    `json:"network_mode"`
	EgressAllowlist      []string                  `json:"egress_allowlist,omitempty"`
	RuntimeMode          string                    `json:"runtime_mode"`
	RootfsMode           string                    `json:"rootfs_mode"`
	StorageMode          string                    `json:"storage_mode,omitempty"`
	WorkspaceMode        string                    `json:"workspace_mode,omitempty"`
	LifecycleMode        string                    `json:"lifecycle_mode,omitempty"`
	IdleAction           string                    `json:"idle_action,omitempty"`
	VolumeName           string                    `json:"volume_name,omitempty"`
	ExternalUserID       string                    `json:"external_user_id,omitempty"`
	TokenEpoch           int                       `json:"token_epoch,omitempty"`
	CheckpointState      string                    `json:"checkpoint_state,omitempty"`
	CheckpointID         string                    `json:"checkpoint_id,omitempty"`
	CheckpointSizeBytes  int64                     `json:"checkpoint_size_bytes,omitempty"`
	Env                  []SandboxEnvMeta          `json:"env,omitempty"`
	Startup              *SandboxStartup           `json:"startup,omitempty"`
	EgressSecrets        []SandboxEgressSecretMeta `json:"egress_secrets,omitempty"`
	PreviewPorts         []SandboxPreviewPort      `json:"preview_ports,omitempty"`
	FromSnapshotID       string                    `json:"from_snapshot_id,omitempty"`
	IdleTimeoutSeconds   int                       `json:"idle_timeout_seconds"`
	LastActivityAt       time.Time                 `json:"last_activity_at"`
	ExpiresAt            time.Time                 `json:"expires_at"`
	HardExpiresAt        time.Time                 `json:"hard_expires_at"`
	Error                string                    `json:"error,omitempty"`
	Usage                *SandboxLiveUsage         `json:"usage,omitempty"`
	DataURL              string                    `json:"data_url,omitempty"`
	CreatedAt            time.Time                 `json:"created_at"`
	StoppedAt            time.Time                 `json:"stopped_at,omitempty"`
}

// SandboxLiveUsage is the latest ephemeral container telemetry from the node agent.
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
	UsedBytes  int64  `json:"used_bytes"`
	LimitBytes int64  `json:"limit_bytes"`
}

// SandboxStats combines live CPU/RAM metrics with mount usage for a sandbox.
type SandboxStats struct {
	CPUMilli   int                 `json:"cpu_milli"`
	MemoryMB   int                 `json:"memory_mb"`
	NetRxBytes int64               `json:"net_rx_bytes,omitempty"`
	NetTxBytes int64               `json:"net_tx_bytes,omitempty"`
	SampledAt  time.Time           `json:"sampled_at,omitempty"`
	Mounts     []SandboxMountUsage `json:"mounts"`
}

// SandboxTemplate describes one built-in sandbox runtime image template.
type SandboxTemplate struct {
	Key                    string   `json:"key"`
	Name                   string   `json:"name"`
	Description            string   `json:"description"`
	Category               string   `json:"category,omitempty"`
	Image                  string   `json:"image"`
	DefaultCPUMilli        int      `json:"default_cpu_milli"`
	DefaultMemoryMB        int      `json:"default_memory_mb"`
	DefaultDiskMB          int      `json:"default_disk_mb"`
	DefaultNetworkMode     string   `json:"default_network_mode,omitempty"`
	DefaultEgressAllowlist []string `json:"default_egress_allowlist,omitempty"`
	RecommendedEnvKeys     []string `json:"recommended_env_keys,omitempty"`
	Architectures          []string `json:"architectures,omitempty"`
	DefaultStorageMode     string   `json:"default_storage_mode,omitempty"`
	DefaultLifecycleMode   string   `json:"default_lifecycle_mode,omitempty"`

	DefaultStartup *SandboxStartupInput `json:"default_startup,omitempty"`
}

// SandboxCreateOptions configures a new isolated sandbox.
type SandboxCreateOptions struct {
	Name                 string                     `json:"name,omitempty"`
	ProjectID            string                     `json:"project_id,omitempty"`
	Template             string                     `json:"template,omitempty"`
	TemplateID           string                     `json:"template_id,omitempty"`
	Image                string                     `json:"image,omitempty"`
	RegistryCredentialID string                     `json:"registry_credential_id,omitempty"`
	NodeID               string                     `json:"node_id,omitempty"`
	CPUMilli             int                        `json:"cpu_milli,omitempty"`
	MemoryMB             int                        `json:"memory_mb,omitempty"`
	DiskMB               int                        `json:"disk_mb,omitempty"`
	PidsLimit            int                        `json:"pids_limit,omitempty"`
	NetworkMode          string                     `json:"network_mode,omitempty"`
	EgressAllowlist      []string                   `json:"egress_allowlist,omitempty"`
	RuntimeMode          string                     `json:"runtime_mode,omitempty"`
	RootfsMode           string                     `json:"rootfs_mode,omitempty"`
	StorageMode          string                     `json:"storage_mode,omitempty"`
	WorkspaceMode        string                     `json:"workspace_mode,omitempty"`
	LifecycleMode        string                     `json:"lifecycle_mode,omitempty"`
	IdleAction           string                     `json:"idle_action,omitempty"`
	ExternalUserID       string                     `json:"external_user_id,omitempty"`
	IdleTimeoutSeconds   int                        `json:"idle_timeout_seconds,omitempty"`
	Env                  map[string]string          `json:"env,omitempty"`
	EgressSecrets        []SandboxEgressSecretInput `json:"egress_secrets,omitempty"`
	FromSnapshotID       string                     `json:"from_snapshot_id,omitempty"`
	Startup              *SandboxStartupInput       `json:"startup,omitempty"`
}

// SandboxUpdateOptions changes the image of a stopped storage_mode=volume sandbox. Nil fields
// keep their value.
type SandboxUpdateOptions struct {
	Image                *string `json:"image,omitempty"`
	Template             *string `json:"template,omitempty"`
	TemplateID           *string `json:"template_id,omitempty"`
	RegistryCredentialID *string `json:"registry_credential_id,omitempty"`
}

// SandboxListOptions filters sandboxes returned by List.
type SandboxListOptions struct {
	Status         string
	NodeID         string
	ProjectID      string
	ExternalUserID string
	Limit          int
}

// SandboxExecOptions configures a synchronous non-TTY command execution inside a sandbox.
type SandboxExecOptions struct {
	Argv           []string          `json:"argv,omitempty"`
	Cmd            string            `json:"cmd,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Stdin          string            `json:"stdin,omitempty"`
	StdinEncoding  string            `json:"stdin_encoding,omitempty"`
	TimeoutMS      int               `json:"timeout_ms,omitempty"`
	MaxOutputBytes int               `json:"max_output_bytes,omitempty"`
}

// SandboxExecResult is the outcome of one synchronous sandbox command execution.
type SandboxExecResult struct {
	ExitCode     int    `json:"exit_code"`
	Stdout       string `json:"stdout"`
	Stderr       string `json:"stderr"`
	DurationMS   int64  `json:"duration_ms"`
	TimedOut     bool   `json:"timed_out"`
	Truncated    bool   `json:"truncated"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// SandboxFileContent is the answer to ReadFile.
type SandboxFileContent struct {
	Path      string `json:"path,omitempty"`
	Content   string `json:"content"`
	Encoding  string `json:"encoding,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// SandboxFileWriteOptions configures WriteFile.
type SandboxFileWriteOptions struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Encoding string `json:"encoding,omitempty"`
	Mode     string `json:"mode,omitempty"`
}

// SandboxFileWriteResult is the answer to WriteFile.
type SandboxFileWriteResult struct {
	Path string `json:"path,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// SandboxFileEntry describes one file or directory entry returned by ListFiles.
type SandboxFileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mod_time,omitempty"`
}

// SandboxExposePortResult is returned when a temporary preview port is exposed on a sandbox.
type SandboxExposePortResult struct {
	Port        SandboxPreviewPort `json:"port"`
	URL         string             `json:"url"`
	AccessToken string             `json:"access_token,omitempty"`
}

// SandboxSnapshot describes one encrypted workspace snapshot stored for an organization.
type SandboxSnapshot struct {
	ID         string    `json:"id"`
	OrgID      string    `json:"org_id"`
	SandboxID  string    `json:"sandbox_id,omitempty"`
	Name       string    `json:"name"`
	Template   string    `json:"template,omitempty"`
	Image      string    `json:"image"`
	StorageKey string    `json:"storage_key,omitempty"`
	SHA256     string    `json:"sha256,omitempty"`
	SizeBytes  int64     `json:"size_bytes"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// SandboxClientOption customizes a SandboxClient.
type SandboxClientOption func(*SandboxClient)

// WithSandboxHTTPClient sets the underlying HTTP client.
func WithSandboxHTTPClient(hc *http.Client) SandboxClientOption {
	return func(c *SandboxClient) {
		if hc != nil {
			c.hc = hc
		}
	}
}

// WithSandboxTimeout sets the default per-request timeout used when ctx has no deadline. A file
// transfer may take longer, as long as it keeps moving.
func WithSandboxTimeout(d time.Duration) SandboxClientOption {
	return func(c *SandboxClient) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithSandboxProject scopes SandboxClient requests to /api/v1/orgs/{org}/projects/{project}/sandboxes...
// so project-scoped machine tokens work seamlessly.
func WithSandboxProject(projectID string) SandboxClientOption {
	return func(c *SandboxClient) {
		c.projectID = strings.TrimSpace(projectID)
	}
}

// SandboxClient calls Berth's Isolated Sandboxes REST API (/api/v1/orgs/{org}/sandboxes...).
// It uses only the Go standard library and is safe for concurrent use.
type SandboxClient struct {
	baseURL   string
	orgID     string
	projectID string
	token     string
	timeout   time.Duration
	hc        *http.Client
}

// NewSandboxClient constructs a client for one organization's sandboxes.
// baseURL may be the panel origin (e.g. "https://panel.example.com") with or without "/api/v1".
func NewSandboxClient(baseURL, orgID, token string, opts ...SandboxClientOption) *SandboxClient {
	base := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(baseURL), "/"), "/api/v1")
	c := &SandboxClient{
		baseURL: base,
		orgID:   strings.TrimSpace(orgID),
		token:   strings.TrimSpace(token),
		timeout: defaultSandboxTimeout,
		hc:      &http.Client{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Templates lists the built-in sandbox runtime templates.
func (c *SandboxClient) Templates(ctx context.Context) ([]SandboxTemplate, error) {
	data, _, err := c.doRaw(ctx, http.MethodGet, "/templates", nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[SandboxTemplate](data, "templates", "items")
}

// Create creates and starts an isolated sandbox, waiting until it is running.
func (c *SandboxClient) Create(ctx context.Context, opts SandboxCreateOptions) (*Sandbox, error) {
	var out Sandbox
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, "", nil, opts, &out, c.longOpTimeout()); err != nil {
		return nil, err
	}
	return &out, nil
}

// List returns sandboxes belonging to the client's organization.
func (c *SandboxClient) List(ctx context.Context, opts *SandboxListOptions) ([]Sandbox, error) {
	q := url.Values{}
	if opts != nil {
		if s := strings.TrimSpace(opts.Status); s != "" {
			q.Set("status", s)
		}
		if n := strings.TrimSpace(opts.NodeID); n != "" {
			q.Set("node_id", n)
		}
		if p := strings.TrimSpace(opts.ProjectID); p != "" {
			q.Set("project_id", p)
		}
		if eu := strings.TrimSpace(opts.ExternalUserID); eu != "" {
			q.Set("external_user_id", eu)
		}
		if opts.Limit > 0 {
			q.Set("limit", strconv.Itoa(opts.Limit))
		}
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "", q, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[Sandbox](data, "items", "sandboxes")
}

// Get returns a single sandbox by ID.
func (c *SandboxClient) Get(ctx context.Context, sandboxID string) (*Sandbox, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out Sandbox
	if err := c.doJSON(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Update changes the image a stopped volume sandbox uses from its next start.
func (c *SandboxClient) Update(ctx context.Context, sandboxID string, opts SandboxUpdateOptions) (*Sandbox, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out Sandbox
	if err := c.doJSON(ctx, http.MethodPatch, "/"+url.PathEscape(sandboxID), nil, opts, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Exec runs a synchronous non-TTY command inside a running sandbox.
func (c *SandboxClient) Exec(ctx context.Context, sandboxID string, opts SandboxExecOptions) (*SandboxExecResult, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if opts.Cmd == "" && len(opts.Argv) == 0 {
		return nil, &Error{Code: "bad_request", Message: "one of Cmd or Argv is required"}
	}
	if opts.Cmd != "" && len(opts.Argv) > 0 {
		return nil, &Error{Code: "bad_request", Message: "Cmd and Argv are mutually exclusive"}
	}
	var out SandboxExecResult
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/exec", nil, opts, &out, c.execTimeout(opts.TimeoutMS)); err != nil {
		return nil, err
	}
	return &out, nil
}

// ReadFile reads one file from a running sandbox. encoding may be "", "utf8", or "base64".
func (c *SandboxClient) ReadFile(ctx context.Context, sandboxID, path, encoding string) (*SandboxFileContent, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	path = strings.TrimSpace(path)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if path == "" {
		return nil, &Error{Code: "bad_request", Message: "path is required"}
	}
	q := url.Values{}
	q.Set("path", path)
	if encoding != "" {
		q.Set("encoding", encoding)
	}
	data, ct, err := c.doRaw(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/files", q, nil)
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(ct), "application/json") || (len(bytes.TrimSpace(data)) > 0 && bytes.TrimSpace(data)[0] == '{') {
		var out SandboxFileContent
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, &Error{Code: "invalid_response", Status: http.StatusOK, Message: "response is not valid JSON", Err: err}
		}
		if out.Path == "" {
			out.Path = path
		}
		return &out, nil
	}
	return &SandboxFileContent{Path: path, Content: string(data), Encoding: encoding, Size: int64(len(data))}, nil
}

// WriteFile writes a file inside a running sandbox.
func (c *SandboxClient) WriteFile(ctx context.Context, sandboxID string, opts SandboxFileWriteOptions) (*SandboxFileWriteResult, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	opts.Path = strings.TrimSpace(opts.Path)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if opts.Path == "" {
		return nil, &Error{Code: "bad_request", Message: "path is required"}
	}
	var out SandboxFileWriteResult
	if err := c.doJSON(ctx, http.MethodPut, "/"+url.PathEscape(sandboxID)+"/files", nil, opts, &out); err != nil {
		return nil, err
	}
	if out.Path == "" {
		out.Path = opts.Path
	}
	return &out, nil
}

// ListFiles lists directory entries inside a running sandbox. Empty path defaults to /home/user.
func (c *SandboxClient) ListFiles(ctx context.Context, sandboxID, path string, depth int) ([]SandboxFileEntry, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	path = strings.TrimSpace(path)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if path == "" {
		path = "/home/user"
	}
	q := url.Values{}
	q.Set("list", "1")
	q.Set("path", path)
	if depth > 0 {
		q.Set("depth", strconv.Itoa(depth))
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/files", q, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[SandboxFileEntry](data, "entries", "items")
}

// DeleteFile deletes a file or directory inside a running sandbox.
func (c *SandboxClient) DeleteFile(ctx context.Context, sandboxID, path string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	path = strings.TrimSpace(path)
	if sandboxID == "" {
		return &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if path == "" {
		return &Error{Code: "bad_request", Message: "path is required"}
	}
	q := url.Values{}
	q.Set("path", path)
	return c.doJSON(ctx, http.MethodDelete, "/"+url.PathEscape(sandboxID)+"/files", q, nil, nil)
}

// ExtendTimeout updates a running sandbox's idle timeout in seconds (bounded by the 24h hard limit).
func (c *SandboxClient) ExtendTimeout(ctx context.Context, sandboxID string, idleTimeoutSeconds int) (*Sandbox, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if idleTimeoutSeconds <= 0 {
		return nil, &Error{Code: "bad_request", Message: "idleTimeoutSeconds must be positive"}
	}
	var out Sandbox
	body := map[string]int{"idle_timeout_seconds": idleTimeoutSeconds}
	if err := c.doJSON(ctx, http.MethodPatch, "/"+url.PathEscape(sandboxID)+"/timeout", nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Kill immediately terminates and destroys a running sandbox container.
// An optional reason may be supplied as the last argument.
func (c *SandboxClient) Kill(ctx context.Context, sandboxID string, reason ...string) (*Sandbox, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var body any = struct{}{}
	if len(reason) > 0 {
		if r := strings.TrimSpace(reason[0]); r != "" {
			body = map[string]string{"reason": r}
		}
	}
	data, _, err := c.doRaw(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/kill", nil, body)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var out Sandbox
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, &Error{Code: "invalid_response", Status: http.StatusOK, Message: "response is not valid JSON", Err: err}
	}
	return &out, nil
}

// Delete destroys (if running) and deletes a sandbox record.
func (c *SandboxClient) Delete(ctx context.Context, sandboxID string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	return c.doJSON(ctx, http.MethodDelete, "/"+url.PathEscape(sandboxID), nil, nil, nil)
}

// ExposePort exposes a temporary HTTPS preview URL for containerPort on a running sandbox.
func (c *SandboxClient) ExposePort(ctx context.Context, sandboxID string, containerPort int, protected bool) (*SandboxExposePortResult, error) {
	if c.projectID != "" {
		return nil, &Error{Code: "bad_request", Message: "ExposePort requires an org-scoped SandboxClient (omit WithSandboxProject)"}
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if containerPort < 1 || containerPort > 65535 {
		return nil, &Error{Code: "bad_request", Message: "containerPort must be between 1 and 65535"}
	}
	body := map[string]any{"container_port": containerPort, "protected": protected}
	var out SandboxExposePortResult
	if err := c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/ports", nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UnexposePort removes a previously exposed preview port from a sandbox.
func (c *SandboxClient) UnexposePort(ctx context.Context, sandboxID string, containerPort int) error {
	if c.projectID != "" {
		return &Error{Code: "bad_request", Message: "UnexposePort requires an org-scoped SandboxClient (omit WithSandboxProject)"}
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if containerPort < 1 || containerPort > 65535 {
		return &Error{Code: "bad_request", Message: "containerPort must be between 1 and 65535"}
	}
	return c.doJSON(ctx, http.MethodDelete, fmt.Sprintf("/%s/ports/%d", url.PathEscape(sandboxID), containerPort), nil, nil, nil)
}

// CreateSnapshot captures /home/user from a running sandbox into an encrypted workspace snapshot.
func (c *SandboxClient) CreateSnapshot(ctx context.Context, sandboxID, name string) (*SandboxSnapshot, error) {
	if c.projectID != "" {
		return nil, &Error{Code: "bad_request", Message: "CreateSnapshot requires an org-scoped SandboxClient (omit WithSandboxProject)"}
	}
	sandboxID = strings.TrimSpace(sandboxID)
	name = strings.TrimSpace(name)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if name == "" {
		return nil, &Error{Code: "bad_request", Message: "name is required"}
	}
	var out SandboxSnapshot
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/snapshots", nil, map[string]string{"name": name}, &out, c.longOpTimeout()); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSnapshots lists workspace snapshots in the organization.
func (c *SandboxClient) ListSnapshots(ctx context.Context) ([]SandboxSnapshot, error) {
	if c.projectID != "" {
		return nil, &Error{Code: "bad_request", Message: "ListSnapshots requires an org-scoped SandboxClient (omit WithSandboxProject)"}
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "/snapshots", nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[SandboxSnapshot](data, "items", "snapshots")
}

// DeleteSnapshot deletes a workspace snapshot by ID.
func (c *SandboxClient) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	if c.projectID != "" {
		return &Error{Code: "bad_request", Message: "DeleteSnapshot requires an org-scoped SandboxClient (omit WithSandboxProject)"}
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return &Error{Code: "bad_request", Message: "snapshotID is required"}
	}
	return c.doJSON(ctx, http.MethodDelete, "/snapshots/"+url.PathEscape(snapshotID), nil, nil, nil)
}

func (c *SandboxClient) execTimeout(timeoutMS int) time.Duration {
	base := c.timeout
	if base <= 0 {
		base = defaultSandboxTimeout
	}
	reqMS := int64(timeoutMS)
	if reqMS <= 0 {
		reqMS = sandboxExecDefaultMS
	}
	const maxExecMS = int64((sandboxExecMaxTimeout - sandboxExecTimeoutBuffer) / time.Millisecond)
	var want time.Duration
	if reqMS >= maxExecMS {
		want = sandboxExecMaxTimeout
	} else {
		want = time.Duration(reqMS)*time.Millisecond + sandboxExecTimeoutBuffer
	}
	if want > base {
		return want
	}
	return base
}

func (c *SandboxClient) longOpTimeout() time.Duration {
	if c.timeout > sandboxLongOpTimeout {
		return c.timeout
	}
	return sandboxLongOpTimeout
}

func (c *SandboxClient) doJSON(ctx context.Context, method, suffix string, query url.Values, in, out any) error {
	return c.doJSONWithTimeout(ctx, method, suffix, query, in, out, c.timeout)
}

func (c *SandboxClient) doJSONWithTimeout(ctx context.Context, method, suffix string, query url.Values, in, out any, timeout time.Duration) error {
	data, _, err := c.doRawWithTimeout(ctx, method, suffix, query, in, timeout)
	if err != nil {
		return err
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &Error{Code: "invalid_response", Status: http.StatusOK, Message: "response is not valid JSON", Err: err}
	}
	return nil
}

func (c *SandboxClient) doRaw(ctx context.Context, method, suffix string, query url.Values, in any) ([]byte, string, error) {
	return c.doRawWithTimeout(ctx, method, suffix, query, in, c.timeout)
}

func (c *SandboxClient) doRawWithTimeout(ctx context.Context, method, suffix string, query url.Values, in any, timeout time.Duration) ([]byte, string, error) {
	if c.baseURL == "" || c.orgID == "" || c.token == "" {
		return nil, "", &Error{Code: "missing_env", Message: "baseURL, orgID, and token are required"}
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, "", &Error{Code: "bad_request", Message: "cannot encode request: " + err.Error(), Err: err}
		}
		body = bytes.NewReader(b)
	}
	if timeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}
	endpoint := c.sandboxBasePrefix() + suffix
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, "", &Error{Code: "bad_request", Message: "invalid sandbox endpoint URL", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "", &Error{Code: "timeout", Message: "request timed out", Err: err}
		}
		return nil, "", &Error{Code: "network", Message: err.Error(), Err: err}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxSandboxRespBytes))
	if err != nil {
		return nil, "", &Error{Code: "network", Message: "reading response: " + err.Error(), Err: err}
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, "", responseError(res.StatusCode, data, res.Header)
	}
	return data, res.Header.Get("Content-Type"), nil
}

func decodeSandboxList[T any](data []byte, keys ...string) ([]T, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []T{}, nil
	}
	if trimmed[0] == '[' {
		var out []T
		if err := json.Unmarshal(trimmed, &out); err != nil {
			return nil, &Error{Code: "invalid_response", Status: http.StatusOK, Message: "response is not valid JSON", Err: err}
		}
		if out == nil {
			out = []T{}
		}
		return out, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, &Error{Code: "invalid_response", Status: http.StatusOK, Message: "response is not valid JSON", Err: err}
	}
	for _, k := range keys {
		if raw, ok := obj[k]; ok {
			var out []T
			if err := json.Unmarshal(raw, &out); err != nil {
				return nil, &Error{Code: "invalid_response", Status: http.StatusOK, Message: "response is not valid JSON", Err: err}
			}
			if out == nil {
				out = []T{}
			}
			return out, nil
		}
	}
	return []T{}, nil
}
