package config

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SandboxTokenIssueOptions configures IssueToken.
type SandboxTokenIssueOptions struct {
	Capabilities   []string `json:"capabilities,omitempty"`
	TTLSeconds     int      `json:"ttl_seconds,omitempty"`
	ExternalUserID string   `json:"external_user_id,omitempty"`
}

// SandboxTokenIssueResult is returned once when minting a per-sandbox bst_v1.* token.
type SandboxTokenIssueResult struct {
	Token        string    `json:"token"`
	JTI          string    `json:"jti"`
	ExpiresAt    time.Time `json:"expires_at"`
	Capabilities []string  `json:"capabilities"`
	Epoch        int       `json:"epoch"`
	DataURL      string    `json:"data_url,omitempty"`
	FallbackURL  string    `json:"fallback_url"`
}

// SandboxPauseOptions configures Pause.
type SandboxPauseOptions struct {
	ArchiveToS3 bool `json:"archive_to_s3,omitempty"`
	// Archive is a deprecated alias for ArchiveToS3 kept for source compatibility.
	Archive  bool   `json:"-"`
	Fallback string `json:"fallback,omitempty"` // "" | "stop"
}

// MarshalJSON normalizes Archive / ArchiveToS3 onto the wire field "archive_to_s3".
func (o SandboxPauseOptions) MarshalJSON() ([]byte, error) {
	wire := struct {
		ArchiveToS3 bool   `json:"archive_to_s3,omitempty"`
		Fallback    string `json:"fallback,omitempty"`
	}{
		ArchiveToS3: o.ArchiveToS3 || o.Archive,
		Fallback:    strings.TrimSpace(o.Fallback),
	}
	return json.Marshal(wire)
}

// SandboxResumeOptions configures Resume.
type SandboxResumeOptions struct {
	Fallback string `json:"fallback,omitempty"` // "" | "cold_start"
	// AllowColdFallback is a deprecated alias for Fallback: "cold_start".
	AllowColdFallback bool `json:"-"`
}

// MarshalJSON normalizes AllowColdFallback onto the wire field "fallback": "cold_start".
func (o SandboxResumeOptions) MarshalJSON() ([]byte, error) {
	fb := strings.TrimSpace(o.Fallback)
	if fb == "" && o.AllowColdFallback {
		fb = "cold_start"
	}
	wire := struct {
		Fallback string `json:"fallback,omitempty"`
	}{Fallback: fb}
	return json.Marshal(wire)
}

// SandboxResumeResult is returned by Resume.
type SandboxResumeResult struct {
	Sandbox      *Sandbox `json:"sandbox"`
	RestoredMode string   `json:"restored_mode"` // "memory" | "cold_start"
}

// SandboxForkOptions configures Fork.
type SandboxForkOptions struct {
	Name          string `json:"name,omitempty"`
	ProjectID     string `json:"project_id,omitempty"`
	StorageMode   string `json:"storage_mode,omitempty"`
	WorkspaceMode string `json:"workspace_mode,omitempty"`
	LifecycleMode string `json:"lifecycle_mode,omitempty"`
	IdleAction    string `json:"idle_action,omitempty"`
	DiskMB        int    `json:"disk_mb,omitempty"`
}

// CustomSandboxTemplate describes a saved org-level custom template preset.
type CustomSandboxTemplate struct {
	ID                   string           `json:"id"`
	OrgID                string           `json:"org_id"`
	Name                 string           `json:"name"`
	Description          string           `json:"description,omitempty"`
	Image                string           `json:"image"`
	RegistryCredentialID string           `json:"registry_credential_id,omitempty"`
	CPUMilli             int              `json:"cpu_milli"`
	MemoryMB             int              `json:"memory_mb"`
	DiskMB               int              `json:"disk_mb"`
	PidsLimit            int              `json:"pids_limit"`
	NetworkMode          string           `json:"network_mode"`
	EgressAllowlist      []string         `json:"egress_allowlist,omitempty"`
	RuntimeMode          string           `json:"runtime_mode"`
	RootfsMode           string           `json:"rootfs_mode"`
	IdleTimeoutSeconds   int              `json:"idle_timeout_seconds"`
	Env                  []SandboxEnvMeta `json:"env,omitempty"`
	CreatedAt            time.Time        `json:"created_at"`
	UpdatedAt            time.Time        `json:"updated_at"`
}

