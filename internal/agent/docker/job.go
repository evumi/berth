package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// One-off job containers (RunJob: Cron commands, pre-deploy commands). They are not instances:
// they carry berth.job instead of berth.instance, so nothing that works on instances (Hello
// reconciliation of instances, events, stats, logs, terminals, StopContainer, RemoveContainer by
// id) ever touches them. RemoveJob is the only way the panel removes one.

// LabelJob names the run a job container belongs to.
const LabelJob = "berth.job"

// JobNamePrefix starts the name of every job container: berth-job-<run id>.
const JobNamePrefix = "berth-job-"

// Job limits.
const (
	MaxJobTimeout     = 86400
	defaultJobGrace   = 10
	jobLogDrainBound  = 5 * time.Second
	jobRemoveDeadline = 30 * time.Second
)

var runIDRE = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// JobContainerName is the container name of a run.
func JobContainerName(runID string) string { return JobNamePrefix + runID }

// ErrJobRestarted: a container of the run existed before this RunJob (the agent restarted while
// it ran); it is removed and the run fails.
var ErrJobRestarted = errors.New("the agent restarted while this job was running; its container was removed")

func validateJob(req *agentpb.RunJob) error {
	if !runIDRE.MatchString(req.GetRunId()) {
		return invalid("run_id must match [a-z0-9_]{1,64}")
	}
	c := req.GetContainer()
	if c == nil {
		return invalid("container is required")
	}
	if c.GetInstanceId() != "" {
		return invalid("a job has no instance_id")
	}
	if c.GetContainerPort() != 0 {
		return invalid("a job has no port")
	}
	if len(c.GetNetworkAliases()) > 0 {
		return invalid("a job has no network aliases")
	}
	if len(c.GetVolumes()) > 0 {
		return invalid("a job mounts no volumes")
	}
	if len(c.GetExternalPorts()) > 0 {
		return invalid("a job has no external ports")
	}
	if len(c.GetCommand()) == 0 {
		return invalid("a job needs a command")
	}
	if t := req.GetTimeoutSeconds(); t < 1 || t > MaxJobTimeout {
		return invalid("timeout_seconds must be 1-%d", MaxJobTimeout)
	}
	if g := req.GetStopGraceSeconds(); g < 0 || g > 300 {
		return invalid("stop_grace_seconds must be 0-300")
	}
	if err := checkImageRef(c.GetImage()); err != nil {
		return err
	}
	if n := c.GetNetwork(); n != "" {
		if err := validateNetworkName(n); err != nil {
			return err
		}
	}
	if c.GetCpuMilli() < 0 || c.GetMemoryMb() < 0 {
		return invalid("negative resources")
	}
	for k := range c.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return invalid("env key %q", k)
		}
	}
	if _, ok := c.GetLabels()[LabelInstance]; ok {
		return invalid("a job has no %s label", LabelInstance)
	}
	// The same checks as a service: an agent must not trust the stream (user, entrypoint and
	// config files reach the engine as they are).
	if !core.ValidRunUser(c.GetUser()) {
		return invalid("user must be uid[:gid] or user[:group]")
	}
	if err := validateEntrypoint(c); err != nil {
		return err
	}
	if err := validateConfigFiles(c); err != nil {
		return err
	}
	return nil
}

// jobCreateOptions derives a job container's create options from createOptions, so it gets the
// same hardening (dropped capabilities, no-new-privileges, pids limit, memory, CPU, runtime,
// log rotation), then makes it a job: berth.job label, no berth.instance, no restart.
//
// rc is the agent resolver for the job's network (Options.Resolver); nil keeps Docker's.
func jobCreateOptions(req *agentpb.RunJob, runtime string, rc *ContainerResolver) client.ContainerCreateOptions {
	c := proto.Clone(req.GetContainer()).(*agentpb.RunContainer)
	c.InstanceId, c.ContainerPort, c.NetworkAliases, c.Volumes, c.ExternalPorts = "", 0, nil, nil, nil
	c.Name = JobContainerName(req.GetRunId())
	opts := createOptions(c, netipUnspecified, runtime)
	delete(opts.Config.Labels, LabelInstance)
	delete(opts.Config.Labels, LabelExternal)
	opts.Config.Labels[LabelJob] = req.GetRunId()
	opts.Config.Labels[LabelManaged] = "1"
	opts.HostConfig.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyDisabled}
	opts.HostConfig.PortBindings = nil
	opts.HostConfig.Mounts = nil
	opts.Config.ExposedPorts = nil
	grace := int(req.GetStopGraceSeconds())
	if grace <= 0 {
		grace = defaultJobGrace
	}
	opts.Config.StopTimeout = &grace
	withResolver(&opts, rc)
	return opts
}

