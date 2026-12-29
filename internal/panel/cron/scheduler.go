package cron

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/cronexpr"
	"github.com/evumi/berth/internal/panel/store"
)

// nextMinuteDelay returns the duration until the next minute boundary after now,
// clamped to [50ms, time.Minute] so clock steps are handled promptly.
func nextMinuteDelay(now time.Time) time.Duration {
	next := now.Truncate(time.Minute).Add(time.Minute)
	d := next.Sub(now)
	if d < 50*time.Millisecond {
		return 50 * time.Millisecond
	}
	if d > time.Minute {
		return time.Minute
	}
	return d
}

// Run recovers runs a previous panel left behind, then schedules and dispatches until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	m.init()
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	m.Recover(ctx)
	now := m.now()
	m.Evaluate(ctx, now)
	m.Dispatch(ctx)

	minTimer := time.NewTimer(nextMinuteDelay(now))
	defer minTimer.Stop()
	dispatchTick := time.NewTicker(dispatchEvery)
	defer dispatchTick.Stop()

	lastMinute := now.Truncate(time.Minute)
	lastPrune := time.Time{}
	for {
		select {
		case <-ctx.Done():
			m.cancelAll()
			m.wg.Wait()
			return nil
		case <-m.kickCh:
			m.Dispatch(ctx)
		case <-minTimer.C:
			now = m.now()
			if curMin := now.Truncate(time.Minute); !curMin.Equal(lastMinute) { // the clock may step back
				lastMinute = curMin
				m.Evaluate(ctx, now)
				m.Dispatch(ctx)
			}
			minTimer.Reset(nextMinuteDelay(now))
			if now.Sub(lastPrune) >= pruneEvery {
				lastPrune = now
				m.prune(ctx, now)
			}
		case <-dispatchTick.C:
			now = m.now()
			if curMin := now.Truncate(time.Minute); !curMin.Equal(lastMinute) {
				lastMinute = curMin
				m.Evaluate(ctx, now)
				minTimer.Reset(nextMinuteDelay(now))
			}
			m.Dispatch(ctx)
			if now.Sub(lastPrune) >= pruneEvery {
				lastPrune = now
				m.prune(ctx, now)
			}
		}
	}
}

// Recover resumes observation of executions that an earlier panel stopped waiting for.
// An uncertain outcome never authorizes another dispatch of the same run.
func (m *Manager) Recover(ctx context.Context) {
	m.init()
	runs, err := m.Store.System().UnfinishedCronRuns(ctx)
	if err != nil {
		m.log().Warn("cron recovery", "err", err)
		return
	}
	m.recoverRuns(ctx, runs)
}

// recoverRuns takes over the runs nobody observes any more: a previous panel's, or this one's
// after a store error ended the observer early. Until then the job's later slots are skipped.
func (m *Manager) recoverRuns(ctx context.Context, runs []store.CronRun) {
	for _, r := range runs {
		if r.Status == store.RunQueued {
			continue
		}
		m.mu.Lock()
		if _, active := m.active[r.ID]; active {
			m.mu.Unlock()
			continue
		}
		if r.ExecutionKind != "command" || r.NodeID == "" {
			m.mu.Unlock()
			r.Status, r.FinishedAt, r.Error = store.RunResultUnknown, m.now(), "the panel lost the response; this run will not be sent again"
			if err := m.Store.Org(r.OrgID).UpdateCronRun(ctx, &r, store.RunRunning, store.RunRecovering); err != nil && !errors.Is(err, core.ErrNotFound) && !errors.Is(err, core.ErrConflict) {
				m.log().Warn("cron recovery", "run", r.ID, "err", err)
			}
			continue
		}
		r.Status, r.Error = store.RunRecovering, "waiting for the original node to report the execution result"
		if err := m.Store.Org(r.OrgID).UpdateCronRun(ctx, &r, store.RunRunning, store.RunRecovering); err != nil {
			m.mu.Unlock()
			if !errors.Is(err, core.ErrConflict) { // it ended after the list was read
				m.log().Warn("cron recovery", "run", r.ID, "err", err)
			}
			continue
		}
		m.startLocked(ctx, r)
		m.mu.Unlock()
	}
}

