package docker

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// Outcomes of RecoverContainer.
const (
	RecoverStarted    = "started"
	RecoverRunning    = "running"
	RecoverRestarting = "restarting"
	RecoverNotFound   = "not_found"
	RecoverMismatch   = "mismatch"
)

// RecoverContainer starts an exited container of the instance again, unless Docker runs or
// restarts it. Inspect and start happen under the instance lock, so a RemoveInstance or a
// RunContainer of the same instance cannot interleave. A fresh start also gives the container
// a new restart manager: one cancelled by `docker kill -s <signal>` works again afterwards.
func (r *Runtime) RecoverContainer(ctx context.Context, req *agentpb.RecoverContainer) (*agentpb.RecoverContainerResult, error) {
	inst := req.GetInstanceId()
	if !containerName.MatchString(inst) {
		return nil, invalid("instance_id is invalid")
	}
	unlock := r.locks.lock("inst:" + inst)
	defer unlock()
	if r.wasRemoved(inst) {
		return &agentpb.RecoverContainerResult{Outcome: RecoverNotFound}, nil
	}
	ins, found, err := r.inspectManaged(ctx, req.GetContainerId())
	if err != nil {
		return nil, err
	}
	if !found {
		return &agentpb.RecoverContainerResult{Outcome: RecoverNotFound}, nil
	}
	res := &agentpb.RecoverContainerResult{}
	if s := ins.State; s != nil {
		res.State = string(s.Status)
		res.ExitCode = int32(s.ExitCode)
		res.OomKilled = s.OOMKilled
	}
	res.RestartCount = int32(ins.RestartCount)
	switch {
	case ins.Config.Labels[LabelInstance] != inst:
		res.Outcome = RecoverMismatch
	case ins.State == nil:
		return nil, fmt.Errorf("container %s has no state", req.GetContainerId())
	case ins.State.Restarting:
		// Docker marks a restarting container running too; check this first.
		res.Outcome = RecoverRestarting
	case ins.State.Running, ins.State.Paused:
		res.Outcome = RecoverRunning
	default:
		if _, err := r.cli.ContainerStart(ctx, ins.ID, client.ContainerStartOptions{}); err != nil {
			return nil, fmt.Errorf("start container: %w", err)
		}
		res.Outcome = RecoverStarted
	}
	return res, nil
}