func (r *Runtime) jobContainers(ctx context.Context, runID string) ([]container.Summary, error) {
	f := client.Filters{}.Add("label", LabelJob)
	if runID != "" {
		f = client.Filters{}.Add("label", LabelJob+"="+runID)
	}
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	return res.Items, nil
}

// ListJobs lists every job container (any state), for Hello.
func (r *Runtime) ListJobs(ctx context.Context) ([]*agentpb.RunningJob, error) {
	items, err := r.jobContainers(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make([]*agentpb.RunningJob, 0, len(items))
	for _, c := range items {
		if c.Labels[LabelJob] == "" || c.Labels[LabelManaged] != "1" || c.Labels[LabelInstance] != "" {
			continue
		}
		out = append(out, &agentpb.RunningJob{RunId: c.Labels[LabelJob], ContainerId: c.ID, State: string(c.State), OrgId: c.Labels[LabelOrg]})
	}
	return out, nil
}

// RemoveJob force-removes the job container(s) of a run and refuses a later RunJob of it. It
// does not wait for a RunJob in progress (that one sees its container go and ends); the caller
// cancels it first.
func (r *Runtime) RemoveJob(ctx context.Context, runID string) error {
	return r.RemoveJobScoped(ctx, runID, "")
}

// RunJob runs req to completion: create, start, stream its output (redacted with
// container.redact and the container's secret env values) to emit, wait for it to exit or kill
// it on timeout or when cancel is closed (or ctx ends), then remove it. An error means the job
// could not run; its exit is a result.
func (r *Runtime) RunJob(ctx context.Context, req *agentpb.RunJob, cancel <-chan struct{}, emit func(LogLine)) (*agentpb.RunJobResult, error) {
	if err := validateJob(req); err != nil {
		return nil, err
	}
	if req.GetRecoverable() {
		return r.runRecoverableJob(ctx, req, cancel, emit)
	}
	runID := req.GetRunId()
	unlock := r.locks.lock("job:" + runID)
	defer func() { unlock() }()
	if _, exists := r.jobState.get(runID); exists {
		return nil, errors.New("this run was accepted as recoverable; it cannot be restarted as a legacy job")
	}
	if r.wasRemoved("job:" + runID) {
		return nil, errors.New("this job run was removed by the panel; it is not started again")
	}
	if old, err := r.jobContainers(ctx, runID); err != nil {
		return nil, err
	} else if len(old) > 0 {
		for _, c := range old {
			if !jobOwned(c.Labels, runID, req.GetContainer().GetLabels()[LabelOrg]) || c.Labels[LabelJobRecoverable] == "1" {
				return nil, errors.New("job not found")
			}
			_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		return nil, ErrJobRestarted
	}
	c := req.GetContainer()
	runtime := ""
	if c.GetUseRunsc() {
		ok, err := r.hasRunsc(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("runsc requested but the gVisor runtime is not registered with Docker")
		}
		runtime = RuntimeGVisor
	}
	opts := jobCreateOptions(req, runtime, r.containerDNS(ctx, c.GetNetwork()))
	r.engineLogConfig(opts.HostConfig)
	maps.Copy(opts.Config.Labels, r.extra)
	id, err := r.createJob(ctx, c, opts)
	if err != nil {
		return nil, err
	}
	remove := func() {
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), jobRemoveDeadline)
		defer rcancel()
		_, _ = r.cli.ContainerRemove(rctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	defer remove()

	// Wait is set up before the start so a container that exits at once is not missed.
	wctx, wcancel := context.WithCancel(context.WithoutCancel(ctx))
	defer wcancel()
	wait := r.cli.ContainerWait(wctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	start := time.Now()
	if err := r.startContainer(ctx, id); err != nil {
		return nil, fmt.Errorf("start container: %w", withRunscStartHint(err))
	}
	unlock()
	unlock = func() {}
	strict := append(append([]string(nil), c.GetRedact()...), fileSecrets(c.GetFiles())...)
	env := envList(c.GetEnv())
	envVals := envSecrets(env, strings.Join(redactEnvKeys(c.GetEnv()), ","))
	red := containerRedactor(strict, envVals, env)
	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		r.followJobLogs(context.WithoutCancel(ctx), id, red, emit)
	}()

	res := &agentpb.RunJobResult{ContainerId: id, ExitCode: -1}
	timer := time.NewTimer(time.Duration(req.GetTimeoutSeconds()) * time.Second)
	defer timer.Stop()
	var exited *container.WaitResponse
	select {
	case w := <-wait.Result:
		exited = &w
	case err := <-wait.Error:
		return nil, fmt.Errorf("wait for the job: %w", err)
	case <-timer.C:
		res.TimedOut = true
	case <-cancel:
		res.Cancelled = true
	case <-ctx.Done():
		res.Cancelled = true
	}
	if exited == nil {
		grace := int(req.GetStopGraceSeconds())
		if grace <= 0 {
			grace = defaultJobGrace
		}
		sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(grace)*time.Second+30*time.Second)
		_, _ = r.cli.ContainerStop(sctx, id, client.ContainerStopOptions{Timeout: &grace})
		scancel()
		select {
		case <-wait.Result:
		case <-wait.Error:
		case <-time.After(5 * time.Second):
		}
	} else if exited.Error != nil && exited.Error.Message != "" {
		r.log.Debug("job wait", "run", runID, "err", exited.Error.Message)
	}
	res.DurationMs = time.Since(start).Milliseconds()
	select {
	case <-logsDone:
	case <-time.After(jobLogDrainBound):
	}
	if ins, err := r.cli.ContainerInspect(context.WithoutCancel(ctx), id, client.ContainerInspectOptions{}); err == nil && ins.Container.State != nil {
		res.OomKilled = ins.Container.State.OOMKilled
		if exited != nil {
			res.ExitCode = int32(ins.Container.State.ExitCode)
		}
	} else if exited != nil {
		res.ExitCode = int32(exited.StatusCode)
	}
	if ctx.Err() != nil && exited == nil {
		return res, fmt.Errorf("job stopped: %w", ctx.Err())
	}
	return res, nil
}

func (r *Runtime) createJob(ctx context.Context, c *agentpb.RunContainer, opts client.ContainerCreateOptions) (string, error) {
	org := c.GetLabels()[LabelOrg]
	unlockImg := r.pulls.lockImage(c.GetImage())
	defer unlockImg()
	imgRef, imgLabels, err := admit(ctx, cliImages{r}, r.pulls, c.GetImage(), ownerOf(c.GetLabels()), c.GetRegistryAuth())
	if err != nil {
		return "", err
	}
	if err := imageOrgAllowed(c.GetImage(), imgLabels, org); err != nil {
		return "", err
	}
	opts.Config.Image = imgRef
	res, err := r.create(ctx, opts)
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	if err := r.checkRuntime(ctx, res.ID, opts.HostConfig.Runtime); err != nil {
		return "", err
	}
	// The service's config files, as for an instance (startStopped): before the start.
	if err := r.copyConfigFiles(ctx, res.ID, c.GetConfigFiles()); err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return "", err
	}
	return res.ID, nil
}

func (r *Runtime) followJobLogs(ctx context.Context, id string, red *redact.Redactor, emit func(LogLine)) {
	rc, err := r.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: true, Tail: "all"})
	if err != nil {
		r.log.Debug("job logs", "container", id, "err", err)
		return
	}
	defer rc.Close()
	stdout := newFramedLogPipe(red, "", false, emit)
	stderr := newFramedLogPipe(red, "", true, emit)
	if _, err := stdcopy.StdCopy(stdout, stderr, rc); err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
		r.log.Debug("job logs", "container", id, "err", err)
	}
	stdout.flush()
	stderr.flush()
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// netipUnspecified is the backend address createOptions gets for a job: it has no port, so
// none is used.
var netipUnspecified netip.Addr
