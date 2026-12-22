// Package ghrunner orchestrates self-hosted GitHub Actions runners on Berth's unified
// compute pool using cost-first 3-tier placement:
//   - Tier 1a: free/static nodes via gVisor sandboxed container runners (1-3s startup, $0 cost)
//   - Tier 1b: free dedicated CI-only static hosts (worker=false, ingress=false) for full Docker CI
//   - Tier 2a: warm same_org_hourly standalone VMs (e.g. Vultr within the paid hour, same Org only)
//   - Tier 2b: freshly provisioned isolated cloud VMs (standalone_runner, GCP Spot / Vultr / etc.)
package ghrunner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	defaultMaxConcurrentPerStaticNode = 4
	defaultJobTimeoutMinutes          = 60
	maxJobTimeoutMinutes              = 360
)

// GitHubClient is the subset of *github.App used to mint ephemeral JIT configs and reconcile jobs.
type GitHubClient interface {
	GenerateRepoJITConfig(ctx context.Context, installationID, repoID int64, name string, labels []string) (*github.JITRunnerConfig, error)
	GetWorkflowJob(ctx context.Context, installationID, repoID, jobID int64) (*github.WorkflowJobDetails, error)
	IsWorkflowRunFromFork(ctx context.Context, installationID, repoID, runID int64) (bool, error)
}

// RunnerScheduler selects eligible Tier 1 static/cluster runner nodes (*scheduler.Scheduler).
type RunnerScheduler interface {
	RunnerNodes(ctx context.Context, opts scheduler.RunnerOpts) ([]scheduler.Candidate, error)
}

// AgentDispatcher dispatches ephemeral runner containers to connected agents (*agentsrv.Registry).
type AgentDispatcher interface {
	Send(ctx context.Context, nodeID string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	SupportsEphemeralRunner(nodeID string) bool
	SupportsDedicatedCIRunner(nodeID string) bool
}

// MachineAcquirer interfaces with *machines.Manager for Tier 2 elastic standalone VMs.
type MachineAcquirer interface {
	Acquire(ctx context.Context, req machines.AcquireRequest) (*machines.AcquireResult, error)
	Release(ctx context.Context, leaseID, machineID, outcome string, completedJob bool) error
	AuthenticateRunnerMachine(ctx context.Context, rawRunnerToken string) (*core.MachineInstance, error)
	DeleteMachine(ctx context.Context, machineID string) error
}

// Config configures the GitHub Actions Runner Manager.
type Config struct {
	Store                  store.Store
	GitHub                 GitHubClient
	Scheduler              RunnerScheduler
	Agents                 AgentDispatcher
	Machines               MachineAcquirer
	Cache                  *CacheProxy // optional built-in Actions Cache Proxy
	PanelURL               func() string
	Log                    *slog.Logger
	Now                    func() time.Time
	MaxConcurrentPerStatic int
	ReconcileInterval      time.Duration
}

// Manager handles GitHub workflow_job webhooks, 3-tier runner scheduling, standalone VM
// job claim/completion callbacks, and background job reconciliation.
type Manager struct {
	st          store.Store
	gh          GitHubClient
	sched       RunnerScheduler
	agents      AgentDispatcher
	machines    MachineAcquirer
	cache       *CacheProxy
	panelURL    func() string
	log         *slog.Logger
	nowFn       func() time.Time
	maxPerNode  int
	reconcileIn time.Duration
	started     time.Time

	// schedMu serializes everything that reads a job's placement and writes it back.
	schedMu sync.Mutex
	notRun  map[string]int // job ID -> runners that ended without running it; under schedMu
	// verifyMu guards verifiedLeases (leaseID -> true iff GitHub positively confirmed a trusted job).
	// A false entry is sticky so a lease touched by an untrusted/unknown job can never become trusted.
	verifyMu       sync.Mutex
	verifiedLeases map[string]bool
	// recording keeps a job's other webhooks behind the one still creating its record.
	recording keyLock
	placing   sync.Map // job IDs with a placement attempt under way
	pass      atomic.Uint64
	asked     sync.Map // job ID -> reconcile pass of its last origin lookup
	wg        sync.WaitGroup
}

// New constructs a ghrunner Manager.
func New(cfg Config) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("ghrunner: store is required")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	maxPer := cfg.MaxConcurrentPerStatic
	if maxPer <= 0 {
		maxPer = defaultMaxConcurrentPerStaticNode
	}
	recIn := cfg.ReconcileInterval
	if recIn <= 0 {
		recIn = 60 * time.Second
	}
	return &Manager{
		st:          cfg.Store,
		gh:          cfg.GitHub,
		sched:       cfg.Scheduler,
		agents:      cfg.Agents,
		machines:    cfg.Machines,
		cache:       cfg.Cache,
		panelURL:    cfg.PanelURL,
		log:         log,
		nowFn:       nowFn,
		maxPerNode:  maxPer,
		reconcileIn: recIn,
		started:        nowFn().UTC(),
		notRun:         map[string]int{},
		verifiedLeases: map[string]bool{},
	}, nil
}

func (m *Manager) markLeaseVerified(leaseID string, trusted bool) {
	if leaseID == "" {
		return
	}
	m.verifyMu.Lock()
	if cur, ok := m.verifiedLeases[leaseID]; !ok || cur {
		m.verifiedLeases[leaseID] = trusted
	}
	m.verifyMu.Unlock()
}

func (m *Manager) clearLeaseVerified(leaseID string) {
	if leaseID == "" {
		return
	}
	m.verifyMu.Lock()
	if cur, ok := m.verifiedLeases[leaseID]; ok && cur {
		delete(m.verifiedLeases, leaseID)
	}
	m.verifyMu.Unlock()
}

func (m *Manager) isLeaseConfirmed(leaseID string) bool {
	if leaseID == "" {
		return false
	}
	m.verifyMu.Lock()
	_, ok := m.verifiedLeases[leaseID]
	m.verifyMu.Unlock()
	return ok
}