// SandboxProcess describes one managed background process inside a sandbox.
type SandboxProcess struct {
	ID         string    `json:"id"`
	Tag        string    `json:"tag,omitempty"`
	CmdSummary string    `json:"cmd_summary"`
	Status     string    `json:"status"`
	ExitCode   int       `json:"exit_code"`
	StartedAt  time.Time `json:"started_at"`
	ExitedAt   time.Time `json:"exited_at,omitempty"`
	// RestartCount and NextRestartAt are set only for the startup process (ID "startup").
	RestartCount  int       `json:"restart_count,omitempty"`
	NextRestartAt time.Time `json:"next_restart_at,omitempty"`
}

// SandboxProcessStartOptions configures StartProcess.
type SandboxProcessStartOptions struct {
	Argv []string          `json:"argv,omitempty"`
	Cmd  string            `json:"cmd,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	Tag  string            `json:"tag,omitempty"`
}

// SandboxWatchEvent represents one filesystem event from WatchFiles SSE.
type SandboxWatchEvent struct {
	Type  string    `json:"type"`
	Path  string    `json:"path"`
	IsDir bool      `json:"is_dir,omitempty"`
	At    time.Time `json:"at"`
}

// SandboxCodeContext describes a stateful code interpreter kernel context.
type SandboxCodeContext struct {
	ID        string    `json:"id"`
	Language  string    `json:"language"`
	Cwd       string    `json:"cwd,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// SandboxCodeOutputItem carries rich MIME outputs from a code cell.
type SandboxCodeOutputItem struct {
	Text       string `json:"text,omitempty"`
	HTML       string `json:"html,omitempty"`
	Markdown   string `json:"markdown,omitempty"`
	SVG        string `json:"svg,omitempty"`
	PNGBase64  string `json:"png_base64,omitempty"`
	JPEGBase64 string `json:"jpeg_base64,omitempty"`
	JSON       string `json:"json,omitempty"`
}

// SandboxCodeError describes an uncaught exception from RunCode.
type SandboxCodeError struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Traceback string `json:"traceback,omitempty"`
}

