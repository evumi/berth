package cron

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/cronexpr"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

// Target is a job's target as the API shows and takes it.
type Target struct {
	Kind    string   `json:"kind"`
	Command []string `json:"command,omitempty"`
	Method  string   `json:"method,omitempty"`
	Path    string   `json:"path,omitempty"`
}

// Job is the API view of a job in one environment (docs/API.md "Cron").
type Job struct {
	ID             string     `json:"id"`
	ProjectID      string     `json:"project_id"`
	ServiceID      string     `json:"service_id"`
	ServiceName    string     `json:"service_name"`
	Name           string     `json:"name"`
	Schedule       string     `json:"schedule"`
	Target         Target     `json:"target"`
	TimeoutSeconds int        `json:"timeout_seconds"`
	Previews       bool       `json:"previews"`
	Enabled        bool       `json:"enabled"`
	Source         string     `json:"source"`
	EnvironmentID  string     `json:"environment_id"`
	NextRunAt      *time.Time `json:"next_run_at,omitempty"`
	PausedReason   string     `json:"paused_reason"`
	LastRun        *Run       `json:"last_run"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// Run is the API view of a run.
type Run struct {
	ID              string    `json:"id"`
	JobID           string    `json:"job_id"`
	JobName         string    `json:"job_name"`
	ServiceID       string    `json:"service_id"`
	EnvironmentID   string    `json:"environment_id"`
	Trigger         string    `json:"trigger"`
	Status          string    `json:"status"`
	ScheduledAt     time.Time `json:"scheduled_at"`
	StartedAt       time.Time `json:"started_at"`
	FinishedAt      time.Time `json:"finished_at"`
	DurationMS      int64     `json:"duration_ms"`
	ExitCode        *int      `json:"exit_code"`
	HTTPStatus      *int      `json:"http_status"`
	Error           string    `json:"error"`
	NodeID          string    `json:"node_id"`
	ExecutionKind   string    `json:"execution_kind"`
	DeploymentID    string    `json:"deployment_id"`
	TimeoutSeconds  int       `json:"timeout_seconds"`
	CancelRequested bool      `json:"cancel_requested"`
	TriggeredBy     string    `json:"triggered_by"`
	LogsPruned      bool      `json:"logs_pruned"`
}

func runView(r *store.CronRun) *Run {
	v := &Run{ID: r.ID, JobID: r.JobID, JobName: r.JobName, ServiceID: r.ServiceID, EnvironmentID: r.EnvironmentID,
		Trigger: r.Trigger, Status: r.Status, ScheduledAt: r.ScheduledAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		ExitCode: r.ExitCode, HTTPStatus: r.HTTPStatus, Error: r.Error, NodeID: r.NodeID, TriggeredBy: r.TriggeredBy,
		LogsPruned: r.LogsPruned, ExecutionKind: r.ExecutionKind, DeploymentID: r.DeploymentID, TimeoutSeconds: r.TimeoutSeconds, CancelRequested: r.CancelRequested}
	if !r.StartedAt.IsZero() && !r.FinishedAt.IsZero() {
		v.DurationMS = r.FinishedAt.Sub(r.StartedAt).Milliseconds()
	}
	return v
}

func targetOf(c berthjson.Cron) Target {
	if c.Kind == berthjson.KindHTTP {
		return Target{Kind: c.Kind, Method: c.Method, Path: c.Path}
	}
	return Target{Kind: c.Kind, Command: slices.Clone(c.Command)}
}

// environment resolves envID (default: production) to an environment of the project.
func environment(ctx context.Context, os store.OrgStore, projectID, envID string) (*core.Environment, error) {
	return capabilityscope.Resolve(ctx, os, projectID, envID)
}

func (m *Manager) view(ctx context.Context, st *projectState, j *store.CronJob, env *core.Environment) Job {
	v := Job{ID: j.ID, ProjectID: j.ProjectID, ServiceID: j.ServiceID, Name: j.Name, Schedule: j.Schedule, Target: targetOf(j.Cron),
		TimeoutSeconds: j.TimeoutSeconds, Previews: j.Previews, Enabled: j.Enabled, Source: j.Source, EnvironmentID: j.EnvironmentID,
		CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt}
	if s := st.services[j.ServiceID]; s != nil {
		v.ServiceName = s.Name
	}
	if target, _ := st.targetForScope(ctx, j, env); target != nil {
		env = target
	}
	v.PausedReason, _ = st.paused(ctx, j, env)
	if v.PausedReason == "" {
		if sched, err := cronexpr.Parse(j.Schedule); err == nil {
			if n := sched.Next(m.now()); !n.IsZero() {
				v.NextRunAt = &n
			}
		}
	}
	runEnv := env.ID
	if env.Kind == core.EnvPreview {
		runEnv = ""
	}
	if runs, err := st.os.CronRuns(ctx, j.ID, runEnv, 1); err == nil && len(runs) == 1 {
		v.LastRun = runView(&runs[0])
	}
	return v
}

// Jobs lists the jobs that apply to the environment (default production).
func (m *Manager) Jobs(ctx context.Context, orgID, projectID, envID string) ([]Job, error) {
	st, jobs, err := m.loadProject(ctx, orgID, projectID)
	if err != nil {
		return nil, err
	}
	env, err := environment(ctx, st.os, projectID, envID)
	if err != nil {
		return nil, err
	}
	out := []Job{}
	for i := range jobs {
		j := &jobs[i]
		if env.Kind == core.EnvPreview && !j.Previews {
			continue
		}
		applies := j.EnvironmentID == env.ID || (j.EnvironmentID == "" && (env.Kind == core.EnvProduction || j.Previews))
		if !applies {
			continue
		}
		out = append(out, m.view(ctx, st, j, env))
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].ServiceName != out[b].ServiceName {
			return out[a].ServiceName < out[b].ServiceName
		}
		return out[a].Name < out[b].Name
	})
	return out, nil
}

// JobInput is a create or (with nil fields kept) an update.
type JobInput struct {
	EnvironmentID  string  `json:"environment_id"`
	ServiceID      string  `json:"service_id"`
	Name           *string `json:"name"`
	Schedule       *string `json:"schedule"`
	Target         *Target `json:"target"`
	TimeoutSeconds *int    `json:"timeout_seconds"`
	Previews       *bool   `json:"previews"`
	Enabled        *bool   `json:"enabled"`
}

func apply(c *berthjson.Cron, enabled *bool, in JobInput) (changed []string) {
	if in.Name != nil {
		c.Name, changed = *in.Name, append(changed, "name")
	}
	if in.Schedule != nil {
		c.Schedule, changed = *in.Schedule, append(changed, "schedule")
	}
	if in.Target != nil {
		t := *in.Target
		kindChanged := t.Kind != c.Kind
		c.Kind, c.Command, c.Method, c.Path = t.Kind, t.Command, t.Method, t.Path
		if kindChanged && in.TimeoutSeconds == nil {
			c.TimeoutSeconds = 0 // the new kind's default
		}
		changed = append(changed, "target")
	}
	if in.TimeoutSeconds != nil {
		c.TimeoutSeconds, changed = *in.TimeoutSeconds, append(changed, "timeout_seconds")
	}
	if in.Previews != nil {
		c.Previews, changed = *in.Previews, append(changed, "previews")
	}
	if in.Enabled != nil {
		*enabled, changed = *in.Enabled, append(changed, "enabled")
	}
	return changed
}

// validate maps berthjson's field errors to the API's names.
func validate(c *berthjson.Cron) error {
	if c.Kind == "" {
		return invalid("target.kind", "target.kind must be command or http")
	}
	if err := berthjson.Validate(c, ""); err != nil {
		if fe, ok := errors.AsType[*berthjson.FieldError](err); ok {
			f := fe.Field
			switch {
			case f == "kind", f == "path", f == "method", strings.HasPrefix(f, "command"):
				f = "target." + f
			case f == "timeout":
				f = "timeout_seconds"
			}
			return invalid(f, fe.Msg)
		}
		return invalid("", err.Error())
	}
	return nil
}

func (m *Manager) requireEnabled(ctx context.Context, os store.OrgStore, projectID string) error {
	caps, err := os.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return err
	}
	if !slices.Contains(caps, core.CapabilityCron) {
		return ErrDisabled
	}
	return nil
}

func (m *Manager) checkService(ctx context.Context, os store.OrgStore, projectID string, c *berthjson.Cron, svcID string) (*core.Service, error) {
	svc, err := os.Service(ctx, svcID)
	if err != nil || svc.ProjectID != projectID || svc.Deleting || svc.Platform != "" {
		return nil, invalid("service_id", "no such service in this project")
	}
	svc.Defaults()
	if c.Kind == berthjson.KindCommand && svc.Stateful && len(svc.Volumes) > 0 {
		return nil, errStateful
	}
	if c.Kind == berthjson.KindHTTP && svc.Port <= 0 {
		return nil, invalid("target.kind", "the service has no port, so it cannot receive HTTP jobs; use a command job")
	}
	return svc, nil
}

// CreateJob adds a UI job.
func (m *Manager) CreateJob(ctx context.Context, orgID, projectID string, in JobInput, by string) (*Job, error) {
	os := m.Store.Org(orgID)
	if _, err := os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	if err := m.requireEnabled(ctx, os, projectID); err != nil {
		return nil, err
	}
	if in.Name == nil || in.Schedule == nil || in.Target == nil {
		switch {
		case in.Name == nil:
			return nil, invalid("name", "name is required")
		case in.Schedule == nil:
			return nil, invalid("schedule", "schedule is required")
		}
		return nil, invalid("target", "target is required")
	}
	var c berthjson.Cron
	enabled := true
	apply(&c, &enabled, in)
	if err := validate(&c); err != nil {
		return nil, err
	}
	if in.ServiceID == "" {
		return nil, invalid("service_id", "service_id is required")
	}
	if _, err := m.checkService(ctx, os, projectID, &c, in.ServiceID); err != nil {
		return nil, err
	}
	jobs, err := os.CronJobs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if countForQuota(ctx, os, projectID, jobs) >= MaxJobsPerProject {
		return nil, errQuota
	}
	scope, err := environment(ctx, os, projectID, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	c.Previews = scope.Kind == core.EnvPreview
	j := &store.CronJob{EnvironmentID: scope.ID, ProjectID: projectID, ServiceID: in.ServiceID, Source: berthjson.SourceUI, Cron: c, Enabled: enabled,
		CreatedBy: by, CreatedAt: m.now(), UpdatedAt: m.now()}
	if err := os.CreateCronJob(ctx, j); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, &Error{Status: 409, Code: "conflict", Field: "name", Message: "the service already has a job with this name"}
		}
		return nil, err
	}
	return m.jobView(ctx, orgID, projectID, j.ID, "")
}

// countForQuota counts UI jobs and production's file jobs.
func countForQuota(ctx context.Context, os store.OrgStore, projectID string, jobs []store.CronJob) int {
	prod, _ := environment(ctx, os, projectID, "")
	n := 0
	for _, j := range jobs {
		if j.EnvironmentID == "" || j.EnvironmentID == "env_resources_"+projectID || prod != nil && j.EnvironmentID == prod.ID {
			n++
		}
	}
	return n
}

func (m *Manager) jobView(ctx context.Context, orgID, projectID, jobID, envID string) (*Job, error) {
	st, _, err := m.loadProject(ctx, orgID, projectID)
	if err != nil {
		return nil, err
	}
	j, err := st.os.CronJob(ctx, jobID)
	if err != nil || j.ProjectID != projectID {
		return nil, &Error{Status: 404, Code: "not_found", Message: "job not found"}
	}
	if envID == "" {
		envID = j.EnvironmentID
	}
	env, err := environment(ctx, st.os, projectID, envID)
	if err != nil {
		return nil, err
	}
	v := m.view(ctx, st, j, env)
	return &v, nil
}

func (m *Manager) loadJob(ctx context.Context, os store.OrgStore, projectID, jobID string) (*store.CronJob, error) {
	j, err := os.CronJob(ctx, jobID)
	if err != nil || j.ProjectID != projectID {
		return nil, &Error{Status: 404, Code: "not_found", Message: "job not found"}
	}
	return j, nil
}

// UpdateJob changes a UI job; it returns the changed field names (audit).
func (m *Manager) UpdateJob(ctx context.Context, orgID, projectID, jobID string, in JobInput) (*Job, []string, error) {
	os := m.Store.Org(orgID)
	if err := m.requireEnabled(ctx, os, projectID); err != nil {
		return nil, nil, err
	}
	j, err := m.loadJob(ctx, os, projectID, jobID)
	if err != nil {
		return nil, nil, err
	}
	if j.Source != berthjson.SourceUI {
		return nil, nil, ErrReadOnly
	}
	before := j.Cron
	changed := apply(&j.Cron, &j.Enabled, in)
	scope, err := environment(ctx, os, projectID, j.EnvironmentID)
	if err != nil {
		return nil, nil, err
	}
	j.Previews = scope.Kind == core.EnvPreview
	if err := validate(&j.Cron); err != nil {
		return nil, nil, err
	}
	if _, err := m.checkService(ctx, os, projectID, &j.Cron, j.ServiceID); err != nil {
		return nil, nil, err
	}
	j.UpdatedAt = m.now()
	if err := os.UpdateCronJob(ctx, j); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, nil, &Error{Status: 409, Code: "conflict", Field: "name", Message: "the service already has a job with this name"}
		}
		return nil, nil, err
	}
	if before.Schedule != j.Schedule || slices.Contains(changed, "enabled") {
		_ = os.DeleteCronCursors(ctx, j.ID) // a new schedule starts now, nothing is caught up
	}
	v, err := m.jobView(ctx, orgID, projectID, j.ID, "")
	return v, changed, err
}

// DeleteJob removes a UI job and its runs (a running run is cancelled).
func (m *Manager) DeleteJob(ctx context.Context, orgID, projectID, jobID string) error {
	os := m.Store.Org(orgID)
	if err := m.requireEnabled(ctx, os, projectID); err != nil {
		return err
	}
	j, err := m.loadJob(ctx, os, projectID, jobID)
	if err != nil {
		return err
	}
	if j.Source != berthjson.SourceUI {
		return ErrReadOnly
	}
	m.cancelWhere(func(a *activeRun) bool { return a.job == j.ID }, "the job was deleted", 0)
	return os.DeleteCronJob(ctx, j.ID)
}

// RunNow queues a manual run of the job in the environment (default: production, or the file
// job's own environment).
func (m *Manager) RunNow(ctx context.Context, orgID, projectID, jobID, envID, by string) (*Run, error) {
	st, _, err := m.loadProject(ctx, orgID, projectID)
	if err != nil {
		return nil, err
	}
	if !st.enabled {
		return nil, ErrDisabled
	}
	j, err := m.loadJob(ctx, st.os, projectID, jobID)
	if err != nil {
		return nil, err
	}
	if envID == "" {
		envID = j.EnvironmentID
	}
	env, err := environment(ctx, st.os, projectID, envID)
	if err != nil {
		return nil, err
	}
	target, err := st.targetForScope(ctx, j, env)
	if err != nil {
		return nil, err
	}
	if target != nil {
		env = target
	}
	if !slices.ContainsFunc(st.envsOf(ctx, j), func(t evalTarget) bool { return t.env.ID == env.ID }) {
		return nil, conflict("this job does not run in that environment")
	}
	why, err := st.paused(ctx, j, env)
	if err != nil {
		return nil, err
	}
	switch why {
	case "", PausedDisabled:
	case PausedNoDeploy:
		return nil, conflict("the service has no running deployment in this environment")
	case PausedStateful:
		return nil, conflict(errStateful.Message)
	case PausedNoPort:
		return nil, conflict("the service has no port, so it cannot receive HTTP jobs")
	case PausedService:
		return nil, conflict("the service is paused; resume it first")
	default:
		return nil, conflict("the job cannot run now: " + why)
	}
	if prev, err := st.os.UnfinishedCronRun(ctx, j.ID, env.ID); err == nil {
		return nil, conflict("a run of this job is already " + prev.Status + " (" + prev.ID + ")")
	}
	r := &store.CronRun{JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual, Status: store.RunQueued,
		ScheduledAt: m.now(), TriggeredBy: by, CreatedAt: m.now()}
	if err := st.os.CreateCronRun(ctx, r, time.Time{}); err != nil {
		return nil, err
	}
	m.Kick()
	return runView(r), nil
}

// Runs lists a job's runs in the environment, newest first.
func (m *Manager) Runs(ctx context.Context, orgID, projectID, jobID, envID string, limit int) ([]Run, error) {
	os := m.Store.Org(orgID)
	j, err := m.loadJob(ctx, os, projectID, jobID)
	if err != nil {
		return nil, err
	}
	if envID == "" {
		envID = j.EnvironmentID
	}
	env, err := environment(ctx, os, projectID, envID)
	if err != nil {
		return nil, err
	}
	runEnv := env.ID
	if env.Kind == core.EnvPreview {
		runEnv = ""
	}
	runs, err := os.CronRuns(ctx, j.ID, runEnv, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Run, 0, len(runs))
	for i := range runs {
		out = append(out, *runView(&runs[i]))
	}
	return out, nil
}

func (m *Manager) loadRun(ctx context.Context, os store.OrgStore, projectID, runID string) (*store.CronRun, error) {
	r, err := os.CronRun(ctx, runID)
	if err != nil || r.ProjectID != projectID {
		return nil, &Error{Status: 404, Code: "not_found", Message: "run not found"}
	}
	return r, nil
}

// GetRun is one run.
func (m *Manager) GetRun(ctx context.Context, orgID, projectID, runID string) (*Run, error) {
	r, err := m.loadRun(ctx, m.Store.Org(orgID), projectID, runID)
	if err != nil {
		return nil, err
	}
	return runView(r), nil
}

// RunLog is a run's output.
func (m *Manager) RunLog(ctx context.Context, orgID, projectID, runID string) ([]byte, error) {
	os := m.Store.Org(orgID)
	if _, err := m.loadRun(ctx, os, projectID, runID); err != nil {
		return nil, err
	}
	return os.CronRunLog(ctx, runID)
}

// CancelRun cancels a queued run at once and asks a running one to stop.
func (m *Manager) CancelRun(ctx context.Context, orgID, projectID, runID string) (*Run, error) {
	m.init()
	os := m.Store.Org(orgID)
	r, err := m.loadRun(ctx, os, projectID, runID)
	if err != nil {
		return nil, err
	}
	if r.Finished() {
		return nil, conflict("the run already finished (" + r.Status + ")")
	}
	if r.Status == store.RunQueued {
		q := *r
		q.Status, q.FinishedAt, q.Error = store.RunCancelled, m.now(), "cancelled before it started"
		if err := os.UpdateCronRun(ctx, &q, store.RunQueued); err == nil {
			return runView(&q), nil
		}
		// it started meanwhile: cancel it running
	}
	m.mu.Lock()
	a := m.active[runID]
	m.mu.Unlock()
	if a == nil {
		// Reattach observation first; a missing panel waiter is not proof of completion.
		r, err = os.CronRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		if r.Finished() {
			return nil, conflict("the run already finished (" + r.Status + ")")
		}
		m.mu.Lock()
		a = m.active[runID]
		if a == nil {
			runCtx := m.runCtx
			if runCtx == nil {
				runCtx = context.Background()
			}
			if r.ExecutionKind == "command" && r.NodeID != "" {
				m.startLocked(runCtx, *r)
				a = m.active[runID]
			}
		}
		m.mu.Unlock()
		if a == nil {
			r.Status, r.FinishedAt, r.Error, r.CancelRequested = store.RunResultUnknown, m.now(), "the HTTP outcome is unknown; cancellation cannot undo an accepted request", true
			if err := os.UpdateCronRun(ctx, r, store.RunRunning, store.RunRecovering); err != nil {
				return nil, err
			}
			return runView(r), nil
		}
	}
	m.requestCancel(a, "")
	r, err = os.CronRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	return runView(r), nil
}

// NextTimes is the schedule's next count times after now.
func (m *Manager) NextTimes(expr string, count int) ([]time.Time, error) {
	s, err := cronexpr.Parse(expr)
	if err != nil {
		return nil, invalid("expr", err.Error())
	}
	return s.NextN(m.now(), count), nil
}

// cancelWhere asks every matching run of this panel to stop and waits up to wait for them.
func (m *Manager) cancelWhere(match func(*activeRun) bool, why string, wait time.Duration) {
	m.init()
	m.mu.Lock()
	var hit []*activeRun
	for _, a := range m.active {
		if match(a) {
			hit = append(hit, a)
		}
	}
	m.mu.Unlock()
	for _, a := range hit {
		m.requestCancel(a, why)
	}
	if wait <= 0 {
		return
	}
	deadline := time.After(wait)
	for _, a := range hit {
		select {
		case <-a.done:
		case <-deadline:
			return
		}
	}
}

// DeploymentFinished (deploy.Hooks.Finished): a live deployment brings its berth.json /
// vercel.json jobs into its environment (a rollback brings back the jobs of the version it
// restored). Deployments that declared nothing leave the file jobs as they are.
func (m *Manager) DeploymentFinished(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus, _ string) {
	if st != core.DeployLive {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	os := m.Store.Org(orgID)
	cfg, err := deploy.DeploymentJobConfig(ctx, os, d.ID)
	if err != nil || cfg == nil {
		if err != nil {
			m.log().Warn("cron jobs of a live deployment", "deployment", d.ID, "err", err)
		}
		return
	}
	source := cfg.Source
	if source == "" {
		source = berthjson.SourceBerth
	}
	scope, err := capabilityscope.Resolve(ctx, os, svc.ProjectID, env.ID)
	if err != nil {
		m.log().Warn("cron scope", "err", err)
		return
	}
	// Sharing the resource scope must not opt production-only declarations into previews.
	if _, err := os.SyncFileCronJobs(ctx, svc.ID, scope.ID, source, cfg.Crons, m.now()); err != nil {
		m.log().Warn("cron jobs of a live deployment", "deployment", d.ID, "err", err)
	}
}

// ServiceDeleting (deploy.Hooks.ServiceDeleting): the service's runs are cancelled before its
// rows (and with them its jobs) go.
func (m *Manager) ServiceDeleting(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
	m.cancelWhere(func(a *activeRun) bool { return a.org == os.OrgID() && a.service == svc.ID }, "the service was deleted", serviceDeleteCancelWait)
	return nil, nil
}

// OnHello preserves unfinished executions even before Run has loaded its in-memory waiters.
// Unknown or completed leftovers can be removed only in the organization reported by the node.
func (m *Manager) OnHello(ctx context.Context, nodeID string, h *agentpb.Hello) {
	unfinished, err := m.Store.System().UnfinishedCronRuns(ctx)
	if err != nil {
		m.log().Warn("cron hello recovery", "node", nodeID, "err", err)
		return
	}
	keep := map[string]store.CronRun{}
	for _, r := range unfinished {
		keep[r.ID] = r
	}
	for _, j := range h.GetJobs() {
		id, org := j.GetRunId(), j.GetOrgId()
		if id == "" || m.Orch == nil || m.Orch.PredeployActive(id) {
			continue
		}
		if r, ok := keep[id]; ok {
			// Never clean a run simply because its in-memory observer has not started.
			// A wrong-node copy is not the original execution and may be removed.
			if r.NodeID == nodeID && (org == "" || org == r.OrgID) {
				continue
			}
		}
		if org == "" {
			continue
		}
		go func() { _ = m.Orch.RemoveJob(nodeID, org, id) }()
	}
	m.Kick()
}
