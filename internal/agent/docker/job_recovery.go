package docker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	LabelJobRecoverable = "berth.job.recoverable"
	LabelJobDeadline    = "berth.job.deadline"
)

func jobOwned(labels map[string]string, runID, orgID string) bool {
	return labels[LabelManaged] == "1" && labels[LabelJob] == runID && labels[LabelOrg] == orgID && labels[LabelInstance] == ""
}

func (r *Runtime) IsRecoverableJob(runID string) bool { _, ok := r.jobState.get(runID); return ok }

func (r *Runtime) runRecoverableJob(ctx context.Context, req *agentpb.RunJob, cancel <-chan struct{}, emit func(LogLine)) (*agentpb.RunJobResult, error) {
	org := req.GetContainer().GetLabels()[LabelOrg]
	if org == "" {
		return nil, invalid("recoverable jobs require an org label")
	}
	if r.jobState == nil {
		return nil, errors.New("recoverable jobs are not configured on this node")
	}
	id, started, err := r.startRecoverableJob(ctx, req, org)
	if err != nil {
		return nil, err
	}
	// Extra redact values are intentionally memory-only. We never replay Docker logs after
	// restart because those values cannot be reconstructed safely from container metadata.
	lctx, logCancel := context.WithCancel(ctx)
	defer logCancel()
	c := req.GetContainer()
	vals := append([]string(nil), c.GetRedact()...)
	vals = append(vals, envSecrets(envList(c.GetEnv()), strings.Join(redactEnvKeys(c.GetEnv()), ","))...)
	logsDone := make(chan struct{})
	if started {
		go func() { defer close(logsDone); r.followJobLogs(lctx, id, redact.New(vals), emit) }()
	} else {
		close(logsDone)
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := r.InspectJob(ctx, req.GetRunId(), org)
		if err != nil {
			return nil, err
		}
		if status.State == "completed" {
			select {
			case <-logsDone:
			case <-time.After(jobLogDrainBound):
			case <-ctx.Done():
			}
			return status.Result, nil
		}
		if status.State == "unknown" {
			return nil, errors.New("job outcome is unknown; this run will not be started again")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err() // detach, never stop on agent shutdown
		case <-cancel:
			if err := r.CancelJob(ctx, req.GetRunId(), org); err != nil {
				return nil, err
			}
			cancel = nil
		case <-tick.C:
		}
	}
}

func (r *Runtime) startRecoverableJob(ctx context.Context, req *agentpb.RunJob, org string) (string, bool, error) {
	run := req.GetRunId()
	unlock := r.locks.lock("job:" + run)
	defer unlock()
	if rec, ok := r.jobState.get(run); ok {
		if rec.OrgID != org {
			return "", false, errors.New("job not found")
		}
		if rec.Removed {
			return "", false, errors.New("this job run was removed by the panel; it is not started again")
		}
		if rec.ContainerID == "" {
			return "", false, errors.New("job outcome is unknown; this run will not be started again")
		}
		return rec.ContainerID, false, nil
	}
	if r.wasRemoved("job:" + run) {
		return "", false, errors.New("this job run was removed by the panel; it is not started again")
	}
	old, err := r.jobContainers(ctx, run)
	if err != nil {
		return "", false, err
	}
	if len(old) != 0 {
		return "", false, errors.New("a container already exists for this run; it is not started again")
	}
	c := req.GetContainer()
	runtime := ""
	if c.GetUseRunsc() {
		have, err := r.hasRunsc(ctx)
		if err != nil {
			return "", false, err
		}
		if !have {
			return "", false, errors.New("runsc requested but the gVisor runtime is not registered with Docker")
		}
		runtime = RuntimeGVisor
	}
	grace := int(req.GetStopGraceSeconds())
	if grace <= 0 {
		grace = defaultJobGrace
	}
	rec := jobReceipt{RunID: run, OrgID: org, Deadline: time.Now().UTC().Add(time.Duration(req.GetTimeoutSeconds()) * time.Second), Grace: grace}
	// Persist acceptance before creation. A crash anywhere after this point may leave an
	// unknown outcome, but a redelivery can never create another execution.
	if err := r.jobState.put(rec); err != nil {
		return "", false, fmt.Errorf("persist job acceptance: %w", err)
	}
	opts := jobCreateOptions(req, runtime, r.containerDNS(ctx, req.GetContainer().GetNetwork()))
	for k, v := range r.extra {
		opts.Config.Labels[k] = v
	}
	opts.Config.Labels[LabelJobRecoverable] = "1"
	opts.Config.Labels[LabelJobDeadline] = strconv.FormatInt(rec.Deadline.UnixNano(), 10)
	id, err := r.createJob(ctx, c, opts)
	if err != nil {
		return "", false, err
	}
	rec.ContainerID = id
	if err := r.jobState.put(rec); err != nil {
		return "", false, fmt.Errorf("persist job container: %w", err)
	}
	if !time.Now().Before(rec.Deadline) {
		return "", false, errors.New("job deadline elapsed before its container could start")
	}
	if _, err := r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return "", false, fmt.Errorf("start job container: %w", err)
	}
	return id, true, nil
}