// SandboxCodeRunOptions configures RunCode.
type SandboxCodeRunOptions struct {
	ContextID string            `json:"context_id,omitempty"`
	Language  string            `json:"language,omitempty"`
	Code      string            `json:"code"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMS int               `json:"timeout_ms,omitempty"`
}

// SandboxCodeRunResult is the structured result of RunCode.
type SandboxCodeRunResult struct {
	ContextID      string                  `json:"context_id,omitempty"`
	Stdout         string                  `json:"stdout"`
	Stderr         string                  `json:"stderr"`
	Results        []SandboxCodeOutputItem `json:"results,omitempty"`
	Error          *SandboxCodeError       `json:"error,omitempty"`
	ExecutionCount int                     `json:"execution_count"`
	DurationMS     int64                   `json:"duration_ms"`
}

// SandboxUsageQuery filters QueryUsage and ExportUsage.
type SandboxUsageQuery struct {
	Granularity    string
	GroupBy        string
	From           string
	To             string
	ProjectID      string
	ExternalUserID string
	Template       string
	Limit          int
}

// SandboxUsageBucket is one aggregated metering row from the immutable sandbox usage ledger.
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

func (c *SandboxClient) sandboxBasePrefix() string {
	if c.projectID != "" {
		return c.baseURL + "/api/v1/orgs/" + url.PathEscape(c.orgID) + "/projects/" + url.PathEscape(c.projectID) + "/sandboxes"
	}
	return c.baseURL + "/api/v1/orgs/" + url.PathEscape(c.orgID) + "/sandboxes"
}

// Stats returns live CPU/RAM and mount usage for a running sandbox.
func (c *SandboxClient) Stats(ctx context.Context, sandboxID string) (*SandboxStats, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out SandboxStats
	if err := c.doJSON(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/stats", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListCustomTemplates lists organization custom sandbox template presets.
func (c *SandboxClient) ListCustomTemplates(ctx context.Context) ([]CustomSandboxTemplate, error) {
	if c.projectID != "" {
		return nil, &Error{Code: "bad_request", Message: "ListCustomTemplates requires an org-scoped SandboxClient (omit WithSandboxProject)"}
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "/templates", nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[CustomSandboxTemplate](data, "custom_templates")
}

// Stop stops a volume-backed sandbox while preserving its persistent workspace volume.
func (c *SandboxClient) Stop(ctx context.Context, sandboxID string) (*Sandbox, error) {
	return c.postLifecycle(ctx, sandboxID, "/stop", struct{}{})
}

// Start restarts a stopped volume-backed sandbox.
func (c *SandboxClient) Start(ctx context.Context, sandboxID string) (*Sandbox, error) {
	return c.postLifecycle(ctx, sandboxID, "/start", struct{}{})
}

// Pause performs a memory-level gVisor checkpoint pause (or fallback="stop").
func (c *SandboxClient) Pause(ctx context.Context, sandboxID string, opts SandboxPauseOptions) (*Sandbox, error) {
	return c.postLifecycle(ctx, sandboxID, "/pause", opts)
}

// Resume restores a paused sandbox from its memory checkpoint (or cold_start when allowed).
func (c *SandboxClient) Resume(ctx context.Context, sandboxID string, opts SandboxResumeOptions) (*SandboxResumeResult, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out SandboxResumeResult
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/resume", nil, opts, &out, c.longOpTimeout()); err != nil {
		return nil, err
	}
	return &out, nil
}

// Revert restores /home/user inside a running sandbox from an existing workspace snapshot.
func (c *SandboxClient) Revert(ctx context.Context, sandboxID, snapshotID string) (*Sandbox, error) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return nil, &Error{Code: "bad_request", Message: "snapshotID is required"}
	}
	return c.postLifecycle(ctx, sandboxID, "/revert", map[string]string{"snapshot_id": snapshotID})
}

// Fork clones a running sandbox into a new sandbox on the same node.
func (c *SandboxClient) Fork(ctx context.Context, sandboxID string, opts SandboxForkOptions) (*Sandbox, error) {
	return c.postLifecycle(ctx, sandboxID, "/fork", opts)
}

func (c *SandboxClient) postLifecycle(ctx context.Context, sandboxID, action string, body any) (*Sandbox, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out Sandbox
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+action, nil, body, &out, c.longOpTimeout()); err != nil {
		return nil, err
	}
	return &out, nil
}

// IssueToken mints a short-lived Ed25519 single-sandbox scoped token (bst_v1.*).
func (c *SandboxClient) IssueToken(ctx context.Context, sandboxID string, opts SandboxTokenIssueOptions) (*SandboxTokenIssueResult, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out SandboxTokenIssueResult
	if err := c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/tokens", nil, opts, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RevokeTokens revokes either a single token JTI or all tokens for sandboxID (epoch bump).
func (c *SandboxClient) RevokeTokens(ctx context.Context, sandboxID, jti string, all bool) (int, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return 0, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out struct {
		Epoch int `json:"epoch"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/tokens/revoke", nil, map[string]any{"jti": jti, "all": all}, &out); err != nil {
		return 0, err
	}
	return out.Epoch, nil
}

