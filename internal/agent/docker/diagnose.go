package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// Bounds on what one diagnostics answer carries.
const (
	diagMaxArgs      = 64
	diagMaxArgLen    = 1024
	diagMaxProcesses = 200
	diagMaxCell      = 512
	diagMaxMounts    = 64
	diagMaxPorts     = 64
)

// DiagnoseInstance reports what the engine knows about one instance's container, without
// running anything in it (so it works for images without a shell). The container must be the
// berth.instance named by the request: system, no-exec and foreign containers look like missing
// ones, as for Exec. Environment values are never returned. The configured command, the process
// list and the engine's error text can carry secrets, so they pass through the redaction the
// container's logs use; when the values to redact cannot be loaded they are left out.
func (r *Runtime) DiagnoseInstance(ctx context.Context, req *agentpb.DiagnoseInstance) (*agentpb.DiagnoseInstanceResult, error) {
	if req.GetInstanceId() == "" || req.GetContainerId() == "" {
		return nil, invalid("instance_id and container_id are required")
	}
	res, err := r.cli.ContainerInspect(ctx, req.GetContainerId(), client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil, ErrExecNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("inspect container: %w", err)
	}
	ins := res.Container
	if ins.Config == nil || ins.State == nil || ins.Config.Labels[LabelInstance] == "" || ins.Config.Labels[LabelInstance] != req.GetInstanceId() ||
		ins.Config.Labels[LabelSystem] != "" || ins.Config.Labels[LabelNoExec] != "" {
		return nil, ErrExecNotFound
	}

	out := &agentpb.DiagnoseInstanceResult{
		ContainerId: ins.ID, State: string(ins.State.Status), RestartCount: int32(ins.RestartCount),
		ExitCode: int32(ins.State.ExitCode), OomKilled: ins.State.OOMKilled,
		StartedAtUnix: engineTime(ins.State.StartedAt), FinishedAtUnix: engineTime(ins.State.FinishedAt),
		Image: ins.Config.Image, ImageId: ins.Image,
		MemoryUsageBytes: -1, CpuMilli: -1, CollectedAtUnix: time.Now().Unix(),
	}
	if ins.HostConfig != nil {
		out.Runtime = ins.HostConfig.Runtime
		out.MemoryLimitBytes = ins.HostConfig.Memory
	}
	// Podman's compat inspect always says "oci": its native inspect names the real runtime
	// (as checkRuntime reads it), which decides the gVisor note below.
	if r.libpod != nil {
		if c, err := r.libpod.Inspect(ctx, ins.ID); err == nil && c.OCIRuntime != "" {
			out.Runtime = c.RuntimeName()
		}
	}
	running := ins.State.Running && !ins.State.Paused && !ins.State.Restarting

	if im, err := r.cli.ImageInspect(ctx, ins.Image); err == nil {
		out.RepoDigests = slices.Clone(im.RepoDigests)
	} else if !cerrdefs.IsNotFound(err) {
		out.Notes = append(out.Notes, "the image's digest could not be read from the engine")
	}

	// Everything below that can echo user data needs the redaction values.
	red, rerr := r.diagRedactor(ctx, ins)
	if rerr != nil {
		out.Notes = append(out.Notes, "the command, process list and engine error are left out: the values to redact could not be loaded")
	} else {
		out.EngineError = red.String(ins.State.Error)
		out.Entrypoint = redactArgs(red, ins.Config.Entrypoint)
		out.Command = redactArgs(red, ins.Config.Cmd)
	}

	out.Mounts = r.diagMounts(ctx, ins, out)
	out.Ports = diagPorts(ins)

	if running {
		r.diagStats(ctx, ins.ID, out)
		if rerr == nil {
			r.diagProcesses(ctx, ins.ID, red, out)
		}
	} else {
		out.Notes = append(out.Notes, "the container is not running: memory, CPU and processes are not available")
	}
	return out, nil
}

// diagRedactor builds the redactor of the container's logs, from the same three sources Exec
// uses.
func (r *Runtime) diagRedactor(ctx context.Context, ins container.InspectResponse) (*redact.Redactor, error) {
	instance := ins.Config.Labels[LabelInstance]
	var values []string
	r.redactMu.Lock()
	values = append(values, r.redact[instance]...)
	r.redactMu.Unlock()
	values = append(values, envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])...)
	fv, err := r.fileSecrets(ctx, ins.ID, ins.Config.Labels[LabelFiles])
	if err != nil {
		return nil, err
	}
	values = append(values, fv...)
	return containerRedactor(values, ins.Config.Env), nil
}

func redactArgs(red *redact.Redactor, args []string) []string {
	var out []string
	for i, a := range args {
		if i >= diagMaxArgs {
			out = append(out, "...")
			break
		}
		a = red.String(a)
		if len(a) > diagMaxArgLen {
			a = a[:diagMaxArgLen] + "..."
		}
		out = append(out, a)
	}
	return out
}