func (m *Manager) consumeVerifiedTrusted(leaseID string) bool {
	if leaseID == "" {
		return false
	}
	m.verifyMu.Lock()
	v := m.verifiedLeases[leaseID]
	delete(m.verifiedLeases, leaseID)
	m.verifyMu.Unlock()
	return v
}

func (m *Manager) forgetVerified(leaseID string) {
	if leaseID == "" {
		return
	}
	m.verifyMu.Lock()
	delete(m.verifiedLeases, leaseID)
	m.verifyMu.Unlock()
}

func (m *Manager) now() time.Time { return m.nowFn().UTC() }

// Wait waits for any in-flight asynchronous agent runner dispatches (used in tests and shutdown).
func (m *Manager) Wait() { m.wg.Wait() }

// Start runs the periodic workflow_job reconciler until ctx is cancelled.
func (m *Manager) Start(ctx context.Context) {
	t := time.NewTicker(m.reconcileIn)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.ReconcileOnce(ctx)
		}
	}
}

// ---------- Profile Management (Org-scoped) ----------

func (m *Manager) CreateProfile(ctx context.Context, orgID string, p *core.RunnerProfile) error {
	if err := validateProfile(p); err != nil {
		return err
	}
	return m.st.Org(orgID).CreateRunnerProfile(ctx, p)
}

func (m *Manager) UpdateProfile(ctx context.Context, orgID string, p *core.RunnerProfile) error {
	if err := validateProfile(p); err != nil {
		return err
	}
	return m.st.Org(orgID).UpdateRunnerProfile(ctx, p)
}

func validateProfile(p *core.RunnerProfile) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("profile name is required: %w", core.ErrInvalid)
	}
	if len(p.MatchLabels) == 0 {
		return fmt.Errorf("at least one match_label is required: %w", core.ErrInvalid)
	}
	if p.ExecutionMode == "" {
		p.ExecutionMode = core.RunnerModeAuto
	}
	switch p.ExecutionMode {
	case core.RunnerModeAuto, core.RunnerModeSandbox, core.RunnerModeDedicatedCI, core.RunnerModeVM:
	default:
		return fmt.Errorf("invalid execution_mode %q: %w", p.ExecutionMode, core.ErrInvalid)
	}
	if p.Arch != "" && p.Arch != "amd64" && p.Arch != "arm64" {
		return fmt.Errorf("arch must be empty, amd64, or arm64: %w", core.ErrInvalid)
	}
	if p.CPUMilli <= 0 {
		p.CPUMilli = 2000
	}
	if p.MemoryMB <= 0 {
		p.MemoryMB = 2048
	}
	if p.TimeoutMinutes <= 0 {
		p.TimeoutMinutes = defaultJobTimeoutMinutes
	}
	if p.TimeoutMinutes > maxJobTimeoutMinutes {
		p.TimeoutMinutes = maxJobTimeoutMinutes
	}
	return nil
}

// ---------- Webhook Entry Point ----------

// HandleWorkflowJob satisfies github.Webhook.WorkflowJobs.
func (m *Manager) HandleWorkflowJob(ctx context.Context, orgID string, ev github.WorkflowJobEvent) error {
	// Every action waits for a "queued" delivery of the same job that is still recording it.
	recorded := m.recording.lock(orgID + "/" + strconv.FormatInt(ev.JobID, 10))
	if ev.Action == "queued" {
		return m.onJobQueued(ctx, orgID, ev, recorded)
	}
	recorded()
	switch ev.Action {
	case "in_progress":
		return m.onJobInProgress(ctx, orgID, ev)
	case "completed":
		return m.onJobCompleted(ctx, orgID, ev)
	default:
		return nil
	}
}

// onJobQueued records and places a job. recorded releases the lock that holds back the
// job's other webhooks, and is called before the slow placement.
func (m *Manager) onJobQueued(ctx context.Context, orgID string, ev github.WorkflowJobEvent, recorded func()) error {
	defer recorded()
	os := m.st.Org(orgID)

	// Idempotent against redelivered webhooks.
	if _, err := os.RunnerJobByGitHubID(ctx, ev.JobID); err == nil {
		return nil
	}

	profiles, err := os.ListRunnerProfiles(ctx)
	if err != nil {
		return err
	}
	profile := matchBestProfile(profiles, ev.Labels)
	if profile == nil {
		return nil // Not targeted at any Berth runner profile for this org.
	}

	// Hard Rule 7 security gate: block public repos and fork PRs unless explicitly allowed,
	// and always classify fork/PR origin so PR runs get read-only cache tokens and never reuse
	// warm same_org_hourly VMs.
	var origin github.WorkflowRunOrigin
	var originErr error
	if m.gh != nil {
		origin, originErr = m.runOrigin(ctx, ev.InstallationID, ev.RepoID, ev.RunID)
	}
	// With no GitHub client an origin can never be verified, so a public repository is
	// only served if its forks are too.
	fork := origin.IsFork && originErr == nil || m.gh == nil && !ev.IsPrivate
	if reason := rejection(profile, ev.IsPrivate, fork); reason != "" {
		return m.recordRejected(ctx, os, profile, ev, fork, reason)
	}
	isFork, isPR := origin.IsFork, origin.IsPR
	held := ""
	if originErr != nil {
		isFork, isPR, held = false, false, originUnverified
		m.log.Warn("cannot verify the origin of a runner job", "org", orgID, "gh_job", ev.JobID, "err", originErr)
	}

	job := &core.RunnerJob{
		ID:                   ids.New(ids.RunnerJob),
		OrgID:                orgID,
		ProfileID:            profile.ID,
		GitHubInstallationID: ev.InstallationID,
		GitHubRepoID:         ev.RepoID,
		GitHubRepoFullName:   ev.RepoFullName,
		GitHubRunID:          ev.RunID,
		GitHubJobID:          ev.JobID,
		HeadSHA:              ev.HeadSHA,
		IsPrivate:            ev.IsPrivate,
		IsForkPR:             isFork,
		IsPR:                 isPR,
		Labels:               ev.Labels,
		Status:               core.RunnerJobQueued,
		ExecutionMode:        profile.ExecutionMode,
		Error:                held,
		QueuedAt:             m.now(),
	}
	if held != "" {
		m.asked.Store(job.ID, m.pass.Load())
	}
	if err := os.CreateRunnerJob(ctx, job); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil // concurrent duplicate webhook delivery
		}
		return err
	}
	recorded()
	return m.place(ctx, orgID, job.ID)
}

