package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	posixpath "path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/demo"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/store"
)

// SandboxesManager is what the API needs from internal/panel/sandboxes (*sandboxes.Manager satisfies it).
type SandboxesManager interface {
	Templates() []core.SandboxTemplate
	ListCustomTemplates(ctx context.Context, orgID string) ([]core.CustomSandboxTemplate, error)
	GetCustomTemplate(ctx context.Context, orgID, id string) (*core.CustomSandboxTemplate, error)
	CreateCustomTemplate(ctx context.Context, orgID, actorUserID string, in sandboxes.CustomTemplateInput) (*core.CustomSandboxTemplate, error)
	UpdateCustomTemplate(ctx context.Context, orgID, actorUserID, id string, patch sandboxes.CustomTemplateUpdate) (*core.CustomSandboxTemplate, error)
	DeleteCustomTemplate(ctx context.Context, orgID, actorUserID, id string) error
	PlatformSettings(ctx context.Context) (core.SandboxPlatformSettings, error)
	UpdatePlatformSettings(ctx context.Context, settings core.SandboxPlatformSettings) error
	Create(ctx context.Context, orgID, actorUserID string, in sandboxes.CreateInput) (*core.Sandbox, error)
	List(ctx context.Context, orgID, status, nodeID string, limit int) ([]core.Sandbox, error)
	ListFiltered(ctx context.Context, orgID string, f store.SandboxFilter) ([]core.Sandbox, error)
	Get(ctx context.Context, orgID, sandboxID string) (*core.Sandbox, error)
	AttachStartupStatus(ctx context.Context, sbx *core.Sandbox)
	UpdateImage(ctx context.Context, orgID, actorUserID, sandboxID string, in sandboxes.UpdateInput) (*core.Sandbox, error)
	Stats(ctx context.Context, orgID, sandboxID string) (*core.SandboxStats, error)
	IssueToken(ctx context.Context, orgID, actorUserID, sandboxID string, in sandboxes.IssueTokenInput) (*core.SandboxTokenIssueResult, error)
	RevokeTokens(ctx context.Context, orgID, actorUserID, sandboxID, jti string, revokeAll bool) (int, error)
	OpenExecStream(ctx context.Context, orgID, sandboxID string, req core.SandboxExecRequest) (core.SandboxExecStream, error)
	Exec(ctx context.Context, orgID, sandboxID string, req core.SandboxExecRequest) (*sandboxes.ExecResult, error)
	ReadFile(ctx context.Context, orgID, sandboxID, filePath string) (*core.SandboxFileResult, error)
	WriteFile(ctx context.Context, orgID, sandboxID, filePath string, data []byte, mode int) (*core.SandboxFileResult, error)
	ListFiles(ctx context.Context, orgID, sandboxID, dirPath string, depth int) (*core.SandboxFileResult, error)
	DeleteFile(ctx context.Context, orgID, sandboxID, filePath string) error
	ExtendTimeout(ctx context.Context, orgID, sandboxID string, idleTimeoutSec int) (*core.Sandbox, error)
	Kill(ctx context.Context, orgID, sandboxID, reason string) (*core.Sandbox, error)
	Stop(ctx context.Context, orgID, actorUserID, sandboxID string) (*core.Sandbox, error)
	Start(ctx context.Context, orgID, actorUserID, sandboxID string) (*core.Sandbox, error)
	Pause(ctx context.Context, orgID, actorUserID, sandboxID string, in sandboxes.PauseInput) (*core.Sandbox, error)
	Resume(ctx context.Context, orgID, actorUserID, sandboxID string, in sandboxes.ResumeInput) (*sandboxes.ResumeResult, error)
	Revert(ctx context.Context, orgID, actorUserID, sandboxID, snapshotID string) (*core.Sandbox, error)
	Fork(ctx context.Context, orgID, actorUserID, sourceSandboxID string, in sandboxes.ForkInput) (*core.Sandbox, error)
	Delete(ctx context.Context, orgID, sandboxID string) error
	ExposePort(ctx context.Context, orgID, sandboxID string, containerPort int, protected bool) (*sandboxes.ExposePortResult, error)
	UnexposePort(ctx context.Context, orgID, sandboxID string, containerPort int) error
	CreateSnapshot(ctx context.Context, orgID, actorUserID, sandboxID, name string) (*core.SandboxSnapshot, error)
	ListSnapshots(ctx context.Context, orgID string) ([]core.SandboxSnapshot, error)
	DeleteSnapshot(ctx context.Context, orgID, snapID string) error
	StartProcess(ctx context.Context, orgID, sandboxID string, in sandboxes.ProcessStartInput) (*core.SandboxProcess, error)
	ListProcesses(ctx context.Context, orgID, sandboxID string) ([]core.SandboxProcess, error)
	GetProcess(ctx context.Context, orgID, sandboxID, procID string) (*core.SandboxProcess, error)
	ProcessLogs(ctx context.Context, orgID, sandboxID, procID string, tailBytes int) ([]byte, error)
	SendProcessInput(ctx context.Context, orgID, sandboxID, procID string, data []byte) error
	SignalProcess(ctx context.Context, orgID, sandboxID, procID, signal string) error
	KillProcess(ctx context.Context, orgID, sandboxID, procID string) error
	CreateCodeContext(ctx context.Context, orgID, sandboxID string, in sandboxes.CodeContextInput) (*core.SandboxCodeContext, error)
	ListCodeContexts(ctx context.Context, orgID, sandboxID string) ([]core.SandboxCodeContext, error)
	DeleteCodeContext(ctx context.Context, orgID, sandboxID, ctxID string) error
	RestartCodeContext(ctx context.Context, orgID, sandboxID, ctxID string) (*core.SandboxCodeContext, error)
	RunCode(ctx context.Context, orgID, sandboxID string, in sandboxes.CodeRunInput) (*core.SandboxCodeRunResult, error)
	QueryUsage(ctx context.Context, orgID string, q store.SandboxUsageQuery) ([]core.SandboxUsageBucket, error)
	ListUsageSlices(ctx context.Context, orgID string, q store.SandboxUsageQuery) ([]core.SandboxUsageSlice, error)
}

var _ SandboxesManager = (*sandboxes.Manager)(nil)

const (
	sandboxCreatesPerMinute   = 20
	sandboxExecsPerMinute     = 120
	sandboxFilesPerMinute     = 120
	sandboxTokenOpsPerMinute  = 60
	sandboxExecBodyLimit      = 2 << 20 // fits up to 1 MiB base64 stdin + JSON overhead
	sandboxWriteFileBodyLimit = 6 << 20 // fits up to 4 MiB base64 file + JSON overhead
	sandboxExecSubprotocol    = "berth-sandbox.v1"
	sandboxExecWSReadLimit    = 2 << 20

	sandboxWSPerUser       = 8
	sandboxWSPerOrg        = 32
	sandboxWSPerNode       = 64
	sandboxWSCheckInterval = 5 * time.Second
	sandboxWSPingInterval  = 30 * time.Second
	sandboxWSIdleTimeout   = 5 * time.Minute
)

// sandboxWSConfig holds WebSocket exec timings (tests may shorten them while running).
type sandboxWSConfig struct {
	check time.Duration // session/grant/membership revocation re-check interval
	ping  time.Duration // keepalive ping interval
	idle  time.Duration // inactivity disconnect timeout
}

// sandboxWSCounter enforces concurrent WebSocket exec caps per user, org, and node.
type sandboxWSCounter struct {
	mu      sync.Mutex
	perUser int
	perOrg  int
	perNode int
	byUser  map[string]int
	byOrg   map[string]int
	byNode  map[string]int
}

func (c *sandboxWSCounter) limits() (perUser, perOrg, perNode int) {
	perUser, perOrg, perNode = c.perUser, c.perOrg, c.perNode
	if perUser <= 0 {
		perUser = sandboxWSPerUser
	}
	if perOrg <= 0 {
		perOrg = sandboxWSPerOrg
	}
	if perNode <= 0 {
		perNode = sandboxWSPerNode
	}
	return perUser, perOrg, perNode
}

func (c *sandboxWSCounter) acquire(org, user, node string) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byUser == nil {
		c.byUser, c.byOrg, c.byNode = map[string]int{}, map[string]int{}, map[string]int{}
	}
	perUser, perOrg, perNode := c.limits()
	switch {
	case c.byUser[user] >= perUser:
		return false, fmt.Sprintf("too many open sandbox exec connections (%d per user)", perUser)
	case c.byOrg[org] >= perOrg:
		return false, fmt.Sprintf("too many open sandbox exec connections (%d per organization)", perOrg)
	case node != "" && c.byNode[node] >= perNode:
		return false, fmt.Sprintf("too many open sandbox exec connections on this node (%d per node)", perNode)
	}
	c.byUser[user]++
	c.byOrg[org]++
	if node != "" {
		c.byNode[node]++
	}
	return true, ""
}

func (c *sandboxWSCounter) release(org, user, node string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dec := func(m map[string]int, k string) {
		if k == "" {
			return
		}
		if m[k]--; m[k] <= 0 {
			delete(m, k)
		}
	}
	dec(c.byUser, user)
	dec(c.byOrg, org)
	dec(c.byNode, node)
}

