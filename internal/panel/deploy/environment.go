package deploy

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
)

// StatusHook is told about every deployment status change the orchestrator records (GitHub
// commit statuses and PR comments, P1). It is called synchronously from the orchestrator, so
// implementations must only enqueue work and return at once; they reload the deployment from
// the store, so a late call never reports a stale status.
type StatusHook interface {
	DeploymentStatus(orgID, deploymentID string, status core.DeployStatus)
}

// SetStatusHook installs h (nil removes it). Call before Run.
func (o *Orchestrator) SetStatusHook(h StatusHook) {
	o.hub.mu.Lock()
	o.hub.onStatus = nil
	if h != nil {
		o.hub.onStatus = h.DeploymentStatus
	}
	o.hub.mu.Unlock()
}

// StopEnvironment stops and removes every instance of every service in one environment (preview
// teardown and sleep). Deployment rows stay, so a sleeping preview can be woken from the images
// of its last live deployments. Queued and running deployments of the environment are cancelled.
func (o *Orchestrator) StopEnvironment(ctx context.Context, orgID, envID string) error {
	os := o.store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	// Cancel and wait for running deployments first: their failure handling would otherwise
	// put old instances back into the routes after they are stopped here.
	defer o.stopRuns(ctx, "|"+env.ID, errEnvironmentStopped)()

	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return fmt.Errorf("list services: %w", err)
	}
	var stop []core.Instance
	for _, svc := range svcs {
		if ds, err := os.Deployments(ctx, svc.ID, env.ID, 100); err == nil {
			for _, d := range ds {
				if d.Status == core.DeployQueued {
					if os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", o.cfg.Now()) == nil {
						o.hub.publish(orgID, d.ID, core.DeployUpdate{Status: core.DeployCancelled})
					}
				}
			}
		}
		insts, err := os.ServiceInstances(ctx, svc.ID, env.ID)
		if err != nil {
			return fmt.Errorf("load instances: %w", err)
		}
		for _, i := range insts {
			switch i.State {
			case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
				if err := os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0); err != nil {
					return fmt.Errorf("update instance: %w", err)
				}
				stop = append(stop, i)
			}
		}
	}
	routeErr := o.refresh(ctx)
	for _, i := range stop {
		grace := 10
		for _, svc := range svcs {
			if svc.ID == i.ServiceID && svc.StopGrace > 0 {
				grace = svc.StopGrace
			}
		}
		o.unkeep(i.ID)
		i.State, i.Weight = core.InstanceDraining, 0
		o.stopInstance(ctx, os, i, grace, core.InstanceStopped) // left draining (and queued) if it cannot be stopped now
	}
	if routeErr != nil {
		return fmt.Errorf("instances stopped, but %w", routeErr)
	}
	return nil
}