func (m *Manager) recordRejected(ctx context.Context, os store.OrgStore, profile *core.RunnerProfile, ev github.WorkflowJobEvent, isFork bool, reason string) error {
	now := m.now()
	job := &core.RunnerJob{
		ID:                   ids.New(ids.RunnerJob),
		OrgID:                os.OrgID(),
		ProfileID:            profile.ID,
		GitHubInstallationID: ev.InstallationID,
		GitHubRepoID:         ev.RepoID,
		GitHubRepoFullName:   ev.RepoFullName,
		GitHubRunID:          ev.RunID,
		GitHubJobID:          ev.JobID,
		HeadSHA:              ev.HeadSHA,
		IsPrivate:            ev.IsPrivate,
		IsForkPR:             isFork,
		Labels:               ev.Labels,
		Status:               core.RunnerJobRejected,
		ExecutionMode:        profile.ExecutionMode,
		Error:                reason,
		QueuedAt:             now,
		FinishedAt:           now,
	}
	_ = os.CreateRunnerJob(ctx, job)
	m.log.Warn("github runner job rejected by security policy", "org", os.OrgID(), "repo", ev.RepoFullName, "gh_job", ev.JobID, "reason", reason)
	return nil
}

// place makes one attempt to give a queued job a runner. The webhook, the dispatcher and
// the reconciler all get here, so only one attempt per job runs at a time and it starts
// from the job as it is now.
func (m *Manager) place(ctx context.Context, orgID, jobID string) error {
	if _, busy := m.placing.LoadOrStore(jobID, true); busy {
		return nil
	}
	defer m.placing.Delete(jobID)
	job, err := m.st.Org(orgID).RunnerJob(ctx, jobID)
	if err != nil || !unplaced(job) {
		return err
	}
	profile, err := m.st.Org(orgID).RunnerProfile(ctx, job.ProfileID)
	if err != nil || !profile.Enabled {
		return err
	}
	if job.Error == originUnverified && (m.gh == nil || !m.verifyOrigin(ctx, profile, job, false)) {
		return nil
	}
	return m.scheduleJob(ctx, orgID, profile, job)
}

func unplaced(job *core.RunnerJob) bool {
	return job.Status == core.RunnerJobQueued && job.NodeID == "" && job.MachineID == "" && job.LeaseID == ""
}

// assign writes upd to a job that is still queued and unplaced. Otherwise the job ended or
// got a runner meanwhile, and the caller gives up what it made for it.
func (m *Manager) assign(ctx context.Context, orgID, jobID string, upd store.RunnerJobUpdate) (bool, error) {
	m.schedMu.Lock()
	defer m.schedMu.Unlock()
	job, err := m.st.Org(orgID).RunnerJob(ctx, jobID)
	if err != nil || !unplaced(job) {
		return false, err
	}
	if err := m.st.Org(orgID).UpdateRunnerJobState(ctx, jobID, upd); err != nil {
		return false, err
	}
	return true, nil
}

// wait records why a queued job has no runner yet.
func (m *Manager) wait(ctx context.Context, orgID, jobID, why string) {
	_, _ = m.assign(ctx, orgID, jobID, store.RunnerJobUpdate{Status: core.RunnerJobQueued, Error: &why})
}

