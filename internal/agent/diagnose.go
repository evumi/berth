package agent

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// InstanceDiagnoser answers DiagnoseInstance from the container engine (*docker.Runtime).
// Optional: without it the command is refused.
type InstanceDiagnoser interface {
	DiagnoseInstance(ctx context.Context, req *agentpb.DiagnoseInstance) (*agentpb.DiagnoseInstanceResult, error)
}

// diagnoseTimeout bounds one answer: inspect, one stats sample (about a second) and top.
const diagnoseTimeout = 25 * time.Second

func (d *dispatcher) diagnoseInstance(ctx context.Context, req *agentpb.DiagnoseInstance) *agentpb.CommandResult {
	di, ok := d.rt.(InstanceDiagnoser)
	if !ok {
		return &agentpb.CommandResult{Error: "instance diagnostics are not available on this node"}
	}
	ctx, cancel := context.WithTimeout(ctx, diagnoseTimeout)
	defer cancel()
	res, err := di.DiagnoseInstance(ctx, req)
	switch {
	case errors.Is(err, docker.ErrExecNotFound):
		return &agentpb.CommandResult{Error: "the instance's container is not on this node"}
	case errors.Is(err, docker.ErrInvalid):
		return &agentpb.CommandResult{Error: "invalid diagnostics request"}
	case err != nil:
		return &agentpb.CommandResult{Error: "could not read the instance from the container engine"}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DiagnoseInstance{DiagnoseInstance: res}}
}

var (
	_ InstanceDiagnoser = (*docker.Runtime)(nil)
	_ InstanceDiagnoser = (*meshRuntime)(nil)
)