func (m *Manager) prune(ctx context.Context, now time.Time) {
	projects, err := m.Store.System().CronProjects(ctx)
	if err != nil {
		return
	}
	for _, p := range projects {
		if _, err := m.Store.Org(p[0]).PruneCronRunLogs(ctx, p[1], now); err != nil {
			m.log().Warn("cron log retention", "project", p[1], "err", err)
		}
	}
}

// projectState is what one evaluation of a project needs, loaded once.
type projectState struct {
	os       store.OrgStore
	enabled  bool
	envs     []core.Environment
	services map[string]*core.Service
	// live caches LiveDeployment per service|env for this evaluation; nil when there is none
	// (or it failed), so each pair is read at most once per tick.
	live map[string]*core.Deployment
	// liveErr records a failed read per service|env: only the pair(s) that depend on it are
	// unknown, never unrelated jobs or statically paused jobs in the same project.
	liveErr map[string]error
}

func (m *Manager) loadProject(ctx context.Context, orgID, projectID string) (*projectState, []store.CronJob, error) {
	os := m.Store.Org(orgID)
	caps, err := os.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	jobs, err := os.CronJobs(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	st := &projectState{os: os, enabled: slices.Contains(caps, core.CapabilityCron), envs: envs,
		services: map[string]*core.Service{}, live: map[string]*core.Deployment{}, liveErr: map[string]error{}}
	for i := range svcs {
		s := svcs[i]
		s.Defaults()
		st.services[s.ID] = &s
	}
	return st, jobs, nil
}

// liveDeployment is the pair's live deployment with an image, nil without one.
func (st *projectState) liveDeployment(ctx context.Context, svcID, envID string) (*core.Deployment, error) {
	k := svcID + "|" + envID
	if d, ok := st.live[k]; ok {
		return d, st.liveErr[k]
	}
	d, err := st.os.LiveDeployment(ctx, svcID, envID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		st.live[k] = nil
		st.liveErr[k] = err
		return nil, err
	}
	if err != nil || d.Image == "" {
		d = nil
	}
	st.live[k] = d
	return d, nil
}

// The resource scope owns the cursor; execution uses the newest live preview deployment.
func (st *projectState) targetForScope(ctx context.Context, j *store.CronJob, scope *core.Environment) (*core.Environment, error) {
	if scope.Kind == core.EnvProduction {
		return scope, nil
	}
	var target *core.Environment
	var newest time.Time
	var liveErr error
	for i := range st.envs {
		e := &st.envs[i]
		if e.Kind != core.EnvPreview || e.CapabilityScope || e.Status != core.EnvActive {
			continue
		}
		d, err := st.liveDeployment(ctx, j.ServiceID, e.ID)
		if err != nil {
			if liveErr == nil {
				liveErr = err
			}
			continue
		}
		if d == nil {
			continue
		}
		at := d.FinishedAt
		if at.IsZero() {
			at = d.CreatedAt
		}
		if target == nil || at.After(newest) || (at.Equal(newest) && e.ID < target.ID) {
			target, newest = e, at
		}
	}
	return target, liveErr
}

type evalTarget struct {
	env     core.Environment
	liveErr error
}

func (st *projectState) envsOf(ctx context.Context, j *store.CronJob) []evalTarget {
	var out []evalTarget
	for i := range st.envs {
		scope := &st.envs[i]
		if scope.Kind == core.EnvPreview && !scope.CapabilityScope {
			continue
		}
		if j.EnvironmentID != "" && j.EnvironmentID != scope.ID {
			continue
		}
		if scope.Kind == core.EnvPreview && !j.Previews {
			continue
		}
		target, err := st.targetForScope(ctx, j, scope)
		if target != nil {
			out = append(out, evalTarget{env: *target, liveErr: err})
		} else {
			out = append(out, evalTarget{env: *scope, liveErr: err})
		}
	}
	return out
}

// pausedStatic is why the job does not run in env regardless of live deployments.
func (st *projectState) pausedStatic(j *store.CronJob, env *core.Environment) string {
	svc := st.services[j.ServiceID]
	switch {
	case !st.enabled:
		return PausedCapability
	case !j.Enabled:
		return PausedDisabled
	case svc == nil || svc.Deleting:
		return PausedNoDeploy
	case svc.Paused:
		return PausedService
	case j.Kind == "command" && svc.Stateful && len(svc.Volumes) > 0:
		return PausedStateful
	case j.Kind == "http" && svc.Port <= 0:
		return PausedNoPort
	case env.Status != core.EnvActive:
		return PausedNoDeploy
	}
	return ""
}

// paused is why the job does not run in env now ("" when it does).
func (st *projectState) paused(ctx context.Context, j *store.CronJob, env *core.Environment) (string, error) {
	if why := st.pausedStatic(j, env); why != "" {
		return why, nil
	}
	d, err := st.liveDeployment(ctx, j.ServiceID, env.ID)
	if err != nil {
		return "", err
	}
	if d == nil {
		return PausedNoDeploy, nil
	}
	return "", nil
}

// Evaluate fires every job slot due at now (the minute it is in), once.
func (m *Manager) Evaluate(ctx context.Context, now time.Time) {
	m.init()
	projects, err := m.Store.System().CronProjects(ctx)
	if err != nil {
		m.log().Warn("cron schedule", "err", err)
		return
	}
	for _, p := range projects {
		if err := m.evaluateProject(ctx, p[0], p[1], now); err != nil && !errors.Is(err, core.ErrNotFound) {
			m.log().Warn("cron schedule", "project", p[1], "err", err)
		}
	}
}

func (m *Manager) evaluateProject(ctx context.Context, orgID, projectID string, now time.Time) error {
	st, jobs, err := m.loadProject(ctx, orgID, projectID)
	if err != nil {
		return err
	}
	slot := now.UTC().Truncate(time.Minute)
	fired := false
	for i := range jobs {
		j := &jobs[i]
		sched, err := cronexpr.Parse(j.Schedule)
		if err != nil {
			continue // stored definitions are validated; nothing to run
		}
		for _, target := range st.envsOf(ctx, j) {
			ok, err := m.evaluatePair(ctx, st, j, target, sched, slot)
			if err != nil {
				m.log().Warn("cron schedule", "job", j.ID, "environment", target.env.ID, "err", err)
			}
			fired = fired || ok
		}
	}
	if fired {
		m.Kick()
	}
	return nil
}

// maxCursorLead is how far a cursor may be ahead of the clock. A small step back must not run a
// slot twice; a cursor further ahead was written by a wrong clock and would stop the job until
// then.
const maxCursorLead = time.Hour

// evaluatePair handles one job in one environment. The cursor is the last slot handled; a job
// without one starts from its last change (at most the previous minute), so a new job's first
// slot is not missed and nothing old is caught up. Paused pairs move their cursor at each due
// slot without running, so only panel downtime leads to a catch-up.
func (m *Manager) evaluatePair(ctx context.Context, st *projectState, j *store.CronJob, target evalTarget, sched cronexpr.Schedule, slot time.Time) (bool, error) {
	env := &target.env
	scopeID := j.EnvironmentID
	if scopeID == "" {
		scopeID = env.ID
	}
	cur, err := st.os.CronCursor(ctx, j.ID, scopeID)
	if err != nil {
		return false, err
	}
	if cur.IsZero() {
		cur = j.UpdatedAt.UTC().Truncate(time.Minute)
		if prev := slot.Add(-time.Minute); cur.Before(prev) {
			cur = prev
		}
	}
	if cur.After(slot.Add(maxCursorLead)) {
		cur = slot.Add(-time.Minute)
	}
	next := sched.Next(cur)
	if next.IsZero() || next.After(slot) {
		return false, nil
	}
	latest := sched.Prev(slot, slot.Sub(cur))
	if latest.IsZero() {
		latest = next
	}
	trigger := store.TriggerSchedule
	if !latest.Equal(slot) {
		trigger = store.TriggerCatchup
	}
	if paused := st.pausedStatic(j, env); paused != "" {
		return false, st.os.SetCronCursor(ctx, j.ID, scopeID, slot)
	}
	if target.liveErr != nil {
		return false, target.liveErr // the cursor stays, so the slot is caught up
	}
	paused, err := st.paused(ctx, j, env)
	if err != nil {
		return false, err // the cursor stays, so the slot is caught up
	}
	if paused != "" {
		return false, st.os.SetCronCursor(ctx, j.ID, scopeID, slot)
	}
	run := &store.CronRun{JobID: j.ID, EnvironmentID: env.ID, Trigger: trigger, Status: store.RunQueued, ScheduledAt: latest, CreatedAt: m.now()}
	// Overlap is per environment: a production run must not skip the same slot's previews.
	if prev, err := st.os.UnfinishedCronRun(ctx, j.ID, env.ID); err == nil {
		run.Status, run.FinishedAt = store.RunSkipped, m.now()
		run.Error = "skipped: the previous run (" + prev.ID + ") was still " + prev.Status
	} else if !errors.Is(err, core.ErrNotFound) {
		return false, err
	}
	if err := m.Store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(st.os.OrgID())
		if err := os.CreateCronRun(ctx, run, time.Time{}); err != nil {
			return err
		}
		return os.SetCronCursor(ctx, j.ID, scopeID, slot)
	}); err != nil {
		return false, err
	}
	return run.Status == store.RunQueued, nil
}