// scheduleJob executes Berth's cost-first 3-tier placement ladder:
//  1. Tier 1a: free static/cluster node with gVisor sandbox (non-Docker jobs, 1-3s startup, $0)
//  2. Tier 1b: free dedicated CI-only static host (full Docker/Compose jobs, $0)
//  3. Tier 2a/2b: warm same_org_hourly VM (Vultr paid-hour reuse) or fresh elastic standalone VM
func (m *Manager) scheduleJob(ctx context.Context, orgID string, profile *core.RunnerProfile, job *core.RunnerJob) error {
	wantArch := resolveArch(profile.Arch, job.Labels)
	needDocker := profile.RequireDocker || hasDockerLabel(job.Labels) || profile.ExecutionMode == core.RunnerModeDedicatedCI || profile.ExecutionMode == core.RunnerModeVM

	// Tier 1a: free/static node in hardened gVisor sandbox mode (no Docker daemon needed).
	if !needDocker && (profile.ExecutionMode == core.RunnerModeAuto || profile.ExecutionMode == core.RunnerModeSandbox) {
		ok, err := m.tryDispatchStaticNode(ctx, orgID, profile, job, wantArch, false)
		if err != nil {
			m.log.Warn("tier-1a static sandbox runner dispatch failed, evaluating fallback", "job", job.ID, "err", err)
		} else if ok {
			return nil
		}
		if profile.ExecutionMode == core.RunnerModeSandbox {
			msg := "no free gVisor sandbox runner node available; waiting in queue"
			if err != nil {
				msg = "static sandbox runner dispatch failed: " + err.Error()
			}
			m.wait(ctx, orgID, job.ID, msg)
			return nil
		}
	}

	// Tier 1b: free dedicated CI-only static host (worker=false, ingress=false) for Docker/arbitrary toolchains.
	if profile.ExecutionMode == core.RunnerModeAuto || profile.ExecutionMode == core.RunnerModeDedicatedCI {
		ok, err := m.tryDispatchStaticNode(ctx, orgID, profile, job, wantArch, true)
		if err != nil {
			m.log.Warn("tier-1b dedicated CI static runner dispatch failed, evaluating elastic fallback", "job", job.ID, "err", err)
		} else if ok {
			return nil
		}
		if profile.ExecutionMode == core.RunnerModeDedicatedCI {
			msg := "no free dedicated CI static host available; waiting in queue"
			if err != nil {
				msg = "dedicated CI runner dispatch failed: " + err.Error()
			}
			m.wait(ctx, orgID, job.ID, msg)
			return nil
		}
	}

	// Tier 2: elastic cloud VM via unified machines.Manager (tries warm same_org_hourly VM first!).
	if m.machines == nil {
		msg := "no static runner capacity and elastic cloud pools are not configured"
		_, _ = m.assign(ctx, orgID, job.ID, store.RunnerJobUpdate{Status: core.RunnerJobFailed, Error: &msg})
		return nil
	}

	allowHourly := job.IsPrivate && !job.IsForkPR && !job.IsPR // same_org_hourly reuse is strictly for private, non-PR Org repos
	ttl := time.Duration(profile.TimeoutMinutes+15) * time.Minute
	acq, err := m.machines.Acquire(ctx, machines.AcquireRequest{
		Consumer:         "github_runner",
		ConsumerRef:      job.ID,
		OrgID:            orgID,
		BootstrapMode:    core.BootstrapStandaloneRunner,
		Role:             "runner",
		Arch:             wantArch,
		PoolIDs:          profile.PoolIDs,
		TTL:              ttl,
		AllowReuseHourly: allowHourly,
	})
	if err != nil {
		// Tier 3: respect Kill Switch / budget / capacity caps without crashing webhook processing.
		msg := "waiting for runner capacity: " + err.Error()
		m.wait(ctx, orgID, job.ID, msg)
		return nil
	}

	mode := core.RunnerModeVM
	tier := "elastic_vm"
	if acq.Reused {
		tier = "hourly_reuse"
	}
	emptyErr := ""
	ok, err := m.assign(ctx, orgID, job.ID, store.RunnerJobUpdate{
		Status:        core.RunnerJobProvisioning,
		ExecutionMode: &mode,
		TierUsed:      &tier,
		MachineID:     &acq.Machine.ID,
		LeaseID:       &acq.Lease.ID,
		Error:         &emptyErr,
	})
	if !ok {
		// The job ended or got a runner while the VM was being made.
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = m.machines.Release(relCtx, acq.Lease.ID, acq.Machine.ID, "assign_failed", false)
		if !acq.Reused {
			_ = m.machines.DeleteMachine(relCtx, acq.Machine.ID)
		}
	}
	return err
}