func (s *server) sandboxRoutes(r chi.Router, orgWide, orgEng, projEng func(http.Handler) http.Handler) {
	r.Get("/sandboxes/templates", s.listSandboxTemplates)
	r.With(orgEng).Post("/sandboxes/templates", s.createSandboxTemplate)
	r.With(orgWide).Get("/sandboxes/templates/{template}", s.getSandboxTemplate)
	r.With(orgEng).Patch("/sandboxes/templates/{template}", s.updateSandboxTemplate)
	r.With(orgEng).Delete("/sandboxes/templates/{template}", s.deleteSandboxTemplate)
	r.With(orgWide).Get("/sandboxes/snapshots", s.listSandboxSnapshots)
	r.With(orgEng).Delete("/sandboxes/snapshots/{snapshot}", s.deleteSandboxSnapshot)
	r.With(orgWide).Get("/sandboxes/usage", s.querySandboxUsage)
	r.With(orgWide).Get("/sandboxes/usage/export", s.exportSandboxUsage)
	r.With(orgWide).Get("/sandboxes", s.listSandboxes)
	r.With(orgEng).Post("/sandboxes", s.createSandbox)
	r.With(orgWide).Get("/sandboxes/{sandbox}", s.getSandbox)
	r.With(orgWide).Get("/sandboxes/{sandbox}/stats", s.getSandboxStats)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/publish-static", s.publishSandboxStatic)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/publish-static", s.publishSandboxStatic)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/exec", s.execSandbox)
	r.With(orgEng, s.requireSandboxEdit).Get("/sandboxes/{sandbox}/exec/ws", s.execSandboxWS)
	r.With(orgEng, s.requireSandboxEdit).Get("/sandboxes/{sandbox}/terminal", s.sandboxTerminal)
	r.With(orgEng, s.requireSandboxEdit).Get("/sandboxes/{sandbox}/files", s.getSandboxFiles)
	r.With(orgEng, s.requireSandboxEdit).Put("/sandboxes/{sandbox}/files", s.putSandboxFile)
	r.With(orgEng, s.requireSandboxEdit).Delete("/sandboxes/{sandbox}/files", s.deleteSandboxFile)
	r.With(orgEng, s.requireSandboxEdit).Get("/sandboxes/{sandbox}/files/stream", s.getSandboxFileStream)
	r.With(orgEng, s.requireSandboxEdit).Put("/sandboxes/{sandbox}/files/stream", s.putSandboxFileStream)
	r.With(orgEng, s.requireSandboxEdit).Patch("/sandboxes/{sandbox}", s.patchSandbox)
	r.With(orgEng, s.requireSandboxEdit).Patch("/sandboxes/{sandbox}/timeout", s.patchSandboxTimeout)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/stop", s.stopSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/start", s.startSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/pause", s.pauseSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/resume", s.resumeSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/revert", s.revertSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/fork", s.forkSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/kill", s.killSandbox)
	r.With(orgEng, s.requireSandboxEdit).Delete("/sandboxes/{sandbox}", s.deleteSandbox)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/ports", s.exposeSandboxPort)
	r.With(orgEng, s.requireSandboxEdit).Delete("/sandboxes/{sandbox}/ports/{port}", s.unexposeSandboxPort)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/snapshots", s.createSandboxSnapshot)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/tokens", s.issueSandboxToken)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/tokens/revoke", s.revokeSandboxTokens)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/processes", s.startSandboxProcess)
	r.With(orgWide).Get("/sandboxes/{sandbox}/processes", s.listSandboxProcesses)
	r.With(orgWide).Get("/sandboxes/{sandbox}/processes/{proc}", s.getSandboxProcess)
	r.With(orgWide).Get("/sandboxes/{sandbox}/processes/{proc}/logs", s.getSandboxProcessLogs)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/processes/{proc}/input", s.sendSandboxProcessInput)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/processes/{proc}/signal", s.signalSandboxProcess)
	r.With(orgEng, s.requireSandboxEdit).Delete("/sandboxes/{sandbox}/processes/{proc}", s.killSandboxProcess)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/code/contexts", s.createSandboxCodeContext)
	r.With(orgWide).Get("/sandboxes/{sandbox}/code/contexts", s.listSandboxCodeContexts)
	r.With(orgEng, s.requireSandboxEdit).Delete("/sandboxes/{sandbox}/code/contexts/{context}", s.deleteSandboxCodeContext)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/code/contexts/{context}/restart", s.restartSandboxCodeContext)
	r.With(orgEng, s.requireSandboxEdit).Post("/sandboxes/{sandbox}/code/run", s.runSandboxCode)

	// Project-scoped sandbox routes: accessible to project-scoped machine tokens and
	// selected_projects members with strict project isolation (cross-project sandbox ID = 404).
	// Role guards (projEng) run before requireProjectSandbox so viewers receive 403 on write routes.
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/templates", s.listSandboxTemplates)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/usage", s.querySandboxUsage)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/usage/export", s.exportSandboxUsage)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes", s.listSandboxes)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes", s.createSandbox)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}", s.getSandbox)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/stats", s.getSandboxStats)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/exec", s.execSandbox)
	r.With(projEng, s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/exec/ws", s.execSandboxWS)
	r.With(projEng, s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/terminal", s.sandboxTerminal)
	r.With(projEng, s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/files", s.getSandboxFiles)
	r.With(projEng, s.requireProjectSandbox).Put("/projects/{project}/sandboxes/{sandbox}/files", s.putSandboxFile)
	r.With(projEng, s.requireProjectSandbox).Delete("/projects/{project}/sandboxes/{sandbox}/files", s.deleteSandboxFile)
	r.With(projEng, s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/files/stream", s.getSandboxFileStream)
	r.With(projEng, s.requireProjectSandbox).Put("/projects/{project}/sandboxes/{sandbox}/files/stream", s.putSandboxFileStream)
	r.With(projEng, s.requireProjectSandbox).Patch("/projects/{project}/sandboxes/{sandbox}", s.patchSandbox)
	r.With(projEng, s.requireProjectSandbox).Patch("/projects/{project}/sandboxes/{sandbox}/timeout", s.patchSandboxTimeout)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/stop", s.stopSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/start", s.startSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/pause", s.pauseSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/resume", s.resumeSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/revert", s.revertSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/fork", s.forkSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/kill", s.killSandbox)
	r.With(projEng, s.requireProjectSandbox).Delete("/projects/{project}/sandboxes/{sandbox}", s.deleteSandbox)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/tokens", s.issueSandboxToken)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/tokens/revoke", s.revokeSandboxTokens)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/processes", s.startSandboxProcess)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/processes", s.listSandboxProcesses)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/processes/{proc}", s.getSandboxProcess)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/processes/{proc}/logs", s.getSandboxProcessLogs)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/processes/{proc}/input", s.sendSandboxProcessInput)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/processes/{proc}/signal", s.signalSandboxProcess)
	r.With(projEng, s.requireProjectSandbox).Delete("/projects/{project}/sandboxes/{sandbox}/processes/{proc}", s.killSandboxProcess)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/code/contexts", s.createSandboxCodeContext)
	r.With(s.requireProjectSandbox).Get("/projects/{project}/sandboxes/{sandbox}/code/contexts", s.listSandboxCodeContexts)
	r.With(projEng, s.requireProjectSandbox).Delete("/projects/{project}/sandboxes/{sandbox}/code/contexts/{context}", s.deleteSandboxCodeContext)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/code/contexts/{context}/restart", s.restartSandboxCodeContext)
	r.With(projEng, s.requireProjectSandbox).Post("/projects/{project}/sandboxes/{sandbox}/code/run", s.runSandboxCode)
}

