package docker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	LabelRunner      = "berth.runner"
	LabelRunnerMode  = "berth.runner.mode"
	RunnerNamePrefix = "berth-run-"

	// DefaultRunnerImage is the official GitHub Actions Linux runner OCI image.
	DefaultRunnerImage = "ghcr.io/actions/actions-runner:latest"
	// DefaultRunnerUser matches the non-root "runner" UID/GID baked into ghcr.io/actions/actions-runner.
	DefaultRunnerUser = "1001:1001"
)

// RunnerRuntimeOpts controls security enforcement on the local node when executing
// an ephemeral GitHub Actions runner container.
type RunnerRuntimeOpts struct {
	// SandboxEgressIsolation reports whether BERTH-SBX-FWD/IN firewall chains are active.
	SandboxEgressIsolation bool
	// AllowDedicatedCI must be explicitly enabled by the host operator (--allow-dedicated-ci-runner)
	// on a dedicated CI-only node (worker=false, ingress=false) before dedicated_ci mode runs.
	AllowDedicatedCI bool
	// DedicatedCIRuntime optionally names an isolated OCI runtime (e.g. "sysbox-runc") for dedicated_ci hosts.
	DedicatedCIRuntime string
}

// runnerCreateOptions builds hardened Moby container create options for one ephemeral GitHub runner.
// Kept pure so all Hard Rule 6 security invariants can be unit-tested without a container daemon.
func runnerCreateOptions(req *agentpb.RunEphemeralRunner, hasRunsc bool, opts RunnerRuntimeOpts) (client.ContainerCreateOptions, error) {
	if req == nil || strings.TrimSpace(req.GetJobId()) == "" || strings.TrimSpace(req.GetOrgId()) == "" {
		return client.ContainerCreateOptions{}, errors.New("runner: job_id and org_id are required")
	}
	if strings.TrimSpace(req.GetEncodedJitConfig()) == "" {
		return client.ContainerCreateOptions{}, errors.New("runner: encoded_jit_config is required")
	}
	mode := strings.TrimSpace(req.GetMode())
	if mode == "" {
		mode = "sandbox"
	}
	image := strings.TrimSpace(req.GetImage())
	if image == "" {
		image = DefaultRunnerImage
	}

	cpuMilli := max(int(req.GetCpuMilli()), 500)
	memMB := max(int(req.GetMemoryMb()), 512)
	memBytes := int64(memMB) << 20

	var runtimeName string
	var pidsLimit int64 = 1024
	var capDrop []string
	var secOpt []string
	var user string
	var netMode container.NetworkMode

	switch mode {
	case "sandbox":
		// Strict Hard Rule 6 isolation on shared nodes: gVisor + BERTH-SBX-FWD egress fence,
		// unprivileged non-root UID, drop ALL caps, no-new-privileges, no docker.sock, no host binds.
		if !hasRunsc {
			return client.ContainerCreateOptions{}, errors.New("runner: sandbox mode requires gVisor (runsc) runtime on this node")
		}
		if !opts.SandboxEgressIsolation {
			return client.ContainerCreateOptions{}, errors.New("runner: sandbox mode requires BERTH-SBX-FWD/IN egress isolation")
		}
		runtimeName = "runsc"
		user = DefaultRunnerUser
		capDrop = []string{"ALL"}
		secOpt = []string{"no-new-privileges:true"}
		netMode = container.NetworkMode(SandboxNetworkName)

	case "dedicated_ci":
		// Fail closed unless the operator explicitly opted this dedicated CI-only node in
		// and sandbox egress firewall chains block Headscale/RFC1918/IMDS access.
		if !opts.AllowDedicatedCI {
			return client.ContainerCreateOptions{}, errors.New("runner: dedicated_ci mode refused (agent not started with --allow-dedicated-ci-runner)")
		}
		if !opts.SandboxEgressIsolation {
			return client.ContainerCreateOptions{}, errors.New("runner: dedicated_ci mode requires BERTH-SBX-FWD/IN egress isolation to block mesh/LAN/IMDS access")
		}
		runtimeName = opts.DedicatedCIRuntime
		user = DefaultRunnerUser
		pidsLimit = 2048
		secOpt = []string{"no-new-privileges:true"}
		netMode = container.NetworkMode(SandboxNetworkName)

	default:
		return client.ContainerCreateOptions{}, fmt.Errorf("runner: unsupported execution mode %q", mode)
	}

	envMap := map[string]string{
		"HOME":                           "/home/runner",
		"ACTIONS_RUNNER_INPUT_JITCONFIG": req.GetEncodedJitConfig(),
		"RUNNER_EPHEMERAL":               "1",
		"CI":                             "true",
	}
	if req.GetCacheUrl() != "" {
		envMap["ACTIONS_CACHE_URL"] = req.GetCacheUrl()
		if req.GetCacheToken() != "" {
			envMap["ACTIONS_RUNTIME_TOKEN"] = req.GetCacheToken()
		}
	}
	// Copy caller extra_env without allowing override of JIT config or Berth internal markers.
	for k, v := range req.GetExtraEnv() {
		if k == "" || k == "ACTIONS_RUNNER_INPUT_JITCONFIG" || strings.HasPrefix(k, "BERTH_INTERNAL_") {
			continue
		}
		envMap[k] = v
	}
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+envMap[k])
	}

	// Never set berth.instance, berth.job, berth.system, or berth.sandbox so production
	// reconcilers, exec terminals, and log collectors never see runner containers.
	labels := map[string]string{
		LabelManaged:    "1",
		LabelRunner:     req.GetJobId(),
		LabelOrg:        req.GetOrgId(),
		LabelRunnerMode: mode,
		LabelRedactEnv:  "ACTIONS_RUNNER_INPUT_JITCONFIG,ACTIONS_RUNTIME_TOKEN",
	}

	stopWait := 10
	// Pass JIT config strictly through env (never argv! AGENTS.md Rule 1 & 3).
	cfg := &container.Config{
		Image:       image,
		User:        user,
		Env:         env,
		Labels:      labels,
		Entrypoint:  []string{"/bin/sh", "-c", `exec /home/runner/run.sh --jitconfig "$ACTIONS_RUNNER_INPUT_JITCONFIG"`},
		StopTimeout: &stopWait,
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}

	host := &container.HostConfig{
		LogConfig:     logConfig(4 << 20),
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		CapDrop:       capDrop,
		SecurityOpt:   secOpt,
		Privileged:    false, // NEVER privileged (AGENTS.md Rule 6)
		Binds:         nil,   // NEVER host bind mounts or docker.sock (AGENTS.md Rule 6)
		Runtime:       runtimeName,
		NetworkMode:   netMode,
		OomScoreAdj:   core.OOMScoreDisposable,
		Resources: container.Resources{
			NanoCPUs:   int64(cpuMilli) * 1_000_000,
			Memory:     memBytes,
			MemorySwap: memBytes,
			PidsLimit:  &pidsLimit,
		},
	}

	name := RunnerNamePrefix + sanitizeContainerToken(req.GetJobId())
	return client.ContainerCreateOptions{
		Name:       name,
		Config:     cfg,
		HostConfig: host,
	}, nil
}