func (m *Manager) tryDispatchStaticNode(ctx context.Context, orgID string, profile *core.RunnerProfile, job *core.RunnerJob, arch string, dedicatedCI bool) (bool, error) {
	if m.sched == nil || m.agents == nil || m.gh == nil {
		return false, nil
	}
	cands, err := m.sched.RunnerNodes(ctx, scheduler.RunnerOpts{
		Arch:               arch,
		RequireDedicatedCI: dedicatedCI,
		RequireRunsc:       !dedicatedCI,
		MinFreeMB:          profile.MemoryMB,
	})
	if err != nil || len(cands) == 0 {
		return false, err
	}

	now := m.now()
	ttl := time.Duration(profile.TimeoutMinutes+10) * time.Minute
	var chosen *core.Node
	var lease *core.MachineLease

	// Atomically check maxPerNode and create the lease so concurrent jobs cannot oversubscribe a node.
	m.schedMu.Lock()
	txErr := m.st.Tx(ctx, func(tx store.Store) error {
		for i := range cands {
			n := cands[i].Node
			if dedicatedCI {
				if !m.agents.SupportsDedicatedCIRunner(n.ID) {
					continue
				}
			} else {
				if !m.agents.SupportsEphemeralRunner(n.ID) {
					continue
				}
			}
			activeLeases, err := tx.System().CountActiveLeasesByNode(ctx, n.ID, now)
			if err != nil || activeLeases >= m.maxPerNode {
				continue
			}
			l := &core.MachineLease{
				NodeID:      n.ID,
				MachineID:   n.MachineID,
				Consumer:    "github_runner",
				ConsumerRef: job.ID,
				OrgID:       orgID,
				AcquiredAt:  now,
				ExpiresAt:   now.Add(ttl),
			}
			if err := tx.System().CreateMachineLease(ctx, l); err != nil {
				return err
			}
			chosen = &n
			lease = l
			return nil
		}
		return nil
	})
	m.schedMu.Unlock()
	if txErr != nil {
		return false, txErr
	}
	if chosen == nil || lease == nil {
		return false, nil
	}

	jit, err := m.gh.GenerateRepoJITConfig(ctx, job.GitHubInstallationID, job.GitHubRepoID, runnerName(lease.ID), job.Labels)
	if err != nil {
		_ = m.st.System().ReleaseMachineLease(ctx, lease.ID, "jit_failed", m.now())
		return false, fmt.Errorf("generate jit config: %w", err)
	}

	execMode := core.RunnerModeSandbox
	agentMode := "sandbox"
	if dedicatedCI {
		execMode = core.RunnerModeDedicatedCI
		agentMode = "dedicated_ci"
	}
	tier := "static_free"
	if chosen.Ephemeral {
		tier = "elastic_node"
	}
	started := m.now()
	emptyErr := ""
	ok, err := m.assign(ctx, orgID, job.ID, store.RunnerJobUpdate{
		Status:        core.RunnerJobRunning,
		ExecutionMode: &execMode,
		TierUsed:      &tier,
		NodeID:        &chosen.ID,
		LeaseID:       &lease.ID,
		StartedAt:     &started,
		Error:         &emptyErr,
	})
	if !ok {
		_ = m.st.System().ReleaseMachineLease(ctx, lease.ID, "dispatch_failed", m.now())
		// A job that ended needs no other tier either.
		return err == nil, err
	}

	cacheURL, cacheTok := m.mintCacheCredentials(profile, job, lease.ID)
	cmd := &agentpb.PanelMessage{
		RequestId: ids.New("cmd"),
		Cmd: &agentpb.PanelMessage_RunEphemeralRunner{
			RunEphemeralRunner: &agentpb.RunEphemeralRunner{
				// The agent names the container after this. The job may be placed on the same node
				// again while another one still runs in this container.
				JobId:            lease.ID,
				OrgId:            orgID,
				Image:            profile.Image,
				EncodedJitConfig: jit.EncodedJITConfig,
				Mode:             agentMode,
				CpuMilli:         int32(profile.CPUMilli),
				MemoryMb:         int32(profile.MemoryMB),
				TimeoutSeconds:   int32(profile.TimeoutMinutes * 60),
				CacheUrl:         cacheURL,
				CacheToken:       cacheTok,
			},
		},
	}

	// Execute asynchronously so the GitHub webhook returns 202 promptly while the container runs.
	m.wg.Add(1)
	go func(nodeID, leaseID string) {
		defer m.wg.Done()
		runCtx, cancel := context.WithTimeout(context.Background(), ttl)
		defer cancel()
		// Cancelled between recording the placement and here: a stop command would have
		// found no container yet.
		if _, err := m.st.Org(orgID).RunnerJobByLease(runCtx, leaseID); errors.Is(err, core.ErrNotFound) {
			m.releaseIfHeld(runCtx, leaseID, "cancelled", false)
			return
		}
		res, sendErr := m.agents.Send(runCtx, nodeID, cmd)
		upd := store.RunnerJobUpdate{Status: core.RunnerJobCompleted}
		outcome := "completed"
		if sendErr != nil {
			msg := sendErr.Error()
			upd.Status = core.RunnerJobFailed
			upd.Error = &msg
			outcome = "failed"
		} else if res != nil {
			if rr := res.GetEphemeralRunner(); rr != nil {
				if rr.GetContainerId() != "" {
					cid := rr.GetContainerId()
					upd.ContainerID = &cid
				}
				if rr.GetExitCode() != 0 {
					msg := fmt.Sprintf("runner container exited with code %d", rr.GetExitCode())
					upd.Status = core.RunnerJobFailed
					upd.Error = &msg
					outcome = "failed"
				}
			}
			if !res.GetOk() {
				msg := res.GetError()
				upd.Status = core.RunnerJobFailed
				upd.Error = &msg
				outcome = "failed"
			}
		}
		if m.giveBack(runCtx, orgID, leaseID, outcome == "completed") {
			return
		}
		// GitHub may have given this container to another job meanwhile: finish whichever
		// job holds the lease now.
		cur, err := m.finish(runCtx, orgID, upd, func() (*core.RunnerJob, error) {
			return m.st.Org(orgID).RunnerJobByLease(runCtx, leaseID)
		})
		if err != nil {
			m.log.Warn("finish runner job failed", "lease", leaseID, "err", err)
			return
		}
		if cur != nil {
			m.release(runCtx, leaseID, cur.MachineID, outcome, outcome == "completed")
		} else if !m.releaseIfHeld(runCtx, leaseID, outcome, outcome == "completed") {
			return
		}
		m.dispatchQueuedJobs(runCtx)
	}(chosen.ID, lease.ID)

	return true, nil
}

func (m *Manager) onJobInProgress(ctx context.Context, orgID string, ev github.WorkflowJobEvent) error {
	unrecorded := m.verifyBeforeFollow(ctx, orgID, ev)
	m.schedMu.Lock()
	after, err := m.followLocked(ctx, orgID, ev, unrecorded)
	if err == nil {
		var job *core.RunnerJob
		job, err = m.st.Org(orgID).RunnerJobByGitHubID(ctx, ev.JobID)
		switch {
		case errors.Is(err, core.ErrNotFound):
			err = nil
		case err == nil && !job.Status.IsTerminal():
			upd := store.RunnerJobUpdate{Status: core.RunnerJobRunning}
			// Preserve the first start timestamp across repeated in_progress deliveries/reconciles.
			if job.StartedAt.IsZero() {
				now := m.now()
				upd.StartedAt = &now
			}
			err = m.st.Org(orgID).UpdateRunnerJobState(ctx, job.ID, upd)
		}
	}
	m.schedMu.Unlock()
	if m.cleanUp(ctx, orgID, after) {
		m.dispatchQueuedJobs(ctx)
	}
	return err
}

func (m *Manager) onJobCompleted(ctx context.Context, orgID string, ev github.WorkflowJobEvent) error {
	unrecorded := m.verifyBeforeFollow(ctx, orgID, ev)
	var after runnerCleanup
	err := m.finishJob(ctx, orgID, ev.Conclusion, func() (*core.RunnerJob, error) {
		var err error
		if after, err = m.followLocked(ctx, orgID, ev, unrecorded); err != nil {
			return nil, err
		}
		return m.st.Org(orgID).RunnerJobByGitHubID(ctx, ev.JobID)
	})
	if m.cleanUp(ctx, orgID, after) {
		m.dispatchQueuedJobs(ctx)
	}
	return err
}