// Dispatch starts queued runs, oldest first, at most MaxConcurrent per project.
// It first recovers unobserved runs from the same list, so an idle panel reads it once.
func (m *Manager) Dispatch(ctx context.Context) {
	m.init()
	if ctx.Err() != nil {
		return
	}
	runs, err := m.Store.System().UnfinishedCronRuns(ctx)
	if err != nil {
		m.log().Warn("cron dispatch", "err", err)
		return
	}
	m.recoverRuns(ctx, runs)
	m.mu.Lock()
	defer m.mu.Unlock()
	busy := map[string]int{}
	for _, a := range m.active {
		busy[a.project]++
	}
	for _, r := range runs {
		if r.Status != store.RunQueued {
			continue
		}
		if _, ok := m.active[r.ID]; ok {
			continue
		}
		if busy[r.ProjectID] >= m.maxConcurrent() {
			continue
		}
		// A restored healthy instance is not evidence that its agent has reconnected.
		// Keep unsent HTTP work queued (and cancellable) until a target is reachable.
		os := m.Store.Org(r.OrgID)
		if j, err := os.CronJob(ctx, r.JobID); err == nil && j.Kind == "http" {
			if inst, err := m.target(ctx, os, j.ServiceID, r.EnvironmentID); err == nil && !m.agentConnected(inst.NodeID) {
				continue
			}
		}
		busy[r.ProjectID]++
		m.startLocked(ctx, r)
	}
}

func (m *Manager) startLocked(ctx context.Context, r store.CronRun) {
	rctx, cancel := context.WithCancel(ctx)
	a := &activeRun{id: r.ID, kind: r.ExecutionKind, node: r.NodeID, org: r.OrgID, project: r.ProjectID, service: r.ServiceID, env: r.EnvironmentID, job: r.JobID,
		cancel: cancel, cancelReq: make(chan struct{}), done: make(chan struct{})}
	m.active[r.ID] = a
	m.wg.Go(func() {
		defer close(a.done)
		defer cancel()
		m.execute(rctx, ctx, a, r)
		m.mu.Lock()
		delete(m.active, r.ID)
		m.mu.Unlock()
		m.Kick() // a slot is free
	})
}

// cancelAll stops every run of this panel (shutdown).
func (m *Manager) cancelAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.active {
		a.cancel()
	}
}