// InspectJob is a fresh, org-scoped query. Missing containers and interrupted starts are
// unknown, never permission to run again. Only a durably recorded result is completed.
func (r *Runtime) InspectJob(ctx context.Context, runID, orgID string) (*agentpb.JobStatus, error) {
	if !runIDRE.MatchString(runID) || orgID == "" {
		return nil, invalid("run_id and org_id are required")
	}
	unlock := r.locks.lock("job:" + runID)
	defer unlock()
	rec, ok := r.jobState.get(runID)
	if !ok || rec.OrgID != orgID || rec.Removed {
		return &agentpb.JobStatus{State: "unknown"}, nil
	}
	return r.inspectReceipt(ctx, rec)
}

func (r *Runtime) inspectReceipt(ctx context.Context, rec jobReceipt) (*agentpb.JobStatus, error) {
	unknown := &agentpb.JobStatus{State: "unknown"}
	if rec.Result != nil {
		return &agentpb.JobStatus{State: "completed", Result: rec.Result}, nil
	}
	if rec.ContainerID == "" {
		items, err := r.jobContainers(ctx, rec.RunID)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if jobOwned(item.Labels, rec.RunID, rec.OrgID) && item.Labels[LabelJobRecoverable] == "1" {
				rec.ContainerID = item.ID
				break
			}
		}
		if rec.ContainerID == "" {
			return unknown, nil
		}
		if err := r.jobState.put(rec); err != nil {
			return nil, err
		}
	}
	ins, err := r.cli.ContainerInspect(ctx, rec.ContainerID, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return unknown, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect job: %w", err)
	}
	c := ins.Container
	if c.Config == nil || !jobOwned(c.Config.Labels, rec.RunID, rec.OrgID) || c.Config.Labels[LabelJobRecoverable] != "1" || c.State == nil {
		return unknown, nil
	}
	if c.State.Running {
		if !time.Now().Before(rec.Deadline) && !rec.Cancelled && !rec.TimedOut {
			rec.TimedOut = true
			if err := r.jobState.put(rec); err != nil {
				// A full disk must not let a job run without a deadline. Do not acknowledge a
				// recoverable result, but still stop it; its finish time proves the overrun.
				_, _ = r.cli.ContainerStop(ctx, rec.ContainerID, client.ContainerStopOptions{Timeout: &rec.Grace})
				return nil, fmt.Errorf("persist job timeout: %w", err)
			}
		}
		if rec.Cancelled || rec.TimedOut {
			if _, err := r.cli.ContainerStop(ctx, rec.ContainerID, client.ContainerStopOptions{Timeout: &rec.Grace}); err != nil && !cerrdefs.IsNotFound(err) {
				return nil, fmt.Errorf("stop job: %w", err)
			}
		}
		return &agentpb.JobStatus{State: "running"}, nil
	}
	if c.State.Status == container.StateCreated || c.State.Status == container.StateRemoving {
		return unknown, nil
	}
	started, serr := time.Parse(time.RFC3339Nano, c.State.StartedAt)
	finished, ferr := time.Parse(time.RFC3339Nano, c.State.FinishedAt)
	if serr != nil || ferr != nil || started.IsZero() || finished.IsZero() {
		return unknown, nil
	}
	if finished.After(rec.Deadline) && !rec.Cancelled {
		rec.TimedOut = true
	}
	res := &agentpb.RunJobResult{ContainerId: rec.ContainerID, ExitCode: int32(c.State.ExitCode), OomKilled: c.State.OOMKilled, TimedOut: rec.TimedOut, Cancelled: rec.Cancelled, DurationMs: max(0, finished.Sub(started).Milliseconds())}
	if rec.Cancelled || rec.TimedOut {
		res.ExitCode = -1
	}
	rec.Result = res
	if err := r.jobState.put(rec); err != nil {
		return nil, fmt.Errorf("persist job result: %w", err)
	}
	return &agentpb.JobStatus{State: "completed", Result: res}, nil
}

