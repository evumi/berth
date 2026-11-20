// Package cron is the project Cron capability (docs/PLATFORM-SERVICES.md §2, ARCHITECTURE
// "Cron"): job definitions (UI/API and berth.json / vercel.json), the scheduler, runs (one-off
// containers through the agent's RunJob, HTTP deliveries through InvokeHTTP) and their logs,
// and the platform variables BERTH_SIGNING_SECRET and CRON_SECRET.
package cron

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
)

// Limits.
const (
	MaxJobsPerProject       = 20
	DefaultConcurrent       = 3
	SecretPurpose           = envsecrets.Purpose
	DefaultRunsListed       = 20
	cancelGrace             = 10 * time.Second
	sendMargin              = 2 * time.Minute
	recheckEvery            = 15 * time.Second
	dispatchEvery           = 5 * time.Second
	pruneEvery              = time.Hour
	serviceDeleteCancelWait = 20 * time.Second
)

// Paused reasons (docs/API.md "Cron").
const (
	PausedCapability = "capability_disabled"
	PausedDisabled   = "disabled"
	PausedNoDeploy   = "no_deployment"
	PausedStateful   = "stateful_volumes"
	PausedNoPort     = "no_port"
	// PausedService: a member paused the job's service; nothing of it runs anywhere.
	PausedService = "service_paused"
)

// Error is a refusal safe to show; the API maps it as it is.
type Error struct {
	Status  int
	Code    string
	Message string
	Field   string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func invalid(field, msg string) error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Message: msg, Field: field}
}

func conflict(msg string) error {
	return &Error{Status: http.StatusConflict, Code: "conflict", Message: msg}
}

var (
	// ErrDisabled: cron is off for the project.
	ErrDisabled = &Error{Status: http.StatusNotFound, Code: "capability_disabled", Message: "cron is not enabled for this project"}
	// ErrReadOnly: the job comes from berth.json or vercel.json.
	ErrReadOnly = &Error{Status: http.StatusConflict, Code: "read_only", Message: "this job is defined in the repository (berth.json or vercel.json); change the file and deploy"}
	errQuota    = &Error{Status: http.StatusTooManyRequests, Code: "quota_exceeded", Message: "a project has at most 20 cron jobs"}
	errStateful = &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "target.kind",
		Message: "a stateful service with volumes cannot run command jobs (two processes would write the same volume); use an HTTP job"}
)

// Agents is the wrapped agent connection (deploy.Agents: platform variables, config and
// east-west proxies before a RunJob, like before a RunContainer).
type Agents interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
}

// Orchestrator is what the scheduler needs from the deploy orchestrator.
type Orchestrator interface {
	JobContainer(ctx context.Context, orgID, serviceID, envID string, argv []string) (*deploy.JobTarget, error)
	RemoveJob(nodeID, orgID, runID string) error
	QueueJobRemoval(nodeID, orgID, runID string)
	PredeployActive(runID string) bool
}

// Box seals platform secrets and resolves a service's variables (*secrets.Box); Resolve is used
// only to send a CRON_SECRET the user set, in the Authorization header of a vercel.json job.
type Box interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
	Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error)
}

// Manager owns the scheduler and the runs. Fields are set before Run.
type Manager struct {
	Store  store.Store
	Agents Agents
	Orch   Orchestrator
	Box    Box
	// Connected reads the registry directly; variable-injection wrappers may not expose it.
	Connected func(nodeID string) bool
	// MaxConcurrent runs per project (default 3); more wait queued.
	MaxConcurrent int
	Now           func() time.Time
	Log           *slog.Logger

	mu               sync.Mutex
	active           map[string]*activeRun // run id -> run in progress on this panel
	kickCh           chan struct{}
	wg               sync.WaitGroup
	runCtx           context.Context
	recoveryInterval time.Duration // tests may shorten polling; production uses dispatchEvery
}

type activeRun struct {
	id, org, project, service, env, job string
	kind                                string
	node                                string
	cancel                              context.CancelFunc
	cancelReq                           chan struct{} // closed by Cancel
	cancelOnce                          sync.Once
	why                                 string // set before cancelReq closes
	done                                chan struct{}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Manager) init() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		m.active = map[string]*activeRun{}
		m.kickCh = make(chan struct{}, 1)
	}
}

func (m *Manager) maxConcurrent() int {
	if m.MaxConcurrent > 0 {
		return m.MaxConcurrent
	}
	return DefaultConcurrent
}

// Kick makes the dispatcher look at queued runs now.
func (m *Manager) Kick() {
	m.init()
	select {
	case m.kickCh <- struct{}{}:
	default:
	}
}

// Active reports whether this panel is running the run (Hello reconciliation).
func (m *Manager) Active(runID string) bool {
	m.init()
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.active[runID]
	return ok
}