// requireSandboxEdit enforces per-project edit permissions (including demo_protected showcase
// projects) when an org-level /sandboxes/{sandbox}/... route targets a project-bound sandbox.
func (s *server) requireSandboxEdit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.d.Sandboxes != nil {
			if sbxID := chi.URLParam(r, "sandbox"); sbxID != "" {
				if sbx, err := s.d.Sandboxes.Get(r.Context(), membership(r).OrgID, sbxID); err == nil && sbx.ProjectID != "" {
					if !core.CanEditArchitecture(s.effectiveRole(r, sbx.ProjectID)) {
						s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requireProjectSandbox ensures {project} is accessible in this org and, when {sandbox} is
// present in the route, that the sandbox belongs to {project} (else 404).
func (s *server) requireProjectSandbox(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		projID := chi.URLParam(r, "project")
		if projID == "" {
			s.writeError(w, r, notFound("project"))
			return
		}
		if _, err := s.org(r).Project(ctx, projID); err != nil {
			s.writeError(w, r, err)
			return
		}
		if sbxID := chi.URLParam(r, "sandbox"); sbxID != "" {
			if s.d.Sandboxes == nil {
				s.writeError(w, r, unavailable("sandboxes"))
				return
			}
			sbx, err := s.d.Sandboxes.Get(ctx, membership(r).OrgID, sbxID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if sbx.ProjectID != projID {
				s.writeError(w, r, notFound("sandbox"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) sandboxCtx(r *http.Request) context.Context {
	ctx := r.Context()
	if u := s.user(r); u != nil {
		ctx = sandboxes.WithActor(ctx, u.ID)
	}
	if routeProj := strings.TrimSpace(chi.URLParam(r, "project")); routeProj != "" || s.isProjectScoped(r) {
		ctx = sandboxes.WithProjectScope(ctx, routeProj)
	}
	return ctx
}

func normalizeSandbox(sbx *core.Sandbox) *core.Sandbox {
	if sbx == nil {
		return nil
	}
	out := *sbx
	out.EnvCiphertext = nil
	out.EnvNonce = nil
	out.EgressSecretsCiphertext = nil
	out.EgressSecretsNonce = nil
	out.StartupEnvCiphertext = nil
	out.StartupEnvNonce = nil
	if out.EnvMeta == nil {
		out.EnvMeta = []core.SandboxEnvMeta{}
	}
	return &out
}

// ---- Platform sandbox settings (platform admin only) ----

func (s *server) getSandboxPlatformSettings(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	settings, err := s.d.Sandboxes.PlatformSettings(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *server) putSandboxPlatformSettings(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req core.SandboxPlatformSettings
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx := s.sandboxCtx(r)
	if err := s.d.Sandboxes.UpdatePlatformSettings(ctx, req); err != nil {
		s.writeError(w, r, err)
		return
	}
	updated, err := s.d.Sandboxes.PlatformSettings(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.sandboxes.update", map[string]any{
		"allow_standard_runtime": updated.AllowStandardRuntime,
		"prepull_templates":      updated.PrepullTemplates,
		"warm_pool":              updated.WarmPool,
	})
	writeJSON(w, http.StatusOK, updated)
}

// ---- Templates ----

type sandboxDefaults struct {
	CPUMilli              int  `json:"cpu_milli"`
	MinCPUMilli           int  `json:"min_cpu_milli"`
	MaxCPUMilli           int  `json:"max_cpu_milli"`
	MemoryMB              int  `json:"memory_mb"`
	MinMemoryMB           int  `json:"min_memory_mb"`
	MaxMemoryMB           int  `json:"max_memory_mb"`
	DiskMB                int  `json:"disk_mb"`
	MinDiskMB             int  `json:"min_disk_mb"`
	MaxDiskMB             int  `json:"max_disk_mb"`
	PidsLimit             int  `json:"pids_limit"`
	MinPidsLimit          int  `json:"min_pids_limit"`
	MaxPidsLimit          int  `json:"max_pids_limit"`
	IdleTimeoutSeconds    int  `json:"idle_timeout_seconds"`
	MinIdleTimeoutSeconds int  `json:"min_idle_timeout_seconds"`
	MaxIdleTimeoutSeconds int  `json:"max_idle_timeout_seconds"`
	HardLifetimeSeconds   int  `json:"hard_lifetime_seconds"`
	ExecTimeoutMS         int  `json:"exec_timeout_ms"`
	MinExecTimeoutMS      int  `json:"min_exec_timeout_ms"`
	MaxExecTimeoutMS      int  `json:"max_exec_timeout_ms"`
	MaxFileBytes          int  `json:"max_file_bytes"`
	MaxPreviewPorts       int  `json:"max_preview_ports"`
	AllowStandardRuntime  bool `json:"allow_standard_runtime"`
}

func normalizeCustomSandboxTemplate(tpl *core.CustomSandboxTemplate) *core.CustomSandboxTemplate {
	if tpl == nil {
		return nil
	}
	out := *tpl
	out.EnvCiphertext = nil
	out.EnvNonce = nil
	if out.EnvMeta == nil {
		out.EnvMeta = []core.SandboxEnvMeta{}
	}
	return &out
}

func (s *server) listSandboxTemplates(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	tpls := s.d.Sandboxes.Templates()
	if tpls == nil {
		tpls = []core.SandboxTemplate{}
	}
	custom := []core.CustomSandboxTemplate{}
	if !s.isProjectScoped(r) {
		list, err := s.d.Sandboxes.ListCustomTemplates(r.Context(), membership(r).OrgID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		custom = make([]core.CustomSandboxTemplate, len(list))
		for i := range list {
			custom[i] = *normalizeCustomSandboxTemplate(&list[i])
		}
	}
	allowStandard := false
	if ps, err := s.d.Sandboxes.PlatformSettings(r.Context()); err == nil {
		allowStandard = ps.AllowStandardRuntime
	}
	defs := sandboxDefaults{
		CPUMilli:              core.DefaultSandboxCPUMilli,
		MinCPUMilli:           core.MinSandboxCPUMilli,
		MaxCPUMilli:           core.MaxSandboxCPUMilliLimit,
		MemoryMB:              core.DefaultSandboxMemoryMB,
		MinMemoryMB:           core.MinSandboxMemoryMB,
		MaxMemoryMB:           core.MaxSandboxMemoryMBLimit,
		DiskMB:                core.DefaultSandboxDiskMB,
		MinDiskMB:             core.MinSandboxDiskMB,
		MaxDiskMB:             core.MaxSandboxDiskMBLimit,
		PidsLimit:             core.DefaultSandboxPids,
		MinPidsLimit:          core.MinSandboxPids,
		MaxPidsLimit:          core.MaxSandboxPids,
		IdleTimeoutSeconds:    core.DefaultSandboxIdleTimeoutSeconds,
		MinIdleTimeoutSeconds: core.MinSandboxIdleTimeoutSeconds,
		MaxIdleTimeoutSeconds: core.MaxSandboxIdleTimeoutSeconds,
		HardLifetimeSeconds:   int(core.MaxSandboxHardLifetime / time.Second),
		ExecTimeoutMS:         core.DefaultSandboxExecTimeoutMS,
		MinExecTimeoutMS:      core.MinSandboxExecTimeoutMS,
		MaxExecTimeoutMS:      core.MaxSandboxExecTimeoutMS,
		MaxFileBytes:          core.MaxSandboxFileBytes,
		MaxPreviewPorts:       core.MaxSandboxPreviewPorts,
		AllowStandardRuntime:  allowStandard,
	}
	if s.demoSandboxRestricted(r) {
		defs.MaxCPUMilli = min(defs.MaxCPUMilli, demo.MaxSandboxCPUMilli)
		defs.MaxMemoryMB = min(defs.MaxMemoryMB, demo.MaxSandboxMemoryMB)
		defs.MaxDiskMB = min(defs.MaxDiskMB, demo.MaxSandboxDiskMB)
		defs.MaxPidsLimit = min(defs.MaxPidsLimit, demo.MaxSandboxPids)
		defs.MaxIdleTimeoutSeconds = min(defs.MaxIdleTimeoutSeconds, int(demo.MaxSandboxTTL.Seconds()))
		defs.AllowStandardRuntime = false
	}
	writeJSON(w, http.StatusOK, struct {
		Items           []core.SandboxTemplate       `json:"items"`
		CustomTemplates []core.CustomSandboxTemplate `json:"custom_templates"`
		Next            string                       `json:"next"`
		Defaults        sandboxDefaults              `json:"defaults"`
	}{
		Items:           tpls,
		CustomTemplates: custom,
		Defaults:        defs,
	})
}

func (s *server) createSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var in sandboxes.CustomTemplateInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	m := membership(r)
	if strings.TrimSpace(in.RegistryCredentialID) != "" && !core.CanManageOrg(m.Role) {
		s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change image pull credentials", Field: "registry_credential_id"})
		return
	}
	tpl, err := s.d.Sandboxes.CreateCustomTemplate(s.sandboxCtx(r), m.OrgID, s.user(r).ID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, normalizeCustomSandboxTemplate(tpl))
}

func (s *server) getSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	tpl, err := s.d.Sandboxes.GetCustomTemplate(r.Context(), membership(r).OrgID, chi.URLParam(r, "template"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeCustomSandboxTemplate(tpl))
}

func (s *server) updateSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	m := membership(r)
	tplID := chi.URLParam(r, "template")
	cur, err := s.d.Sandboxes.GetCustomTemplate(r.Context(), m.OrgID, tplID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var patch sandboxes.CustomTemplateUpdate
	if err := decode(w, r, &patch, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanManageOrg(m.Role) {
		nextCred := cur.RegistryCredentialID
		if patch.RegistryCredentialID != nil {
			nextCred = strings.TrimSpace(*patch.RegistryCredentialID)
		}
		if nextCred != cur.RegistryCredentialID {
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change image pull credentials", Field: "registry_credential_id"})
			return
		}
		if cur.RegistryCredentialID != "" && patch.Image != nil && strings.TrimSpace(*patch.Image) != cur.Image {
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change the image of a template with pull credentials", Field: "image"})
			return
		}
	}
	tpl, err := s.d.Sandboxes.UpdateCustomTemplate(s.sandboxCtx(r), m.OrgID, s.user(r).ID, tplID, patch)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeCustomSandboxTemplate(tpl))
}

func (s *server) deleteSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if err := s.d.Sandboxes.DeleteCustomTemplate(s.sandboxCtx(r), membership(r).OrgID, s.user(r).ID, chi.URLParam(r, "template")); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- Sandboxes CRUD & lifecycle ----

func (s *server) listSandboxes(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := membership(r).OrgID
	projectID := strings.TrimSpace(chi.URLParam(r, "project"))
	if projectID == "" {
		projectID = strings.TrimSpace(r.URL.Query().Get("project_id"))
	}
	f := store.SandboxFilter{
		Status:         strings.TrimSpace(r.URL.Query().Get("status")),
		NodeID:         strings.TrimSpace(r.URL.Query().Get("node_id")),
		ProjectID:      projectID,
		ExternalUserID: strings.TrimSpace(r.URL.Query().Get("external_user_id")),
		Limit:          limit,
	}
	sbxs, err := s.d.Sandboxes.ListFiltered(r.Context(), orgID, f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]core.Sandbox, len(sbxs))
	for i := range sbxs {
		out[i] = *normalizeSandbox(&sbxs[i])
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) createSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	m := membership(r)
	orgID := m.OrgID
	user := s.user(r)
	if ok, wait := s.sandboxCreates.allow(orgID+":"+user.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Seconds())+1, 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many sandbox creations; try again shortly"})
		return
	}
	var in sandboxes.CreateInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if routeProj := strings.TrimSpace(chi.URLParam(r, "project")); routeProj != "" {
		if in.ProjectID != "" && strings.TrimSpace(in.ProjectID) != routeProj {
			s.writeError(w, r, invalid("project_id", "project_id must match the URL project"))
			return
		}
		in.ProjectID = routeProj
		in.ProjectScoped = true
	}
	if s.isProjectScoped(r) {
		in.ProjectScoped = true
	}
	if in.ProjectScoped {
		if strings.TrimSpace(in.TemplateID) != "" || strings.HasPrefix(strings.TrimSpace(in.Template), ids.SandboxTemplate+"_") {
			s.writeError(w, r, notFound("template"))
			return
		}
	}
	if strings.TrimSpace(in.RegistryCredentialID) != "" && !core.CanManageOrg(m.Role) {
		s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change image pull credentials", Field: "registry_credential_id"})
		return
	}
	if strings.TrimSpace(in.NodeID) != "" && !s.isPlatformAdmin(r.Context(), user.ID) {
		s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only platform admins can pin a sandbox to a specific node", Field: "node_id"})
		return
	}
	if pid := strings.TrimSpace(in.ProjectID); pid != "" {
		if !core.CanEditArchitecture(s.effectiveRole(r, pid)) {
			s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
			return
		}
	}
	if s.demoSandboxRestricted(r) {
		if err := limitDemoCreate(&in); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	sbx, err := s.d.Sandboxes.Create(s.sandboxCtx(r), orgID, user.ID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, normalizeSandbox(sbx))
}

func (s *server) issueSandboxToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	user := s.user(r)
	if ok, wait := s.sandboxTokenOps.allow(orgID+":"+user.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Seconds())+1, 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many sandbox token requests; try again shortly"})
		return
	}
	var in sandboxes.IssueTokenInput
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	sandboxID := chi.URLParam(r, "sandbox")
	res, err := s.d.Sandboxes.IssueToken(s.sandboxCtx(r), orgID, user.ID, sandboxID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

type revokeSandboxTokensReq struct {
	JTI string `json:"jti"`
	All *bool  `json:"all"`
}

func (s *server) revokeSandboxTokens(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	user := s.user(r)
	if ok, wait := s.sandboxTokenOps.allow(orgID+":"+user.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Seconds())+1, 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many sandbox token revocation requests; try again shortly"})
		return
	}
	var req revokeSandboxTokensReq
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	revokeAll := req.JTI == ""
	if req.All != nil {
		revokeAll = *req.All
	}
	sandboxID := chi.URLParam(r, "sandbox")
	epoch, err := s.d.Sandboxes.RevokeTokens(s.sandboxCtx(r), orgID, user.ID, sandboxID, req.JTI, revokeAll)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(orgID, "")
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "epoch": epoch})
}

func (s *server) stopSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	sbx, err := s.d.Sandboxes.Stop(s.sandboxCtx(r), orgID, s.user(r).ID, chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(orgID, "")
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) startSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	if err := s.checkDemoStored(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	sbx, err := s.d.Sandboxes.Start(s.sandboxCtx(r), orgID, s.user(r).ID, chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) pauseSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if s.demoSandboxRestricted(r) {
		s.writeError(w, r, demoDisabled("pausing sandboxes is disabled in demo mode"))
		return
	}
	var in sandboxes.PauseInput
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := membership(r).OrgID
	sbx, err := s.d.Sandboxes.Pause(s.sandboxCtx(r), orgID, s.user(r).ID, chi.URLParam(r, "sandbox"), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(orgID, "")
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) resumeSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var in sandboxes.ResumeInput
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := membership(r).OrgID
	if err := s.checkDemoStored(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.Sandboxes.Resume(s.sandboxCtx(r), orgID, s.user(r).ID, chi.URLParam(r, "sandbox"), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res.Sandbox = normalizeSandbox(res.Sandbox)
	writeJSON(w, http.StatusOK, res)
}

type revertSandboxReq struct {
	SnapshotID string `json:"snapshot_id"`
}

func (s *server) revertSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if s.demoSandboxRestricted(r) {
		s.writeError(w, r, demoDisabled("sandbox snapshots are disabled in demo mode"))
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req revertSandboxReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	sbx, err := s.d.Sandboxes.Revert(s.sandboxCtx(r), orgID, s.user(r).ID, sandboxID, req.SnapshotID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) forkSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	user := s.user(r)
	if ok, wait := s.sandboxCreates.allow(orgID+":"+user.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Seconds())+1, 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many sandbox creations; try again shortly"})
		return
	}
	var in sandboxes.ForkInput
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if routeProj := strings.TrimSpace(chi.URLParam(r, "project")); routeProj != "" {
		in.ProjectID = routeProj
	}
	if pid := strings.TrimSpace(in.ProjectID); pid != "" {
		if !core.CanEditArchitecture(s.effectiveRole(r, pid)) {
			s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
			return
		}
	}
	if s.demoSandboxRestricted(r) {
		src, _ := s.d.Sandboxes.Get(r.Context(), orgID, chi.URLParam(r, "sandbox"))
		if err := limitDemoFork(&in, src); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	sbx, err := s.d.Sandboxes.Fork(s.sandboxCtx(r), orgID, user.ID, chi.URLParam(r, "sandbox"), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, normalizeSandbox(sbx))
}

func (s *server) getSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	sbx, err := s.d.Sandboxes.Get(r.Context(), membership(r).OrgID, chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.d.Sandboxes.AttachStartupStatus(r.Context(), sbx)
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) getSandboxStats(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	stats, err := s.d.Sandboxes.Stats(r.Context(), membership(r).OrgID, chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// patchSandbox changes the image a stopped sandbox uses from its next start.
func (s *server) patchSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	m := membership(r)
	sandboxID := chi.URLParam(r, "sandbox")
	cur, err := s.d.Sandboxes.Get(r.Context(), m.OrgID, sandboxID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var in sandboxes.UpdateInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanManageOrg(m.Role) {
		in.IfCredentialID = &cur.RegistryCredentialID
		if in.RegistryCredentialID != nil && strings.TrimSpace(*in.RegistryCredentialID) != cur.RegistryCredentialID {
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change image pull credentials", Field: "registry_credential_id"})
			return
		}
		imageChanges := in.Template != nil || in.TemplateID != nil || in.Image != nil && strings.TrimSpace(*in.Image) != cur.Image
		if cur.RegistryCredentialID != "" && imageChanges {
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change the image of a sandbox with pull credentials", Field: "image"})
			return
		}
	}
	sbx, err := s.d.Sandboxes.UpdateImage(s.sandboxCtx(r), m.OrgID, s.user(r).ID, sandboxID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) patchSandboxTimeout(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.demoSandboxRestricted(r) {
		if err := checkDemoMax("idle_timeout_seconds", req.IdleTimeoutSeconds, demoMaxIdleSeconds()); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	sbx, err := s.d.Sandboxes.ExtendTimeout(s.sandboxCtx(r), orgID, sandboxID, req.IdleTimeoutSeconds)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) killSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := membership(r).OrgID
	sbx, err := s.d.Sandboxes.Kill(s.sandboxCtx(r), orgID, chi.URLParam(r, "sandbox"), req.Reason)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(orgID, "")
	writeJSON(w, http.StatusOK, normalizeSandbox(sbx))
}

func (s *server) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	if err := s.d.Sandboxes.Delete(s.sandboxCtx(r), orgID, chi.URLParam(r, "sandbox")); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(orgID, "")
	noContent(w)
}

// ---- Exec (synchronous REST and WebSocket streaming) ----

type sandboxExecReq struct {
	Argv           []string          `json:"argv"`
	Cmd            string            `json:"cmd"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Stdin          string            `json:"stdin"`
	StdinEncoding  string            `json:"stdin_encoding"`
	TimeoutMS      int               `json:"timeout_ms"`
	MaxOutputBytes int               `json:"max_output_bytes"`
}

func decodeSandboxStdin(stdin, encoding string) ([]byte, error) {
	enc := strings.ToLower(strings.TrimSpace(encoding))
	switch enc {
	case "", "utf8", "utf-8":
		if len(stdin) == 0 {
			return nil, nil
		}
		b := []byte(stdin)
		if len(b) > core.MaxSandboxStdinBytes {
			return nil, invalid("stdin", fmt.Sprintf("stdin must be at most %d bytes", core.MaxSandboxStdinBytes))
		}
		return b, nil
	case "base64":
		if len(stdin) == 0 {
			return nil, nil
		}
		b, err := base64.StdEncoding.DecodeString(stdin)
		if err != nil {
			return nil, invalid("stdin", "stdin is not valid base64")
		}
		if len(b) > core.MaxSandboxStdinBytes {
			return nil, invalid("stdin", fmt.Sprintf("stdin must be at most %d bytes", core.MaxSandboxStdinBytes))
		}
		return b, nil
	default:
		return nil, invalid("stdin_encoding", "stdin_encoding must be utf8 or base64")
	}
}

func (s *server) execSandbox(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	user := s.user(r)
	if ok, wait := s.sandboxExecs.allow(orgID+":"+user.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Seconds())+1, 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many sandbox exec requests; try again shortly"})
		return
	}
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req sandboxExecReq
	if err := decode(w, r, &req, sandboxExecBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	stdin, err := decodeSandboxStdin(req.Stdin, req.StdinEncoding)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.Sandboxes.Exec(s.sandboxCtx(r), orgID, sandboxID, core.SandboxExecRequest{
		Argv:           req.Argv,
		Cmd:            req.Cmd,
		Cwd:            req.Cwd,
		Env:            req.Env,
		Stdin:          stdin,
		TimeoutMS:      req.TimeoutMS,
		MaxOutputBytes: req.MaxOutputBytes,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type sandboxWSClientFrame struct {
	Type           string            `json:"type"`
	Argv           []string          `json:"argv"`
	Cmd            string            `json:"cmd"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Stdin          string            `json:"stdin"`
	StdinEncoding  string            `json:"stdin_encoding"`
	TimeoutMS      int               `json:"timeout_ms"`
	MaxOutputBytes int               `json:"max_output_bytes"`
}

type sandboxWSDataFrame struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type sandboxWSExitFrame struct {
	Type         string `json:"type"`
	ExitCode     int    `json:"exit_code"`
	DurationMS   int64  `json:"duration_ms"`
	TimedOut     bool   `json:"timed_out"`
	Truncated    bool   `json:"truncated"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

type sandboxWSErrorFrame struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// sandboxWSAccess re-checks that the caller's session/grant/token and org or project eng membership are still valid.
func (s *server) sandboxWSAccess(ctx context.Context, orgID, projectID, userID string, sessionHash []byte, grantID string, bearer *auth.Bearer, rawToken string) error {
	cctx, cancel := context.WithTimeout(ctx, terminalCheck)
	defer cancel()
	gone := func(err error) bool { return errors.Is(err, core.ErrNotFound) }
	if bearer != nil && bearer.IsSandboxToken() {
		if rawToken == "" {
			return forbidden("your sandbox token is no longer valid")
		}
		if sa, ok := s.d.Sandboxes.(auth.BearerAuthenticator); ok {
			if _, err := sa.AuthenticateBearer(cctx, rawToken); err != nil {
				return forbidden("your sandbox token is no longer valid")
			}
			return nil
		}
		sbx, err := s.d.Store.Org(orgID).Sandbox(cctx, bearer.SandboxID)
		if err != nil || !sbx.IsActive() || (sbx.TokenEpoch > 0 && bearer.SandboxEpoch < sbx.TokenEpoch) {
			return forbidden("your sandbox token is no longer valid")
		}
		return nil
	}
	if bearer != nil && bearer.IsMachine() {
		mt, err := s.d.Store.Org(orgID).MachineToken(cctx, bearer.MachineTokenID)
		if err != nil || !mt.RevokedAt.IsZero() || (!mt.ExpiresAt.IsZero() && !mt.ExpiresAt.After(s.now())) {
			return forbidden("your machine token is no longer valid")
		}
		if projectID != "" && mt.ProjectID != "" && mt.ProjectID != projectID {
			return forbidden("your machine token is no longer valid")
		}
		return nil
	}
	if sessionHash != nil {
		u, err := s.d.Store.System().SessionUser(cctx, sessionHash, s.now())
		if gone(err) || (err == nil && u.ID != userID) {
			return forbidden("your session is no longer valid")
		}
	}
	if grantID != "" {
		g, err := s.d.Store.System().OAuthGrant(cctx, grantID)
		if gone(err) || (err == nil && (g.UserID != userID || !g.HasOrg(orgID) ||
			!slices.Contains(oauth.EffectiveScopes(g, s.now()), oauth.ScopeSandboxesWrite))) {
			return forbidden("your access to this sandbox was revoked")
		}
	}
	if projectID != "" {
		_, effRole, err := s.effectiveProjectRoleForUser(cctx, orgID, projectID, userID)
		if gone(err) {
			return forbidden("your access to this sandbox was revoked")
		}
		if err == nil && !core.CanEditArchitecture(effRole) {
			return forbidden("your access to this sandbox was revoked")
		}
		return nil
	}
	m, err := s.d.Store.System().Membership(cctx, orgID, userID)
	if gone(err) {
		return forbidden("your access to this sandbox was revoked")
	}
	if err == nil {
		if !core.CanEditArchitecture(m.Role) ||
			(core.NormalizeRole(m.Role) != core.RoleOwner && core.NormalizeAccessScope(m.AccessScope) == core.ScopeSelectedProjects) {
			return forbidden("your access to this sandbox was revoked")
		}
	}
	return nil
}

func bearerTokenFromRequest(r *http.Request) string {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(tok)
	}
	return ""
}

func (s *server) execSandboxWS(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	ctx := r.Context()
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	// An id that is not this org's is "not found" before anything else (AGENTS.md rule 2).
	sbx, err := s.d.Sandboxes.Get(ctx, orgID, sandboxID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Origin and double-submit CSRF token guard ambient browser cookies (same pattern as terminal.go).
	bearer := auth.BearerFrom(ctx)
	if bearer == nil {
		if !s.sameOrigin(r) {
			s.writeError(w, r, forbidden("cross-origin sandbox exec request"))
			return
		}
		if !s.csrfQuery(r) {
			s.writeError(w, r, auth.ErrCSRF)
			return
		}
	}
	if !isWebSocket(r) {
		s.writeError(w, r, &Error{Status: http.StatusBadRequest, Code: codeInvalid, Message: "a WebSocket upgrade is required"})
		return
	}
	if sbx.Status != core.SandboxRunning {
		s.writeError(w, r, &sandboxes.StateError{Message: fmt.Sprintf("sandbox is %s, not running", sbx.Status)})
		return
	}
	user := s.user(r)
	if ok, msg := s.sandboxWS.acquire(orgID, user.ID, sbx.NodeID); !ok {
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: msg})
		return
	}
	defer s.sandboxWS.release(orgID, user.ID, sbx.NodeID)

	// Register before the upgrade is visible to the client. A revocation
	// immediately after Dial returns must reach the buffered recheck channel.
	sessionHash := auth.SessionHashFrom(ctx)
	grantID := ""
	if bearer != nil {
		grantID = bearer.GrantID
	}
	h := &terminalHandle{org: orgID, user: user.ID, session: sessionHash, grant: grantID, recheck: make(chan struct{}, 1)}
	defer s.termReg.add(h)()

	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		Subprotocols:       []string{sandboxExecSubprotocol},
	})
	if err != nil {
		return
	}
	c.SetReadLimit(sandboxExecWSReadLimit)

	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	routeProjectID := strings.TrimSpace(chi.URLParam(r, "project"))
	accessProjectID := routeProjectID
	if accessProjectID == "" {
		accessProjectID = sbx.ProjectID
	}
	rawTok := bearerTokenFromRequest(r)
	checkAccessAndLiveness := func() (code, msg string, ok bool) {
		if aerr := s.sandboxWSAccess(sctx, h.org, accessProjectID, h.user, h.session, h.grant, bearer, rawTok); aerr != nil {
			return "revoked", aerr.Error(), false
		}
		cctx, ccancel := context.WithTimeout(sctx, terminalCheck)
		defer ccancel()
		cur, lerr := s.d.Store.Org(h.org).Sandbox(cctx, sbx.ID)
		if errors.Is(lerr, core.ErrNotFound) {
			return codeNotFound, "the sandbox is no longer running", false
		}
		if lerr == nil && (cur.Status != core.SandboxRunning || cur.ContainerID != sbx.ContainerID || cur.NodeID != sbx.NodeID || (routeProjectID != "" && cur.ProjectID != routeProjectID)) {
			return codeNotFound, "the sandbox is no longer running", false
		}
		return "", "", true
	}

	var (
		writeMu       sync.Mutex
		activeMu      sync.Mutex
		running       bool
		cancelPending bool
		activeStream  core.SandboxExecStream
		idleReset     = make(chan struct{}, 1)
		wg            sync.WaitGroup
	)
	touchIdle := func() {
		select {
		case idleReset <- struct{}{}:
		default:
		}
	}

	writeFrame := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeTermJSON(sctx, c, v)
	}
	writeErrFrame := func(code, message string) {
		_ = writeFrame(sandboxWSErrorFrame{Type: "error", Code: code, Message: message})
	}

	// Keepalive ping, periodic access revocation re-check (5s), and idle timeout (5m).
	wsCfg := s.sandboxWSCfg.Load()
	checkEvery, pingEvery, idleLimit := sandboxWSCheckInterval, sandboxWSPingInterval, sandboxWSIdleTimeout
	if wsCfg != nil {
		if wsCfg.check > 0 {
			checkEvery = wsCfg.check
		}
		if wsCfg.ping > 0 {
			pingEvery = wsCfg.ping
		}
		if wsCfg.idle > 0 {
			idleLimit = wsCfg.idle
		}
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		checkTick := time.NewTicker(checkEvery)
		defer checkTick.Stop()
		pingTick := time.NewTicker(pingEvery)
		defer pingTick.Stop()
		idleTimer := time.NewTimer(idleLimit)
		defer idleTimer.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-idleReset:
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleLimit)
			case <-pingTick.C:
				pctx, pcancel := context.WithTimeout(sctx, terminalWrite)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
					return
				}
			case <-h.recheck:
				if code, msg, ok := checkAccessAndLiveness(); !ok && sctx.Err() == nil {
					writeErrFrame(code, msg)
					_ = c.Close(websocket.StatusPolicyViolation, code)
					cancel()
					return
				}
			case <-checkTick.C:
				if code, msg, ok := checkAccessAndLiveness(); !ok && sctx.Err() == nil {
					writeErrFrame(code, msg)
					_ = c.Close(websocket.StatusPolicyViolation, code)
					cancel()
					return
				}
			case <-idleTimer.C:
				if sctx.Err() == nil {
					writeErrFrame("idle_timeout", "sandbox exec connection closed due to inactivity")
					_ = c.Close(websocket.StatusNormalClosure, "idle_timeout")
					cancel()
				}
				return
			}
		}
	}()

	for {
		typ, raw, err := c.Read(sctx)
		if err != nil {
			break
		}
		touchIdle()
		if typ != websocket.MessageText {
			writeErrFrame(codeInvalid, "only text JSON frames are supported")
			continue
		}
		var frame sandboxWSClientFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			writeErrFrame(codeInvalid, "malformed JSON frame")
			continue
		}
		switch frame.Type {
		case "cancel":
			activeMu.Lock()
			st := activeStream
			if running {
				cancelPending = true
			}
			activeMu.Unlock()
			if st != nil {
				st.Cancel()
			}
		case "exec":
			if code, msg, ok := checkAccessAndLiveness(); !ok {
				writeErrFrame(code, msg)
				_ = c.Close(websocket.StatusPolicyViolation, code)
				cancel()
				goto cleanup
			}
			if ok, _ := s.sandboxExecs.allow(orgID+":"+user.ID, s.now()); !ok {
				writeErrFrame(codeRateLimited, "too many sandbox exec requests; try again shortly")
				continue
			}
			stdin, err := decodeSandboxStdin(frame.Stdin, frame.StdinEncoding)
			if err != nil {
				e := mapError(err)
				writeErrFrame(e.Code, e.Message)
				continue
			}

			activeMu.Lock()
			if running {
				activeMu.Unlock()
				writeErrFrame(codeConflict, "another command is already running on this connection")
				continue
			}
			running = true
			cancelPending = false
			activeStream = nil
			activeMu.Unlock()

			started := s.now()
			stream, err := s.d.Sandboxes.OpenExecStream(sandboxes.WithActor(sctx, user.ID), orgID, sandboxID, core.SandboxExecRequest{
				Argv:           frame.Argv,
				Cmd:            frame.Cmd,
				Cwd:            frame.Cwd,
				Env:            frame.Env,
				Stdin:          stdin,
				TimeoutMS:      frame.TimeoutMS,
				MaxOutputBytes: frame.MaxOutputBytes,
			})
			if err != nil {
				activeMu.Lock()
				running = false
				cancelPending = false
				activeMu.Unlock()
				e := mapError(err)
				writeErrFrame(e.Code, e.Message)
				continue
			}
			if sctx.Err() != nil {
				stream.Close()
				activeMu.Lock()
				running = false
				cancelPending = false
				activeMu.Unlock()
				goto cleanup
			}

			activeMu.Lock()
			activeStream = stream
			shouldCancel := cancelPending
			activeMu.Unlock()
			if shouldCancel {
				stream.Cancel()
			}

			wg.Add(1)
			go func(st core.SandboxExecStream, startTime time.Time) {
				defer wg.Done()
				defer func() {
					st.Close()
					activeMu.Lock()
					if activeStream == st {
						activeStream = nil
						running = false
						cancelPending = false
					}
					activeMu.Unlock()
				}()
				var end *core.SandboxExecEnd
				for {
					select {
					case <-sctx.Done():
						st.Cancel()
						return
					case ev, ok := <-st.Events():
						if !ok {
							touchIdle()
							st.Close()
							exitFrame := sandboxWSExitFrame{
								Type:       "exit",
								ExitCode:   -1,
								DurationMS: s.now().Sub(startTime).Milliseconds(),
							}
							if end != nil {
								exitFrame.ExitCode = end.ExitCode
								exitFrame.TimedOut = end.TimedOut
								exitFrame.Truncated = end.Truncated
								exitFrame.ErrorCode = end.ErrorCode
								exitFrame.ErrorMessage = end.ErrorMessage
								if end.DurationMS > 0 {
									exitFrame.DurationMS = end.DurationMS
								}
							}
							// Clear running before sending exit under writeMu so a client that
							// immediately sends the next exec upon receiving exit never races
							// with running=true, while preserving strict frame ordering.
							writeMu.Lock()
							activeMu.Lock()
							if activeStream == st {
								activeStream = nil
								running = false
								cancelPending = false
							}
							activeMu.Unlock()
							if sctx.Err() == nil {
								_ = writeTermJSON(sctx, c, exitFrame)
							}
							writeMu.Unlock()
							return
						}
						if ev.End != nil {
							end = ev.End
							continue
						}
						if len(ev.Data) == 0 {
							continue
						}
						touchIdle()
						kind := "stdout"
						if ev.Stream == "stderr" {
							kind = "stderr"
						}
						if err := writeFrame(sandboxWSDataFrame{Type: kind, Data: string(ev.Data)}); err != nil {
							st.Cancel()
							cancel()
							return
						}
					}
				}
			}(stream, started)
		default:
			writeErrFrame(codeInvalid, "unknown frame type; expected exec or cancel")
		}
	}

cleanup:
	cancel()
	activeMu.Lock()
	st := activeStream
	activeMu.Unlock()
	if st != nil {
		st.Cancel()
	}
	wg.Wait()
	if st != nil {
		st.Close()
	}
	_ = c.CloseNow()
}

// ---- Files ----

type sandboxFileListResp struct {
	Path      string                  `json:"path"`
	Entries   []core.SandboxFileEntry `json:"entries"`
	Truncated bool                    `json:"truncated"`
}

type sandboxFileReadResp struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Encoding  string `json:"encoding"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
}

type sandboxFileWriteReq struct {
	Path     string          `json:"path"`
	Content  string          `json:"content"`
	Encoding string          `json:"encoding"`
	Mode     json.RawMessage `json:"mode"`
}

type sandboxFileWriteResp struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

func parseSandboxFileMode(raw json.RawMessage) (int, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return 0, invalid("mode", "mode must be a valid POSIX permission between 0 and 0777")
		}
		str = strings.TrimSpace(str)
		if str == "" {
			return 0, nil
		}
		v, err := strconv.ParseInt(str, 8, 32)
		if err != nil || v < 0 || v > 0o777 {
			return 0, invalid("mode", "mode must be a valid POSIX permission between 0 and 0777")
		}
		return int(v), nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 || n > 0o777 {
		return 0, invalid("mode", "mode must be a valid POSIX permission between 0 and 0777")
	}
	return n, nil
}

func (s *server) allowSandboxFileOp(w http.ResponseWriter, r *http.Request) bool {
	orgID := membership(r).OrgID
	user := s.user(r)
	if ok, wait := s.sandboxFiles.allow(orgID+":"+user.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Seconds())+1, 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many sandbox file requests; try again shortly"})
		return false
	}
	return true
}

func (s *server) getSandboxFileStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if !s.allowSandboxFileOp(w, r) {
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	filePath := r.URL.Query().Get("path")
	if strings.TrimSpace(filePath) == "" {
		s.writeError(w, r, invalid("path", "path is required"))
		return
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "tar.gz") {
		s.writeError(w, r, invalid("format", "directory tar.gz streaming requires the direct worker data_url endpoint"))
		return
	}
	res, err := s.d.Sandboxes.ReadFile(s.sandboxCtx(r), orgID, sandboxID, filePath)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(res.Data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Data)
}

func (s *server) putSandboxFileStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if !s.allowSandboxFileOp(w, r) {
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	filePath := r.URL.Query().Get("path")
	if strings.TrimSpace(filePath) == "" {
		s.writeError(w, r, invalid("path", "path is required"))
		return
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "tar.gz") {
		s.writeError(w, r, invalid("format", "directory tar.gz streaming requires the direct worker data_url endpoint"))
		return
	}
	mode := 0
	if rawMode := strings.TrimSpace(r.URL.Query().Get("mode")); rawMode != "" {
		v, err := strconv.ParseInt(rawMode, 8, 32)
		if err != nil || v < 0 || v > 0o777 {
			s.writeError(w, r, invalid("mode", "mode must be a valid POSIX permission between 0 and 0777"))
			return
		}
		mode = int(v)
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(core.MaxSandboxFileBytes)+1))
	if err != nil {
		s.writeError(w, r, invalid("body", "could not read upload body"))
		return
	}
	if len(data) > core.MaxSandboxFileBytes {
		s.writeError(w, r, &Error{Status: http.StatusRequestEntityTooLarge, Code: codeTooLarge, Message: "panel fallback stream is limited to 4 MiB; use direct data_url for larger files"})
		return
	}
	res, err := s.d.Sandboxes.WriteFile(s.sandboxCtx(r), orgID, sandboxID, filePath, data, mode)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxFileWriteResp{Path: posixpath.Clean(filePath), Size: res.Size})
}

func (s *server) getSandboxFiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if !s.allowSandboxFileOp(w, r) {
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	listParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("list")))
	switch listParam {
	case "1", "true":
		depth, err := queryInt(r, "depth", 1, 1, 4)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		dirPath := r.URL.Query().Get("path")
		if dirPath == "" {
			dirPath = "/home/user"
		}
		res, err := s.d.Sandboxes.ListFiles(s.sandboxCtx(r), orgID, sandboxID, dirPath, depth)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		entries := res.Entries
		if entries == nil {
			entries = []core.SandboxFileEntry{}
		}
		writeJSON(w, http.StatusOK, sandboxFileListResp{
			Path:      posixpath.Clean(dirPath),
			Entries:   entries,
			Truncated: res.Truncated,
		})
	case "", "0", "false":
		filePath := r.URL.Query().Get("path")
		if strings.TrimSpace(filePath) == "" {
			s.writeError(w, r, invalid("path", "path is required"))
			return
		}
		enc := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("encoding")))
		switch enc {
		case "", "utf8", "utf-8":
			enc = "utf8"
		case "base64":
		default:
			s.writeError(w, r, invalid("encoding", "encoding must be utf8 or base64"))
			return
		}
		res, err := s.d.Sandboxes.ReadFile(s.sandboxCtx(r), orgID, sandboxID, filePath)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		content := string(res.Data)
		if enc == "base64" {
			content = base64.StdEncoding.EncodeToString(res.Data)
		}
		size := res.Size
		if size == 0 && len(res.Data) > 0 {
			size = int64(len(res.Data))
		}
		writeJSON(w, http.StatusOK, sandboxFileReadResp{
			Path:      posixpath.Clean(filePath),
			Content:   content,
			Encoding:  enc,
			Size:      size,
			Truncated: res.Truncated,
		})
	default:
		s.writeError(w, r, invalid("list", "list must be 1, true, 0, or false"))
	}
}

func (s *server) putSandboxFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if !s.allowSandboxFileOp(w, r) {
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req sandboxFileWriteReq
	if err := decode(w, r, &req, sandboxWriteFileBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		s.writeError(w, r, invalid("path", "path is required"))
		return
	}
	mode, err := parseSandboxFileMode(req.Mode)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	enc := strings.ToLower(strings.TrimSpace(req.Encoding))
	var data []byte
	switch enc {
	case "", "utf8", "utf-8":
		data = []byte(req.Content)
	case "base64":
		data, err = base64.StdEncoding.DecodeString(req.Content)
		if err != nil {
			s.writeError(w, r, invalid("content", "content is not valid base64"))
			return
		}
	default:
		s.writeError(w, r, invalid("encoding", "encoding must be utf8 or base64"))
		return
	}
	if len(data) > core.MaxSandboxFileBytes {
		s.writeError(w, r, invalid("content", fmt.Sprintf("file exceeds maximum size of %d bytes", core.MaxSandboxFileBytes)))
		return
	}
	res, err := s.d.Sandboxes.WriteFile(s.sandboxCtx(r), orgID, sandboxID, req.Path, data, mode)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	size := int64(len(data))
	if res != nil && res.Size > 0 {
		size = res.Size
	}
	writeJSON(w, http.StatusOK, sandboxFileWriteResp{
		Path: posixpath.Clean(req.Path),
		Size: size,
	})
}

func (s *server) deleteSandboxFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if !s.allowSandboxFileOp(w, r) {
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	filePath := r.URL.Query().Get("path")
	if strings.TrimSpace(filePath) == "" {
		s.writeError(w, r, invalid("path", "path is required"))
		return
	}
	if err := s.d.Sandboxes.DeleteFile(s.sandboxCtx(r), orgID, sandboxID, filePath); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}

// ---- Preview ports (P1a) ----

func (s *server) exposeSandboxPort(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		ContainerPort int   `json:"container_port"`
		Protected     *bool `json:"protected"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	protected := true
	if req.Protected != nil {
		protected = *req.Protected
	}
	res, err := s.d.Sandboxes.ExposePort(s.sandboxCtx(r), orgID, sandboxID, req.ContainerPort, protected)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *server) unexposeSandboxPort(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	port, err := strconv.Atoi(chi.URLParam(r, "port"))
	if err != nil || port < 1 || port > 65535 {
		s.writeError(w, r, invalid("port", "port must be between 1 and 65535"))
		return
	}
	if err := s.d.Sandboxes.UnexposePort(s.sandboxCtx(r), orgID, sandboxID, port); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}

// ---- Workspace snapshots (P1b) ----

func (s *server) listSandboxSnapshots(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	snaps, err := s.d.Sandboxes.ListSnapshots(r.Context(), membership(r).OrgID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(snaps))
}

func (s *server) createSandboxSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	orgID := membership(r).OrgID
	sandboxID := chi.URLParam(r, "sandbox")
	if _, err := s.d.Sandboxes.Get(r.Context(), orgID, sandboxID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	user := s.user(r)
	snap, err := s.d.Sandboxes.CreateSnapshot(s.sandboxCtx(r), orgID, user.ID, sandboxID, req.Name)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, snap)
}

func (s *server) deleteSandboxSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if err := s.d.Sandboxes.DeleteSnapshot(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "snapshot")); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}

// ---- Interactive PTY Terminal (same berth-terminal.v1 protocol & Ghostty UI as Services) ----

type sandboxTerminalPlan struct {
	sbx  *core.Sandbox
	argv []string
	cols int
	rows int
}

func (s *server) planSandboxTerminal(ctx context.Context, r *http.Request, os store.OrgStore) (*sandboxTerminalPlan, error) {
	if s.d.Sandboxes == nil {
		return nil, &termError{"unavailable", "sandboxes are not available on this panel"}
	}
	sbx, err := os.Sandbox(ctx, chi.URLParam(r, "sandbox"))
	if errors.Is(err, core.ErrNotFound) {
		return nil, &termError{"not_found", "sandbox not found"}
	}
	if err != nil {
		return nil, &termError{"internal", "could not load the sandbox"}
	}
	argv, ok := terminalShells[r.URL.Query().Get("shell")]
	if !ok {
		return nil, &termError{"invalid", "shell must be sh, bash or ash"}
	}
	p := &sandboxTerminalPlan{sbx: sbx, argv: argv}
	if p.cols, err = sizeParam(r, "cols", 80, terminalMaxCols); err != nil {
		return nil, err
	}
	if p.rows, err = sizeParam(r, "rows", 24, terminalMaxRows); err != nil {
		return nil, err
	}
	if sbx.Status != core.SandboxRunning || sbx.ContainerID == "" || sbx.NodeID == "" {
		return nil, &termError{"not_found", "the sandbox is not running"}
	}
	if s.d.Terminals == nil {
		return nil, &termError{"unavailable", "terminals are not available on this panel"}
	}
	n, err := s.d.Store.System().Node(ctx, sbx.NodeID)
	if err != nil || n.Status != core.NodeOnline {
		return nil, &termError{"node_offline", "the sandbox's node is offline"}
	}
	return p, nil
}

// sandboxTerminal relays an interactive PTY shell inside a running isolated sandbox over the
// exact same berth-terminal.v1 WebSocket protocol used by service instance terminals.
// The agent always starts the shell as UID 1000:1000 in /home/user and redacts private env
// secrets from the stream; neither input nor output is logged or audited.
func (s *server) sandboxTerminal(w http.ResponseWriter, r *http.Request) {
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	os := s.org(r)
	if _, err := os.Sandbox(r.Context(), chi.URLParam(r, "sandbox")); err != nil {
		s.writeError(w, r, err)
		return
	}
	bearer := auth.BearerFrom(r.Context())
	if bearer == nil {
		if !s.sameOrigin(r) {
			s.writeError(w, r, forbidden("cross-origin terminal request"))
			return
		}
		if !s.csrfQuery(r) {
			s.writeError(w, r, auth.ErrCSRF)
			return
		}
	}
	ctx := r.Context()
	user := s.user(r)
	plan, planErr := s.planSandboxTerminal(ctx, r, os)
	if !isWebSocket(r) {
		if planErr != nil {
			s.writeError(w, r, termHTTPError(planErr))
			return
		}
		s.writeError(w, r, &Error{Status: http.StatusBadRequest, Code: codeInvalid, Message: "a WebSocket upgrade is required"})
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		return
	}
	c.SetReadLimit(terminalMaxInput + 1)
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	fail := func(code, msg string) {
		_ = writeTermJSON(sctx, c, termErrorFrame(code, msg))
		_ = c.Close(websocket.StatusPolicyViolation, code)
	}
	if planErr != nil {
		var te *termError
		if !errors.As(planErr, &te) {
			te = &termError{"internal", "internal error"}
		}
		fail(te.code, te.message)
		return
	}
	if te := s.terms.acquire(os.OrgID(), user.ID, plan.sbx.NodeID); te != nil {
		fail(te.code, te.message)
		return
	}
	defer s.terms.release(os.OrgID(), user.ID, plan.sbx.NodeID)
	h := &terminalHandle{org: os.OrgID(), user: user.ID, session: auth.SessionHashFrom(ctx), recheck: make(chan struct{}, 1)}
	if bearer != nil {
		h.grant = bearer.GrantID
	}
	defer s.termReg.add(h)()

	sess, err := s.d.Terminals.OpenTerminal(sctx, plan.sbx.NodeID, core.TerminalRequest{
		SandboxID:   plan.sbx.ID,
		OrgID:       os.OrgID(),
		ContainerID: plan.sbx.ContainerID,
		Argv:        plan.argv,
		Cols:        plan.cols,
		Rows:        plan.rows,
	})
	if err != nil {
		fail("node_offline", "the sandbox's node is offline")
		return
	}
	defer sess.Close()
	s.relaySandboxTerminal(sctx, cancel, c, sess, plan, h, r, os)
}

func (s *server) sandboxTerminalAccess(ctx context.Context, h *terminalHandle, routeProjectID string, sbx *core.Sandbox, bearer *auth.Bearer, rawTok string) *termError {
	accessProjectID := routeProjectID
	if accessProjectID == "" {
		accessProjectID = sbx.ProjectID
	}
	if err := s.sandboxWSAccess(ctx, h.org, accessProjectID, h.user, h.session, h.grant, bearer, rawTok); err != nil {
		return errRevoked
	}
	cctx, cancel := context.WithTimeout(ctx, terminalCheck)
	defer cancel()
	cur, err := s.d.Store.Org(h.org).Sandbox(cctx, sbx.ID)
	if errors.Is(err, core.ErrNotFound) {
		return &termError{"not_found", "the sandbox is no longer running"}
	}
	if err == nil {
		if cur.Status == core.SandboxRunning && cur.ContainerID == sbx.ContainerID && cur.NodeID == sbx.NodeID && (routeProjectID == "" || cur.ProjectID == routeProjectID) {
			return nil
		}
		return &termError{"not_found", "the sandbox is no longer running"}
	}
	return nil
}

func (s *server) relaySandboxTerminal(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn, sess core.TerminalSession,
	plan *sandboxTerminalPlan, h *terminalHandle, r *http.Request, os store.OrgStore) {
	var (
		started   time.Time
		shell     string
		reason    string
		revoked   *termError
		stopped   atomic.Bool
		lastTouch atomic.Int64
		mu        sync.Mutex
	)
	setReason := func(v string) {
		mu.Lock()
		if reason == "" {
			reason = v
		}
		mu.Unlock()
	}
	touchActivity := func(force bool) {
		now := s.now()
		prev := lastTouch.Load()
		if !force && prev != 0 && now.Unix()-prev < 15 {
			return
		}
		if !lastTouch.CompareAndSwap(prev, now.Unix()) && !force {
			return
		}
		idle := time.Duration(plan.sbx.IdleTimeoutSeconds) * time.Second
		if idle <= 0 {
			idle = time.Duration(core.DefaultSandboxIdleTimeoutSeconds) * time.Second
		}
		newExp := now.Add(idle)
		if !plan.sbx.HardExpiresAt.IsZero() && newExp.After(plan.sbx.HardExpiresAt) {
			newExp = plan.sbx.HardExpiresAt
		}
		tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_, _ = os.TouchSandbox(tctx, plan.sbx.ID, now, newExp, 0)
		tcancel()
	}

	cfg := s.termCfg.Load()
	bucket := &tokenBucket{rate: cfg.rate, burst: cfg.burst}
	go func() {
		defer cancel()
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				if websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
					setReason("too_large")
				} else {
					setReason("closed")
				}
				return
			}
			switch typ {
			case websocket.MessageBinary:
				if len(b) > terminalMaxInput {
					setReason("too_large")
					_ = writeTermJSON(ctx, c, termErrorFrame("too_large", "terminal input is limited to 64 KiB per message"))
					return
				}
				if d := bucket.take(len(b), time.Now()); d > 0 {
					t := time.NewTimer(d)
					select {
					case <-ctx.Done():
						t.Stop()
						return
					case <-t.C:
					}
				}
				if stopped.Load() {
					return
				}
				touchActivity(false)
				if err := sess.Input(b); err != nil {
					return
				}
			case websocket.MessageText:
				var m termControl
				if json.Unmarshal(b, &m) != nil || m.Type != "resize" {
					continue
				}
				if m.Cols < 1 || m.Rows < 1 {
					continue
				}
				if stopped.Load() {
					return
				}
				_ = sess.Resize(min(m.Cols, terminalMaxCols), min(m.Rows, terminalMaxRows))
			}
		}
	}()

	projectID := strings.TrimSpace(chi.URLParam(r, "project"))
	bearer := auth.BearerFrom(r.Context())
	rawTok := bearerTokenFromRequest(r)
	go func() {
		t := time.NewTicker(cfg.check)
		defer t.Stop()
		check := func() bool {
			if te := s.sandboxTerminalAccess(ctx, h, projectID, plan.sbx, bearer, rawTok); te != nil && ctx.Err() == nil {
				mu.Lock()
				revoked = te
				stopped.Store(true)
				mu.Unlock()
				setReason(te.code)
				_ = writeTermJSON(ctx, c, termErrorFrame(te.code, te.message))
				_ = c.Close(websocket.StatusPolicyViolation, te.code)
				cancel()
				return false
			}
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-h.recheck:
				if !check() {
					return
				}
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, terminalWrite)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					setReason("closed")
					cancel()
					return
				}
				if !check() {
					return
				}
			}
		}
	}()

	audit := func(action string, meta map[string]any) {
		meta["sandbox_id"] = plan.sbx.ID
		meta["shell"] = shell
		ar := r.WithContext(context.WithoutCancel(r.Context()))
		s.audit(ar, os, action, "sandbox:"+plan.sbx.ID, meta)
	}

	ended := false
loop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				ended = true
				break loop
			}
			if ev.Started {
				started, shell = s.now(), ev.Shell
				touchActivity(true)
				audit("sandbox.terminal_open", map[string]any{})
				if writeTermJSON(ctx, c, termServerMsg{Type: "ready", Shell: ev.Shell}) != nil {
					break loop
				}
				continue
			}
			if stopped.Load() {
				break loop
			}
			wctx, wcancel := context.WithTimeout(ctx, terminalWrite)
			err := c.Write(wctx, websocket.MessageBinary, ev.Data)
			wcancel()
			if err != nil {
				setReason("closed")
				break loop
			}
		case <-ctx.Done():
			break loop
		}
	}

	if !ended {
		sess.Close()
	}
	end := sess.End()
	mu.Lock()
	why, rev := reason, revoked
	mu.Unlock()
	if end.Code != "" && rev == nil {
		why = end.Code
	}
	if rev != nil {
		_ = c.CloseNow()
	} else if ended && ctx.Err() == nil {
		if end.Code != "" {
			_ = writeTermJSON(ctx, c, termErrorFrame(end.Code, endMessage(end)))
		} else {
			code := end.ExitCode
			_ = writeTermJSON(ctx, c, termServerMsg{Type: "exit", Code: &code})
		}
		if end.Code != "" && started.IsZero() {
			_ = c.Close(websocket.StatusPolicyViolation, end.Code)
		} else {
			_ = c.Close(websocket.StatusNormalClosure, "")
		}
	} else {
		_ = c.CloseNow()
	}
	if !started.IsZero() {
		if why == "" {
			why = "exit"
		}
		audit("sandbox.terminal_close", map[string]any{
			"duration_seconds": int(s.now().Sub(started).Seconds()),
			"exit_code":        end.ExitCode,
			"reason":           why,
		})
	}
}