// CancelJob persists cancellation before signalling Docker, so an agent restart cannot lose
// an acknowledged cancellation. A cancel arriving before its run also creates a tombstone.
func (r *Runtime) CancelJob(ctx context.Context, runID, orgID string) error {
	if !runIDRE.MatchString(runID) || orgID == "" {
		return invalid("run_id and org_id are required")
	}
	if r.jobState == nil {
		return errors.New("recoverable jobs are not configured on this node")
	}
	unlock := r.locks.lock("job:" + runID)
	defer unlock()
	rec, ok := r.jobState.get(runID)
	if ok && rec.OrgID != orgID {
		return errors.New("job not found")
	}
	if !ok {
		rec = jobReceipt{RunID: runID, OrgID: orgID, Deadline: time.Now().UTC(), Removed: true}
		return r.jobState.put(rec)
	}
	if rec.Removed || rec.Result != nil {
		return nil
	}
	rec.Cancelled = true
	if err := r.jobState.put(rec); err != nil {
		return err
	}
	_, err := r.inspectReceipt(ctx, rec)
	return err
}

func (r *Runtime) RemoveJobScoped(ctx context.Context, runID, orgID string) error {
	if !runIDRE.MatchString(runID) {
		return invalid("invalid job_run_id")
	}
	unlock := r.locks.lock("job:" + runID)
	defer unlock()
	rec, found := r.jobState.get(runID)
	if found && (orgID == "" || orgID != rec.OrgID) {
		return errors.New("job not found")
	}
	items, err := r.jobContainers(ctx, runID)
	if err != nil {
		return err
	}
	for _, c := range items {
		if c.Labels[LabelManaged] != "1" || c.Labels[LabelInstance] != "" || (orgID != "" && c.Labels[LabelOrg] != orgID) || (c.Labels[LabelJobRecoverable] == "1" && orgID == "") {
			return errors.New("job not found")
		}
	}
	if found || orgID != "" && r.jobState != nil {
		if !found {
			rec = jobReceipt{RunID: runID, OrgID: orgID, Deadline: time.Now().UTC()}
		}
		rec.Removed, rec.Result = true, nil
		if len(items) > 0 {
			rec.ContainerID = items[0].ID
		}
		if err := r.jobState.put(rec); err != nil {
			return err
		}
	}
	r.markRemoved("job:" + runID)
	for _, c := range items {
		if _, err := r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove job: %w", err)
		}
	}
	if found || orgID != "" && r.jobState != nil {
		rec.ContainerID = ""
		return r.jobState.put(rec)
	}
	return nil
}

func (r *Runtime) watchRecoverableJobs(ctx context.Context) {
	defer close(r.jobDone)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	active := map[string]bool{}
	done := make(chan string, 32)
	scan := func() {
		for _, rec := range r.jobState.pending() {
			if ctx.Err() != nil || len(active) >= 32 {
				return
			}
			if active[rec.RunID] {
				continue
			}
			active[rec.RunID] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { done <- rec.RunID }()
				cctx, cancel := context.WithTimeout(ctx, time.Duration(max(rec.Grace, defaultJobGrace))*time.Second+30*time.Second)
				defer cancel()
				var err error
				if rec.Removed {
					err = r.RemoveJobScoped(cctx, rec.RunID, rec.OrgID)
				} else {
					_, err = r.InspectJob(cctx, rec.RunID, rec.OrgID)
				}
				if err != nil && ctx.Err() == nil {
					r.log.Warn("recover job", "run", rec.RunID, "err", err)
				}
			}()
		}
	}
	scan()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-done:
			delete(active, id)
		case <-tick.C:
			scan()
		}
	}
}
