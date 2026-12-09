package agentsrv

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// diagnoseTimeout bounds the whole request, so a node that never answers ends in an error.
const diagnoseTimeout = 30 * time.Second

// DiagnoseInstance asks the node's agent for the engine's view of one instance's container.
// An agent that does not know the command answers "unknown command": that is
// core.ErrDiagnosticsUnsupported, not a hang.
func (r *Registry) DiagnoseInstance(ctx context.Context, nodeID, instanceID, containerID string) (*core.InstanceDiagnostics, error) {
	// Fail fast for pre-rc.1 connected agents that advertise neither InstanceDiagnostics nor
	// ServiceConfig; rc.1-rc.8 agents advertise ServiceConfig before Hello.instance_diagnostics
	// existed, so they still probe through Send and fall back on the error string below.
	r.mu.Lock()
	c := r.conns[nodeID]
	unsupported := c != nil && !c.caps.InstanceDiagnostics && !c.caps.ServiceConfig
	r.mu.Unlock()
	if unsupported {
		return nil, core.ErrDiagnosticsUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, diagnoseTimeout)
	defer cancel()
	res, err := r.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DiagnoseInstance{
		DiagnoseInstance: &agentpb.DiagnoseInstance{InstanceId: instanceID, ContainerId: containerID},
	}})
	if err != nil {
		return nil, err
	}
	if !res.GetOk() {
		msg := res.GetError()
		switch {
		case strings.Contains(msg, "unknown command") || strings.Contains(msg, "unsupported command") || strings.Contains(msg, "not available on this node"):
			return nil, core.ErrDiagnosticsUnsupported
		case strings.Contains(msg, "not on this node"):
			return nil, core.ErrDiagnosticsGone
		}
		return nil, errors.New("the agent could not read the instance: " + msg)
	}
	return diagnosticsFromProto(instanceID, res.GetDiagnoseInstance()), nil
}

func diagnosticsFromProto(instanceID string, p *agentpb.DiagnoseInstanceResult) *core.InstanceDiagnostics {
	unix := func(v int64) *time.Time {
		if v <= 0 {
			return nil
		}
		t := time.Unix(v, 0).UTC()
		return &t
	}
	out := &core.InstanceDiagnostics{
		CollectedAt: time.Unix(p.GetCollectedAtUnix(), 0).UTC(), State: p.GetState(),
		StartedAt: unix(p.GetStartedAtUnix()),
		RestartCount: int(p.GetRestartCount()), OOMKilled: p.GetOomKilled(), EngineError: p.GetEngineError(),
		Image: p.GetImage(), ImageID: p.GetImageId(), RepoDigests: p.GetRepoDigests(),
		Entrypoint: p.GetEntrypoint(), Command: p.GetCommand(), CommandOmitted: p.GetCommandOmitted(),
		Runtime: p.GetRuntime(),
		Mounts: []core.DiagnosticMount{}, Ports: []core.DiagnosticPort{},
		MemoryLimitBytes: p.GetMemoryLimitBytes(), ProcessTitles: p.GetProcessTitles(), Notes: p.GetNotes(),
	}
	state := strings.ToLower(p.GetState())
	startedAt := p.GetStartedAtUnix()
	finishedAt := p.GetFinishedAtUnix()
	if state != "running" && finishedAt > 0 && (state == "exited" || state == "dead" || finishedAt > startedAt) {
		out.FinishedAt = unix(finishedAt)
		code := int(p.GetExitCode())
		out.ExitCode = &code
		action := ""
		if p.GetOomKilled() {
			action = "oom"
		}
		out.ExitMessage = core.InstanceExitMessage(instanceID, action, p.GetExitCode(), int(p.GetMemoryLimitBytes()>>20))
	}
	if v := p.GetMemoryUsageBytes(); v >= 0 {
		out.MemoryUsageBytes = &v
	}
	if v := p.GetCpuMilli(); v >= 0 {
		c := int(v)
		out.CPUMilli = &c
	}
	for _, m := range p.GetMounts() {
		dm := core.DiagnosticMount{Target: m.GetTarget(), Kind: m.GetKind(), Name: m.GetName(), ReadOnly: m.GetReadOnly()}
		if v := m.GetSizeBytes(); v >= 0 {
			dm.SizeBytes = &v
		}
		out.Mounts = append(out.Mounts, dm)
	}
	for _, pt := range p.GetPorts() {
		out.Ports = append(out.Ports, core.DiagnosticPort{ContainerPort: int(pt.GetContainerPort()), Protocol: pt.GetProtocol(), HostPort: int(pt.GetHostPort())})
	}
	for _, pr := range p.GetProcesses() {
		out.Processes = append(out.Processes, pr.GetCells())
	}
	return out
}