// StartProcess starts a managed background process in a running sandbox.
func (c *SandboxClient) StartProcess(ctx context.Context, sandboxID string, opts SandboxProcessStartOptions) (*SandboxProcess, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	var out SandboxProcess
	if err := c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/processes", nil, opts, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListProcesses lists managed background processes for a sandbox.
func (c *SandboxClient) ListProcesses(ctx context.Context, sandboxID string) ([]SandboxProcess, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/processes", nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[SandboxProcess](data, "items")
}

// GetProcess returns metadata for one managed background process.
func (c *SandboxClient) GetProcess(ctx context.Context, sandboxID, procID string) (*SandboxProcess, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	procID = strings.TrimSpace(procID)
	if sandboxID == "" || procID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID and procID are required"}
	}
	var out SandboxProcess
	if err := c.doJSON(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/processes/"+url.PathEscape(procID), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ProcessLogs returns the redacted log tail of one managed background process.
func (c *SandboxClient) ProcessLogs(ctx context.Context, sandboxID, procID string, tailBytes int) (string, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	procID = strings.TrimSpace(procID)
	if sandboxID == "" || procID == "" {
		return "", &Error{Code: "bad_request", Message: "sandboxID and procID are required"}
	}
	if tailBytes < 0 {
		return "", &Error{Code: "bad_request", Message: "tailBytes must be non-negative"}
	}
	q := url.Values{}
	if tailBytes > 0 {
		q.Set("tail_bytes", strconv.Itoa(tailBytes))
	}
	var out struct {
		Logs string `json:"logs"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/processes/"+url.PathEscape(procID)+"/logs", q, nil, &out); err != nil {
		return "", err
	}
	return out.Logs, nil
}

// SendProcessInput writes stdin bytes to a running background process.
func (c *SandboxClient) SendProcessInput(ctx context.Context, sandboxID, procID, data string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	procID = strings.TrimSpace(procID)
	if sandboxID == "" || procID == "" {
		return &Error{Code: "bad_request", Message: "sandboxID and procID are required"}
	}
	return c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/processes/"+url.PathEscape(procID)+"/input", nil, map[string]string{"data": data}, nil)
}

// SignalProcess sends INT, TERM, KILL, or HUP to a managed background process.
func (c *SandboxClient) SignalProcess(ctx context.Context, sandboxID, procID, signal string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	procID = strings.TrimSpace(procID)
	signal = strings.TrimSpace(signal)
	if sandboxID == "" || procID == "" || signal == "" {
		return &Error{Code: "bad_request", Message: "sandboxID, procID, and signal are required"}
	}
	return c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/processes/"+url.PathEscape(procID)+"/signal", nil, map[string]string{"signal": signal}, nil)
}

// KillProcess kills a managed background process.
func (c *SandboxClient) KillProcess(ctx context.Context, sandboxID, procID string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	procID = strings.TrimSpace(procID)
	if sandboxID == "" || procID == "" {
		return &Error{Code: "bad_request", Message: "sandboxID and procID are required"}
	}
	return c.doJSON(ctx, http.MethodDelete, "/"+url.PathEscape(sandboxID)+"/processes/"+url.PathEscape(procID), nil, nil, nil)
}

// CreateCodeContext creates a stateful code-interpreter context inside a running sandbox.
func (c *SandboxClient) CreateCodeContext(ctx context.Context, sandboxID, language, cwd string) (*SandboxCodeContext, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	body := map[string]string{}
	if language != "" {
		body["language"] = language
	}
	if cwd != "" {
		body["cwd"] = cwd
	}
	var out SandboxCodeContext
	if err := c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/code/contexts", nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListCodeContexts lists active stateful code contexts in a sandbox.
func (c *SandboxClient) ListCodeContexts(ctx context.Context, sandboxID string) ([]SandboxCodeContext, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "/"+url.PathEscape(sandboxID)+"/code/contexts", nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[SandboxCodeContext](data, "items")
}

// DeleteCodeContext removes a code-interpreter context.
func (c *SandboxClient) DeleteCodeContext(ctx context.Context, sandboxID, contextID string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	contextID = strings.TrimSpace(contextID)
	if sandboxID == "" || contextID == "" {
		return &Error{Code: "bad_request", Message: "sandboxID and contextID are required"}
	}
	return c.doJSON(ctx, http.MethodDelete, "/"+url.PathEscape(sandboxID)+"/code/contexts/"+url.PathEscape(contextID), nil, nil, nil)
}

// RestartCodeContext resets a code-interpreter context's in-memory state.
func (c *SandboxClient) RestartCodeContext(ctx context.Context, sandboxID, contextID string) (*SandboxCodeContext, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	contextID = strings.TrimSpace(contextID)
	if sandboxID == "" || contextID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID and contextID are required"}
	}
	var out SandboxCodeContext
	if err := c.doJSON(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/code/contexts/"+url.PathEscape(contextID)+"/restart", nil, struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RunCode executes code inside a stateful interpreter context and returns stdout/stderr/rich MIME outputs.
func (c *SandboxClient) RunCode(ctx context.Context, sandboxID string, opts SandboxCodeRunOptions) (*SandboxCodeRunResult, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if opts.Code == "" {
		return nil, &Error{Code: "bad_request", Message: "code is required"}
	}
	var out SandboxCodeRunResult
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, "/"+url.PathEscape(sandboxID)+"/code/run", nil, opts, &out, c.execTimeout(opts.TimeoutMS)); err != nil {
		return nil, err
	}
	return &out, nil
}

// UploadFileStream streams raw bytes to /files/stream (via Panel fallback; use SandboxDataClient for direct >4 MiB / tar.gz sync).
func (c *SandboxClient) UploadFileStream(ctx context.Context, sandboxID, filePath string, src io.Reader, mode string) (*SandboxFileWriteResult, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if c.baseURL == "" || c.orgID == "" || c.token == "" {
		return nil, &Error{Code: "missing_env", Message: "baseURL, orgID, and token are required"}
	}
	ctx, moved, done := c.transferContext(ctx)
	defer done()
	return uploadStreamTo(ctx, c.hc, c.sandboxBasePrefix()+"/"+url.PathEscape(sandboxID), c.token, filePath, src, mode, false, moved)
}

// transferContext gives a transfer without a deadline a context that ends when nothing moved for
// the default timeout. That timeout cannot be for the whole transfer: how long one takes depends
// on the size of the file. The transfer calls moved as bytes go by, and done at the end.
func (c *SandboxClient) transferContext(ctx context.Context) (_ context.Context, moved, done func()) {
	if _, ok := ctx.Deadline(); ok || c.timeout <= 0 {
		return ctx, nil, func() {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	var mu sync.Mutex
	stopped := false
	timer := time.AfterFunc(c.timeout, func() {
		mu.Lock()
		stopped = true
		mu.Unlock()
		cancel(context.DeadlineExceeded)
	})
	moved = func() {
		mu.Lock()
		if !stopped {
			timer.Reset(c.timeout)
		}
		mu.Unlock()
	}
	done = func() {
		mu.Lock()
		stopped = true
		timer.Stop()
		mu.Unlock()
		cancel(nil)
	}
	return ctx, moved, done
}

// movingBody calls moved for every read that returns something.
type movingBody struct {
	io.ReadCloser
	moved func()
}

func (b movingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.moved()
	}
	return n, err
}

// transferError is err, or the timeout that ended the transfer.
func transferError(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return &Error{Code: "timeout", Message: "request timed out", Err: err}
	}
	return &Error{Code: "network", Message: err.Error(), Err: err}
}

// DownloadFileStream streams raw bytes from /files/stream into dst.
func (c *SandboxClient) DownloadFileStream(ctx context.Context, sandboxID, filePath string, dst io.Writer) (int64, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return 0, &Error{Code: "bad_request", Message: "sandboxID is required"}
	}
	if c.baseURL == "" || c.orgID == "" || c.token == "" {
		return 0, &Error{Code: "missing_env", Message: "baseURL, orgID, and token are required"}
	}
	ctx, moved, done := c.transferContext(ctx)
	defer done()
	return downloadStreamFrom(ctx, c.hc, c.sandboxBasePrefix()+"/"+url.PathEscape(sandboxID), c.token, filePath, false, dst, moved)
}

// QueryUsage queries aggregated metering buckets from the immutable sandbox usage ledger.
func (c *SandboxClient) QueryUsage(ctx context.Context, q SandboxUsageQuery) ([]SandboxUsageBucket, error) {
	vals := usageQueryValues(q)
	data, _, err := c.doRaw(ctx, http.MethodGet, "/usage", vals, nil)
	if err != nil {
		return nil, err
	}
	return decodeSandboxList[SandboxUsageBucket](data, "items")
}

// ExportUsage downloads raw sandbox usage slices as CSV or NDJSON.
func (c *SandboxClient) ExportUsage(ctx context.Context, format string, q SandboxUsageQuery) ([]byte, error) {
	vals := usageQueryValues(q)
	if format != "" {
		vals.Set("format", format)
	}
	data, _, err := c.doRaw(ctx, http.MethodGet, "/usage/export", vals, nil)
	return data, err
}

func usageQueryValues(q SandboxUsageQuery) url.Values {
	vals := url.Values{}
	if q.Granularity != "" {
		vals.Set("granularity", q.Granularity)
	}
	if q.GroupBy != "" {
		vals.Set("group_by", q.GroupBy)
	}
	if q.From != "" {
		vals.Set("from", q.From)
	}
	if q.To != "" {
		vals.Set("to", q.To)
	}
	if q.ProjectID != "" {
		vals.Set("project_id", q.ProjectID)
	}
	if q.ExternalUserID != "" {
		vals.Set("external_user_id", q.ExternalUserID)
	}
	if q.Template != "" {
		vals.Set("template", q.Template)
	}
	if q.Limit > 0 {
		vals.Set("limit", strconv.Itoa(q.Limit))
	}
	return vals
}

// SandboxDataClient talks directly to a worker node's sandbox data-plane URL (data_url) using a
// single-sandbox scoped token (bst_v1.*), automatically falling back to the panel's fallback_url
// when direct data_url is empty.
type SandboxDataClient struct {
	baseURL string
	token   string
	hc      *http.Client
}

// NewSandboxDataClient creates a data-plane client from an IssueToken result (or direct URL + bst_v1 token).
func NewSandboxDataClient(panelBaseURL string, issued *SandboxTokenIssueResult, hc *http.Client) *SandboxDataClient {
	if hc == nil {
		hc = &http.Client{}
	}
	base := ""
	tok := ""
	if issued != nil {
		tok = strings.TrimSpace(issued.Token)
		if strings.TrimSpace(issued.DataURL) != "" {
			base = strings.TrimRight(strings.TrimSpace(issued.DataURL), "/")
		} else if strings.TrimSpace(issued.FallbackURL) != "" {
			p := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(panelBaseURL), "/"), "/api/v1")
			if strings.HasPrefix(issued.FallbackURL, "http://") || strings.HasPrefix(issued.FallbackURL, "https://") {
				base = strings.TrimRight(issued.FallbackURL, "/")
			} else {
				base = p + strings.TrimRight(issued.FallbackURL, "/")
			}
		}
	}
	return &SandboxDataClient{baseURL: base, token: tok, hc: hc}
}

// BaseURL returns the resolved direct or fallback sandbox URL.
func (d *SandboxDataClient) BaseURL() string { return d.baseURL }

// UploadFileStream streams a single binary file or tar.gz directory archive directly to the worker.
func (d *SandboxDataClient) UploadFileStream(ctx context.Context, filePath string, src io.Reader, mode string, archiveTarGz bool) (*SandboxFileWriteResult, error) {
	return uploadStreamTo(ctx, d.hc, d.baseURL, d.token, filePath, src, mode, archiveTarGz, nil)
}

// DownloadFileStream streams a single binary file or tar.gz directory archive directly from the worker.
func (d *SandboxDataClient) DownloadFileStream(ctx context.Context, filePath string, archiveTarGz bool, dst io.Writer) (int64, error) {
	return downloadStreamFrom(ctx, d.hc, d.baseURL, d.token, filePath, archiveTarGz, dst, nil)
}

// WatchFiles subscribes to the direct worker SSE file watcher (/files/watch) until ctx ends or onEvent returns false.
func (d *SandboxDataClient) WatchFiles(ctx context.Context, dirPath string, debounceMS int, onEvent func(SandboxWatchEvent) bool) error {
	if d.baseURL == "" || d.token == "" {
		return &Error{Code: "missing_env", Message: "data client baseURL and token are required"}
	}
	if onEvent == nil {
		return &Error{Code: "bad_request", Message: "onEvent callback is required"}
	}
	q := url.Values{}
	if dirPath != "" {
		q.Set("path", dirPath)
	}
	if debounceMS > 0 {
		q.Set("debounce_ms", strconv.Itoa(debounceMS))
	}
	endpoint := d.baseURL + "/files/watch"
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return &Error{Code: "bad_request", Message: err.Error(), Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("Accept", "text/event-stream")
	res, err := d.hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Code: "timeout", Message: "watch stream timed out", Err: err}
		}
		return &Error{Code: "network", Message: err.Error(), Err: err}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return responseError(res.StatusCode, b, res.Header)
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 4096), 256<<10)
	var eventName string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			if eventName == "error" {
				var e struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}
				if err := json.Unmarshal([]byte(payload), &e); err == nil && (e.Code != "" || e.Message != "") {
					code := e.Code
					if code == "" {
						code = "unavailable"
					}
					msg := e.Message
					if msg == "" {
						msg = payload
					}
					return &Error{Code: code, Message: msg}
				}
				return &Error{Code: "unavailable", Message: payload}
			}
			if eventName == "change" || eventName == "" {
				var ev SandboxWatchEvent
				if err := json.Unmarshal([]byte(payload), &ev); err == nil && ev.Path != "" {
					if !onEvent(ev) {
						return nil
					}
				}
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}

func uploadStreamTo(ctx context.Context, hc *http.Client, baseURL, token, filePath string, src io.Reader, mode string, archiveTarGz bool, moved func()) (*SandboxFileWriteResult, error) {
	if baseURL == "" || token == "" {
		return nil, &Error{Code: "missing_env", Message: "baseURL and token are required"}
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil, &Error{Code: "bad_request", Message: "filePath is required"}
	}
	q := url.Values{}
	q.Set("path", filePath)
	if mode != "" {
		q.Set("mode", mode)
	}
	if archiveTarGz {
		q.Set("format", "tar.gz")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, baseURL+"/files/stream?"+q.Encode(), src)
	if err != nil {
		return nil, &Error{Code: "bad_request", Message: err.Error(), Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if archiveTarGz {
		req.Header.Set("Content-Type", "application/gzip")
	} else {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if moved != nil && req.Body != nil && req.Body != http.NoBody {
		req.Body = movingBody{req.Body, moved} // after NewRequest, which reads the length off src
		if origGetBody := req.GetBody; origGetBody != nil {
			req.GetBody = func() (io.ReadCloser, error) {
				b, gerr := origGetBody()
				if gerr != nil || b == nil || b == http.NoBody {
					return b, gerr
				}
				return movingBody{b, moved}, nil
			}
		}
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, transferError(ctx, err)
	}
	defer res.Body.Close()
	respBody := res.Body
	if moved != nil {
		respBody = movingBody{respBody, moved}
	}
	data, err := io.ReadAll(io.LimitReader(respBody, 1<<20))
	if err != nil {
		return nil, transferError(ctx, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, responseError(res.StatusCode, data, res.Header)
	}
	var out SandboxFileWriteResult
	_ = json.Unmarshal(data, &out)
	if out.Path == "" {
		out.Path = filePath
	}
	return &out, nil
}

func downloadStreamFrom(ctx context.Context, hc *http.Client, baseURL, token, filePath string, archiveTarGz bool, dst io.Writer, moved func()) (int64, error) {
	if baseURL == "" || token == "" {
		return 0, &Error{Code: "missing_env", Message: "baseURL and token are required"}
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return 0, &Error{Code: "bad_request", Message: "filePath is required"}
	}
	q := url.Values{}
	q.Set("path", filePath)
	if archiveTarGz {
		q.Set("format", "tar.gz")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/files/stream?"+q.Encode(), nil)
	if err != nil {
		return 0, &Error{Code: "bad_request", Message: err.Error(), Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := hc.Do(req)
	if err != nil {
		return 0, transferError(ctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return 0, responseError(res.StatusCode, b, res.Header)
	}
	body := res.Body
	if moved != nil {
		body = movingBody{body, moved}
	}
	n, err := io.Copy(dst, body)
	if err != nil && ctx.Err() != nil {
		err = transferError(ctx, err)
	}
	return n, err
}