// finish moves the job pick returns to the state in upd, once. pick runs under schedMu so
// the placement it sees cannot move before the job is finished. A nil job means there was
// nothing left to finish.
func (m *Manager) finish(ctx context.Context, orgID string, upd store.RunnerJobUpdate, pick func() (*core.RunnerJob, error)) (*core.RunnerJob, error) {
	m.schedMu.Lock()
	defer m.schedMu.Unlock()
	cur, err := pick()
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil || cur == nil || cur.Status.IsTerminal() {
		return nil, err
	}
	now := m.now()
	billSec := 0
	if !cur.StartedAt.IsZero() {
		billSec = max(int(now.Sub(cur.StartedAt).Seconds()), 0)
	}
	upd.FinishedAt, upd.BillableSeconds = &now, &billSec
	if err := m.st.Org(orgID).UpdateRunnerJobState(ctx, cur.ID, upd); err != nil {
		return nil, err
	}
	m.asked.Delete(cur.ID)
	delete(m.notRun, cur.ID)
	return cur, nil
}

// finishJob applies a GitHub conclusion to the picked job and gives up its runner.
func (m *Manager) finishJob(ctx context.Context, orgID, conclusion string, pick func() (*core.RunnerJob, error)) error {
	st := core.RunnerJobCompleted
	outcome := "completed"
	switch strings.ToLower(conclusion) {
	case "cancelled":
		st = core.RunnerJobCancelled
		outcome = "cancelled"
	case "failure", "timed_out":
		st = core.RunnerJobFailed
		outcome = "failed"
	}
	cur, err := m.finish(ctx, orgID, store.RunnerJobUpdate{Status: st}, pick)
	if err != nil || cur == nil {
		return err
	}
	m.releaseFinished(ctx, cur, outcome)
	m.dispatchQueuedJobs(ctx)
	return nil
}

func (m *Manager) releaseFinished(ctx context.Context, cur *core.RunnerJob, outcome string) {
	if cur.LeaseID == "" && cur.MachineID == "" {
		return
	}
	// Fail-closed standalone runner VM reuse: keep a same_org_hourly VM warm ONLY when GitHub
	// positively confirmed (webhook or GetWorkflowJob with matching RunnerName) that a trusted job
	// ran on this lease and was not cancelled.
	destroyStandalone := outcome == "cancelled"
	if cur.MachineID != "" && cur.NodeID == "" {
		if !m.consumeVerifiedTrusted(cur.LeaseID) || !trustedJob(cur) {
			destroyStandalone = true
		}
	} else {
		m.forgetVerified(cur.LeaseID)
	}
	if destroyStandalone && cur.LeaseID != "" && m.cache != nil {
		m.cache.Demote(cur.LeaseID)
	}
	if destroyStandalone && cur.MachineID != "" {
		_ = m.st.Tx(ctx, func(tx store.Store) error {
			return singleUse(ctx, tx, cur.MachineID)
		})
	}
	m.release(ctx, cur.LeaseID, cur.MachineID, outcome, outcome != "cancelled")
	if destroyStandalone && cur.MachineID != "" && m.machines != nil {
		if inst, err := m.st.System().Machine(ctx, cur.MachineID); err == nil && inst.BootstrapMode == core.BootstrapStandaloneRunner && !inst.State.IsTerminal() {
			_ = m.machines.DeleteMachine(ctx, cur.MachineID)
		}
	}
}

func (m *Manager) release(ctx context.Context, leaseID, machineID, outcome string, completed bool) {
	if m.machines != nil {
		_ = m.machines.Release(ctx, leaseID, machineID, outcome, completed)
	} else if leaseID != "" {
		_ = m.st.System().ReleaseMachineLease(ctx, leaseID, outcome, m.now())
	}
}

// releaseIfHeld releases a lease no job holds any more. A released one is left alone, so
// its machine is not counted or destroyed twice.
func (m *Manager) releaseIfHeld(ctx context.Context, leaseID, outcome string, completed bool) bool {
	lease, err := m.st.System().MachineLease(ctx, leaseID)
	if err != nil || !lease.ReleasedAt.IsZero() {
		m.forgetVerified(leaseID)
		return false
	}
	destroyStandalone := false
	if lease.NodeID == "" && lease.MachineID != "" {
		if !completed || outcome == "cancelled" || !m.consumeVerifiedTrusted(leaseID) {
			destroyStandalone = true
		}
	} else {
		m.forgetVerified(leaseID)
	}
	if destroyStandalone && lease.MachineID != "" {
		if m.cache != nil {
			m.cache.Demote(lease.ID)
		}
		_ = m.st.Tx(ctx, func(tx store.Store) error {
			return singleUse(ctx, tx, lease.MachineID)
		})
	}
	m.release(ctx, lease.ID, lease.MachineID, outcome, completed)
	if destroyStandalone && lease.MachineID != "" && m.machines != nil {
		if inst, err := m.st.System().Machine(ctx, lease.MachineID); err == nil && inst.BootstrapMode == core.BootstrapStandaloneRunner && !inst.State.IsTerminal() {
			_ = m.machines.DeleteMachine(ctx, lease.MachineID)
		}
	}
	return true
}

// CancelJob explicitly cancels a queued/running runner job for orgID.
func (m *Manager) CancelJob(ctx context.Context, orgID, jobID string) error {
	cur, err := m.finish(ctx, orgID, store.RunnerJobUpdate{Status: core.RunnerJobCancelled}, func() (*core.RunnerJob, error) {
		return m.st.Org(orgID).RunnerJob(ctx, jobID)
	})
	if err != nil {
		return err
	}
	if cur == nil {
		_, err := m.st.Org(orgID).RunnerJob(ctx, jobID)
		return err
	}
	m.stopContainer(ctx, orgID, cur.NodeID, cur.LeaseID)
	m.releaseFinished(ctx, cur, "cancelled")
	m.dispatchQueuedJobs(ctx)
	return nil
}