// engineTime reads the engine's RFC 3339 timestamp; the zero time ("0001-01-01...") is 0.
func engineTime(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Unix() <= 0 {
		return 0
	}
	return t.Unix()
}

// diagMounts lists the container's mounts by target, with a volume's name and size but never a
// host path.
func (r *Runtime) diagMounts(ctx context.Context, ins container.InspectResponse, out *agentpb.DiagnoseInstanceResult) []*agentpb.DiagnoseMount {
	var mounts []*agentpb.DiagnoseMount
	var sizeNames []string
	for _, m := range ins.Mounts {
		if len(mounts) >= diagMaxMounts {
			out.Notes = append(out.Notes, "more mounts than listed")
			break
		}
		dm := &agentpb.DiagnoseMount{Target: m.Destination, ReadOnly: !m.RW, SizeBytes: -1}
		switch string(m.Type) {
		case "volume":
			dm.Kind, dm.Name = "volume", m.Name
			if anonymousVolumeRE.MatchString(m.Name) {
				dm.Kind, dm.Name = "anonymous_volume", ""
			} else if serviceVolumeRE.MatchString(m.Name) {
				sizeNames = append(sizeNames, m.Name)
			}
		default:
			dm.Kind = string(m.Type)
		}
		mounts = append(mounts, dm)
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Target < mounts[j].Target })
	if len(sizeNames) > 0 {
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		sizes, _, err := r.VolumeUsage(sctx, sizeNames)
		cancel()
		if err != nil {
			out.Notes = append(out.Notes, "volume sizes are not available yet (the engine is still measuring them)")
		}
		for _, dm := range mounts {
			if sz, ok := sizes[dm.Name]; ok && dm.Name != "" {
				dm.SizeBytes = sz
			}
		}
	}
	return mounts
}

func diagPorts(ins container.InspectResponse) []*agentpb.DiagnosePort {
	var ports []*agentpb.DiagnosePort
	if ins.NetworkSettings == nil {
		return nil
	}
	for p, binds := range ins.NetworkSettings.Ports {
		dp := &agentpb.DiagnosePort{ContainerPort: int32(p.Num()), Protocol: string(p.Proto())}
		if len(binds) > 0 {
			if hp, err := strconv.Atoi(binds[0].HostPort); err == nil {
				dp.HostPort = int32(hp)
			}
		}
		ports = append(ports, dp)
		if len(ports) >= diagMaxPorts {
			break
		}
	}
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].ContainerPort != ports[j].ContainerPort {
			return ports[i].ContainerPort < ports[j].ContainerPort
		}
		return ports[i].Protocol < ports[j].Protocol
	})
	return ports
}

// diagStats takes one sample with the engine's previous-sample option (it waits about a second),
// so CPU is a real rate, not an average since start.
func (r *Runtime) diagStats(ctx context.Context, id string, out *agentpb.DiagnoseInstanceResult) {
	sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	res, err := r.cli.ContainerStats(sctx, id, client.ContainerStatsOptions{IncludePreviousSample: true})
	if err != nil {
		out.Notes = append(out.Notes, "the engine returned no statistics")
		return
	}
	defer res.Body.Close()
	var s container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&s); err != nil {
		out.Notes = append(out.Notes, "the engine returned no statistics")
		return
	}
	out.MemoryUsageBytes = int64(usedMemory(&s))
	if !s.PreRead.IsZero() && s.Read.After(s.PreRead) && s.CPUStats.CPUUsage.TotalUsage >= s.PreCPUStats.CPUUsage.TotalUsage {
		wall := s.Read.Sub(s.PreRead).Nanoseconds()
		out.CpuMilli = int32(float64(s.CPUStats.CPUUsage.TotalUsage-s.PreCPUStats.CPUUsage.TotalUsage) / float64(wall) * 1000)
	} else {
		out.Notes = append(out.Notes, "CPU use could not be computed from the engine's samples")
	}
}

// diagProcesses is the engine's top call, redacted: arguments can carry secrets.
func (r *Runtime) diagProcesses(ctx context.Context, id string, red *redact.Redactor, out *agentpb.DiagnoseInstanceResult) {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	top, err := r.cli.ContainerTop(tctx, id, client.ContainerTopOptions{})
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			out.Notes = append(out.Notes, "the engine could not list the container's processes")
		}
		return
	}
	out.ProcessTitles = top.Titles
	for _, p := range top.Processes {
		if len(out.Processes) >= diagMaxProcesses {
			out.Notes = append(out.Notes, "more processes than listed")
			break
		}
		cells := make([]string, len(p))
		for i, c := range p {
			c = red.String(c)
			if len(c) > diagMaxCell {
				c = c[:diagMaxCell] + "..."
			}
			cells[i] = c
		}
		out.Processes = append(out.Processes, &agentpb.DiagnoseProcess{Cells: cells})
	}
	if out.Runtime == "runsc" {
		out.Notes = append(out.Notes, "under gVisor the engine lists the sandbox's processes on the host, which may not include the application's own processes")
	}
}
