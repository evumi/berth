package docker

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/stops"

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
	// RecoverStoppedOutside: an operator stopped it, so it stays down.
	RecoverStoppedOutside = "stopped_outside"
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
	if ins.Config.Labels[LabelInstance] != inst {
		return &agentpb.RecoverContainerResult{Outcome: RecoverMismatch}, nil
	}
	res := &agentpb.RecoverContainerResult{}
	if s := ins.State; s != nil {
		res.State = string(s.Status)
		res.ExitCode = int32(s.ExitCode)
		res.OomKilled = s.OOMKilled
	}
	res.RestartCount = int32(ins.RestartCount)
	lost := r.lostNetwork(ins)
	switch {
	case ins.Config.Labels[LabelInstance] != inst:
		res.Outcome = RecoverMismatch
	case ins.State == nil:
		return nil, fmt.Errorf("container %s has no state", req.GetContainerId())
	case ins.State.Restarting:
		// Docker marks a restarting container running too; check this first.
		res.Outcome = RecoverRestarting
	case ins.State.Paused:
		res.Outcome = "paused"
	case ins.State.Running && lost != "" && req.GetInspectOnly():
		// A check inside the container can still pass: it only needs loopback.
		res.Outcome = "unhealthy"
	case ins.State.Running && lost != "":
		if _, err := repairAliases(ins, req.GetNetworkAliases()); err != nil {
			return nil, err // before the stop: a repair that cannot work must not end the process
		}
		grace := int(req.GetGraceSeconds())
		if grace <= 0 {
			grace = defaultStopWait
		}
		// Stopped first: connected while running, a container whose restart then failed would
		// look repaired, and gVisor does not pick up an interface added after its start. An
		// interruption here leaves an exited container, which recovery starts like any other.
		r.stops.Own(ins.ID)
		if _, err := r.cli.ContainerStop(ctx, ins.ID, client.ContainerStopOptions{Timeout: &grace}); err != nil {
			return nil, fmt.Errorf("stop container to reconnect its network: %w", err)
		}
		repaired, err := r.startReconnected(ctx, ins, req.GetNetworkAliases())
		if err != nil {
			return nil, err
		}
		res.Outcome, res.NetworkRepaired = RecoverStarted, repaired
	case ins.State.Running:
		res.Outcome = RecoverRunning
		if h := req.GetHealth(); h != nil {
			if h.ContainerId != ins.ID {
				return nil, invalid("health container_id does not match")
			}
			checker := health.Checker{State: r}
			if checker.Check(ctx, h).GetHealthy() {
				res.Outcome = "healthy"
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			} else if req.InspectOnly {
				res.Outcome = "unhealthy"
			} else {
				latest, err := r.cli.ContainerInspect(ctx, ins.ID, client.ContainerInspectOptions{})
				if err != nil {
					return nil, err
				}
				if latest.Container.State == nil || !latest.Container.State.Running || latest.Container.State.Paused || latest.Container.State.StartedAt != ins.State.StartedAt {
					res.Outcome = "changed"
					return res, nil
				}
				grace := max(int(req.GraceSeconds), 1)
				r.stops.Own(ins.ID)
				if _, err := r.cli.ContainerRestart(ctx, ins.ID, client.ContainerRestartOptions{Timeout: &grace}); err != nil {
					return nil, fmt.Errorf("restart unhealthy container: %w", err)
				}
				res.Outcome = RecoverStarted
			}
		}
	default:
		if req.InspectOnly {
			res.Outcome = "exited"
			return res, nil
		}
		// The panel may not know: it restarted, or has not handled the stop event yet.
		if r.stops.Held(ins.ID, stops.ParseTime(ins.State.StartedAt)) {
			res.Outcome = RecoverStoppedOutside
			return res, nil
		}
		repaired, err := r.startReconnected(ctx, ins, req.GetNetworkAliases())
		if err != nil {
			return nil, err
		}
		res.Outcome, res.NetworkRepaired = RecoverStarted, repaired
	}
	return res, nil
}