// RunEphemeralRunner launches a single-use GitHub Actions runner container, waits for completion
// (or timeout/cancel), and unconditionally removes the container on exit.
func (r *Runtime) RunEphemeralRunner(ctx context.Context, req *agentpb.RunEphemeralRunner, opts RunnerRuntimeOpts) (*agentpb.EphemeralRunnerResult, error) {
	hasRunsc, _ := r.hasRunsc(ctx)
	createOpts, err := runnerCreateOptions(req, hasRunsc, opts)
	if err != nil {
		return nil, err
	}
	if _, err := r.EnsureSandboxNetwork(ctx); err != nil {
		return nil, fmt.Errorf("runner ensure sandbox network: %w", err)
	}

	// Pull runner image if not present locally.
	if _, err := r.cli.ImageInspect(ctx, createOpts.Config.Image); err != nil {
		if cerrdefs.IsNotFound(err) {
			if perr := r.PullImage(ctx, createOpts.Config.Image, nil); perr != nil {
				return nil, fmt.Errorf("runner pull image: %w", perr)
			}
		} else {
			return nil, fmt.Errorf("runner inspect image: %w", err)
		}
	}

	// A stop does not cut this short: the engine could finish creating a container that nobody
	// removes. With ctx done it is not started.
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	created, err := r.cli.ContainerCreate(createCtx, createOpts)
	cancelCreate()
	if err != nil {
		return nil, fmt.Errorf("runner create container: %w", err)
	}
	cid := created.ID
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = r.cli.ContainerRemove(rmCtx, cid, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}()

	if _, err := r.cli.ContainerStart(ctx, cid, client.ContainerStartOptions{}); err != nil {
		return nil, fmt.Errorf("runner start container: %w", err)
	}

	timeout := time.Duration(req.GetTimeoutSeconds()) * time.Second
	if timeout <= 0 {
		timeout = time.Hour
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	waitRes := r.cli.ContainerWait(waitCtx, cid, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case werr := <-waitRes.Error:
		return &agentpb.EphemeralRunnerResult{ContainerId: cid, ExitCode: 1}, werr
	case status := <-waitRes.Result:
		return &agentpb.EphemeralRunnerResult{ContainerId: cid, ExitCode: int32(status.StatusCode)}, nil
	case <-waitCtx.Done():
		return &agentpb.EphemeralRunnerResult{ContainerId: cid, ExitCode: 124}, waitCtx.Err()
	}
}

// StopEphemeralRunner terminates and removes the runner container matching (jobID, orgID).
func (r *Runtime) StopEphemeralRunner(ctx context.Context, jobID, orgID string) error {
	if jobID == "" || orgID == "" {
		return errors.New("runner: job_id and org_id are required")
	}
	filters := client.Filters{}.
		Add("label", LabelRunner+"="+jobID).
		Add("label", LabelOrg+"="+orgID)
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return err
	}
	for _, c := range list.Items {
		// Verify exact label match as defense-in-depth.
		if c.Labels[LabelRunner] != jobID || c.Labels[LabelOrg] != orgID {
			continue
		}
		_, _ = r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	return nil
}

func sanitizeContainerToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

// keep maps import used cleanly if needed in future extensions.
var _ = maps.Clone[map[string]string]