// stopContainer stops the runner container of a lease.
func (m *Manager) stopContainer(ctx context.Context, orgID, nodeID, leaseID string) {
	if nodeID == "" || m.agents == nil {
		return
	}
	names := []string{leaseID}
	// Earlier releases named the container after the job its runner was made for. One that runs
	// since before this panel started may be such a container.
	if lease, err := m.st.System().MachineLease(ctx, leaseID); err == nil && lease.OrgID == orgID && lease.AcquiredAt.Before(m.started) {
		names = append(names, lease.ConsumerRef)
	}
	for _, name := range names {
		_, _ = m.agents.Send(ctx, nodeID, &agentpb.PanelMessage{
			RequestId: ids.New("cmd"),
			Cmd: &agentpb.PanelMessage_StopEphemeralRunner{
				StopEphemeralRunner: &agentpb.StopEphemeralRunner{JobId: name, OrgId: orgID},
			},
		})
	}
}

// ---------- Standalone VM Callbacks (Bootstrap / Claim / Complete) ----------

// BootstrapJobForMachine implements machines.StandaloneBootstrapHook: when a freshly booted
// standalone_runner VM redeems its one-time bootstrap_token, this mints the GitHub JIT config
// for the assigned job on demand (so JIT secrets never enter cloud-init metadata).
func (m *Manager) BootstrapJobForMachine(ctx context.Context, inst *core.MachineInstance) (*machines.StandaloneJobPayload, error) {
	if inst == nil || inst.ID == "" {
		return nil, core.ErrNotFound
	}
	target, err := m.st.System().RunnerJobByMachineID(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	return m.prepareStandalonePayload(ctx, target)
}

// ClaimResponse instructs a same_org_hourly standalone runner VM what to do next.
type ClaimResponse struct {
	Action string                         `json:"action"` // "run" | "wait" | "shutdown"
	Job    *machines.StandaloneJobPayload `json:"job,omitempty"`
}

// ClaimJobForMachine handles POST /api/v1/internal/runner/claim from a warm standalone VM.
// Only same_org_hourly VMs bound to a single Org ever claim follow-up jobs, and they shut down
// cleanly 5 minutes before the next billable hour boundary.
func (m *Manager) ClaimJobForMachine(ctx context.Context, runnerToken string) (*ClaimResponse, error) {
	if m.machines == nil {
		return nil, errors.New("ghrunner: machines manager not configured")
	}
	inst, err := m.machines.AuthenticateRunnerMachine(ctx, runnerToken)
	if err != nil {
		return nil, err
	}
	// Ephemeral single-job VMs never claim a second job.
	if inst.ReusePolicy != core.ReuseSameOrgHourly || inst.BoundOrgID == "" {
		_ = m.machines.DeleteMachine(ctx, inst.ID)
		return &ClaimResponse{Action: "shutdown"}, nil
	}
	// Check if a job for THIS bound org has been assigned to this warm VM.
	if job, err := m.st.System().NextClaimableRunnerJob(ctx, inst.BoundOrgID, inst.ID); err == nil {
		payload, perr := m.prepareStandalonePayload(ctx, job)
		if perr != nil {
			return nil, perr
		}
		return &ClaimResponse{Action: "run", Job: payload}, nil
	}
	// No job waiting right now: stay warm only while inside the paid hourly window.
	if machines.ShouldKeepHourlyWarm(*inst, m.now()) {
		return &ClaimResponse{Action: "wait"}, nil
	}
	_ = m.machines.DeleteMachine(ctx, inst.ID)
	return &ClaimResponse{Action: "shutdown"}, nil
}

// CompleteJobFromMachine handles POST /api/v1/internal/runner/complete from a standalone VM.
// The job is the one now placed on the VM: GitHub may have given its runner to another job
// than the one it was made for. runner is what the VM was given with it (prepareStandalonePayload).
func (m *Manager) CompleteJobFromMachine(ctx context.Context, runnerToken, runner, status string) error {
	if m.machines == nil {
		return errors.New("ghrunner: machines manager not configured")
	}
	inst, err := m.machines.AuthenticateRunnerMachine(ctx, runnerToken)
	if err != nil {
		return err
	}
	on, err := m.st.System().RunnerJobByMachineID(ctx, inst.ID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	orgID := on.OrgID
	if inst.BoundOrgID != "" && inst.BoundOrgID != orgID {
		return core.ErrNotFound
	}
	conclusion := "success"
	if strings.EqualFold(status, "failed") {
		conclusion = "failure"
	} else if strings.EqualFold(status, "cancelled") {
		conclusion = "cancelled"
	}
	if lease, err := m.st.System().MachineLease(ctx, on.LeaseID); err == nil && isRunner(runner, lease) && m.giveBack(ctx, orgID, lease.ID, conclusion == "success") {
		return nil
	}
	return m.finishJob(ctx, orgID, conclusion, func() (*core.RunnerJob, error) {
		job, err := m.st.Org(orgID).RunnerJob(ctx, on.ID)
		if err != nil || job.MachineID != inst.ID {
			return nil, err
		}
		// A late or repeated report of an earlier runner must not finish what a warm VM was
		// given next.
		lease, err := m.st.System().MachineLease(ctx, job.LeaseID)
		if err != nil || !isRunner(runner, lease) {
			return nil, err
		}
		return job, nil
	})
}

// isRunner reports whether a VM means the runner of lease by name. A VM that got its runner from
// an earlier release names the job it was made for.
func isRunner(name string, lease *core.MachineLease) bool {
	if strings.HasPrefix(name, ids.MachineLease+"_") {
		return name == lease.ID
	}
	return name == lease.ConsumerRef
}

func (m *Manager) prepareStandalonePayload(ctx context.Context, job *core.RunnerJob) (*machines.StandaloneJobPayload, error) {
	if m.gh == nil {
		return nil, errors.New("ghrunner: github client not configured")
	}
	prof, _ := m.st.Org(job.OrgID).RunnerProfile(ctx, job.ProfileID)
	lease, err := m.st.System().MachineLease(ctx, job.LeaseID)
	if err != nil {
		return nil, err
	}
	jit, err := m.gh.GenerateRepoJITConfig(ctx, job.GitHubInstallationID, job.GitHubRepoID, runnerName(lease.ID), job.Labels)
	if err != nil {
		return nil, err
	}
	if err := m.startOnVM(ctx, job); err != nil {
		return nil, err
	}
	timeoutSec := defaultJobTimeoutMinutes * 60
	if prof != nil && prof.TimeoutMinutes > 0 {
		timeoutSec = prof.TimeoutMinutes * 60
	}
	cacheURL, cacheTok := m.mintCacheCredentials(prof, job, lease.ID)
	return &machines.StandaloneJobPayload{
		// The VM sends this back with its report. It has to name the runner: the same job can be
		// placed on this VM twice.
		JobID:            lease.ID,
		EncodedJITConfig: jit.EncodedJITConfig,
		CacheURL:         cacheURL,
		CacheToken:       cacheTok,
		TimeoutSeconds:   timeoutSec,
		RepoFullName:     job.GitHubRepoFullName,
	}, nil
}

// startOnVM marks job running unless it ended or moved while its runner was being made.
func (m *Manager) startOnVM(ctx context.Context, job *core.RunnerJob) error {
	m.schedMu.Lock()
	defer m.schedMu.Unlock()
	cur, err := m.st.Org(job.OrgID).RunnerJob(ctx, job.ID)
	if err != nil {
		return err
	}
	if cur.Status.IsTerminal() || cur.LeaseID != job.LeaseID {
		return fmt.Errorf("runner job %s left this runner: %w", job.ID, core.ErrConflict)
	}
	now := m.now()
	return m.st.Org(job.OrgID).UpdateRunnerJobState(ctx, job.ID, store.RunnerJobUpdate{
		Status:    core.RunnerJobRunning,
		StartedAt: &now,
	})
}

func (m *Manager) mintCacheCredentials(profile *core.RunnerProfile, job *core.RunnerJob, leaseID string) (string, string) {
	if m.cache == nil || profile == nil || !profile.CacheEnabled || m.panelURL == nil {
		return "", ""
	}
	base := strings.TrimRight(m.panelURL(), "/")
	if base == "" {
		return "", ""
	}
	// Fail-closed: runner cache tokens start read-only until GitHub positively confirms
	// via webhook or reconciler that a trusted job is running on leaseID (Promote).
	ttl := time.Duration(max(profile.TimeoutMinutes, defaultJobTimeoutMinutes))*time.Minute + runnerTokenSlack
	tok := m.cache.MintRunnerToken(job.OrgID, job.GitHubRepoID, leaseID, true, m.now().Add(ttl))
	return base + "/api/v1/internal/runner/cache/", tok
}

// dispatchQueuedJobs retries scheduling for queued jobs once capacity opens up or a kill switch clears.
func (m *Manager) dispatchQueuedJobs(ctx context.Context) {
	active, err := m.st.System().ActiveRunnerJobs(ctx, 50)
	if err != nil {
		return
	}
	for _, j := range active {
		if unplaced(&j) {
			_ = m.place(ctx, j.OrgID, j.ID)
		}
	}
}

// ReconcileOnce checks active non-terminal jobs against GitHub to recover from missed webhooks
// and re-dispatches queued jobs as capacity becomes available.
func (m *Manager) ReconcileOnce(ctx context.Context) {
	m.pass.Add(1)
	active, err := m.st.System().ActiveRunnerJobs(ctx, 200)
	if err != nil {
		return
	}
	for i := range active {
		j := active[i]
		if m.gh != nil {
			// A missed webhook is replayed from what GitHub says now, the runner it used included.
			if det, err := m.gh.GetWorkflowJob(ctx, j.GitHubInstallationID, j.GitHubRepoID, j.GitHubJobID); err == nil {
				ev := github.WorkflowJobEvent{
					InstallationID: j.GitHubInstallationID, RepoID: j.GitHubRepoID, RepoFullName: j.GitHubRepoFullName, IsPrivate: j.IsPrivate,
					RunID: j.GitHubRunID, JobID: j.GitHubJobID, HeadSHA: j.HeadSHA, Labels: j.Labels, Conclusion: det.Conclusion, RunnerName: det.RunnerName,
				}
				if strings.EqualFold(det.Status, "completed") {
					ev.Action = "completed"
					_ = m.onJobCompleted(ctx, j.OrgID, ev)
					continue
				}
				if lease, ours := runnerLease(det.RunnerName); ours && (lease != j.LeaseID || !m.isLeaseConfirmed(lease)) {
					ev.Action = "in_progress"
					_ = m.onJobInProgress(ctx, j.OrgID, ev)
					continue
				}
			}
		}
		if unplaced(&j) {
			_ = m.place(ctx, j.OrgID, j.ID)
		}
	}
}

// ---------- Label & Architecture Helpers ----------

func matchBestProfile(profiles []core.RunnerProfile, jobLabels []string) *core.RunnerProfile {
	have := map[string]bool{}
	for _, l := range jobLabels {
		have[strings.ToLower(strings.TrimSpace(l))] = true
	}
	var best *core.RunnerProfile
	for i := range profiles {
		p := &profiles[i]
		if !p.Enabled || len(p.MatchLabels) == 0 {
			continue
		}
		ok := true
		for _, want := range p.MatchLabels {
			if !have[strings.ToLower(strings.TrimSpace(want))] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if best == nil || len(p.MatchLabels) > len(best.MatchLabels) {
			best = p
		}
	}
	return best
}

func hasDockerLabel(labels []string) bool {
	for _, l := range labels {
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "docker", "compose", "docker-compose", "dind", "vm", "full", "testcontainers":
			return true
		}
	}
	return false
}

func resolveArch(profileArch string, labels []string) string {
	for _, l := range labels {
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "arm64", "aarch64":
			return "arm64"
		case "x64", "amd64", "x86_64":
			return "amd64"
		}
	}
	return profileArch
}
