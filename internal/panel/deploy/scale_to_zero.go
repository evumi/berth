package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// SleepService scales an eligible stateless HTTP service down to zero production containers
// while preserving its live deployment, configuration, variables, and domains. Incoming HTTP
// traffic for its public hostnames routes to the panel's auto-wake handler until WakeService runs.
func (o *Orchestrator) SleepService(ctx context.Context, orgID, serviceID string) (*core.Service, *PauseReport, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()
	os := o.store.Org(orgID)
	if _, err := os.Service(ctx, serviceID); err != nil {
		return nil, nil, err
	}
	done, ok := o.pauseExclusive(serviceID)
	if !ok {
		return nil, nil, errPauseBusy
	}
	defer done()

	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	if svc.Deleting {
		return nil, nil, fmt.Errorf("service %s is being deleted: %w", svc.ID, core.ErrNotFound)
	}
	if svc.Paused {
		return nil, nil, fmt.Errorf("paused services cannot be put to sleep: %w", core.ErrConflict)
	}
	if err := core.ValidateServiceScaleToZero(svc); err != nil {
		return nil, nil, err
	}
	if !svc.ScaleToZeroActive() {
		return nil, nil, fmt.Errorf("scale_to_zero is not enabled on this service: %w", core.ErrConflict)
	}

	prodEnv, err := findProductionEnv(ctx, os, svc.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	// Hold the production deploy slot so no deployment can dispatch concurrently with sleep.
	hold := svc.ID + "|" + prodEnv.ID
	o.mu.Lock()
	if o.active[hold] != nil || o.heldLocked(svc.ID, prodEnv.ID) {
		o.mu.Unlock()
		return nil, nil, fmt.Errorf("a deployment is currently in progress: %w", core.ErrConflict)
	}
	o.held[hold]++
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		if o.held[hold]--; o.held[hold] <= 0 {
			delete(o.held, hold)
		}
		o.mu.Unlock()
		o.Kick()
	}()
	// Never put a service to sleep while any production deployment is queued or in progress.
	deps, err := os.Deployments(ctx, svc.ID, prodEnv.ID, 20)
	if err != nil {
		return nil, nil, err
	}
	for i := range deps {
		if deps[i].InProgress() {
			return nil, nil, fmt.Errorf("a deployment is currently in progress: %w", core.ErrConflict)
		}
	}
	// Require a live deployment so waking has an image to start from.
	live, err := os.LiveDeployment(ctx, svc.ID, prodEnv.ID)
	if errors.Is(err, core.ErrNotFound) || (err == nil && live.Image == "") {
		return nil, nil, fmt.Errorf("the service has no live container deployment to sleep: %w", core.ErrConflict)
	}
	if err != nil {
		return nil, nil, err
	}

	if !svc.Sleeping {
		if err := os.SetServiceSleeping(ctx, svc.ID, o.cfg.Now()); err != nil {
			return nil, nil, fmt.Errorf("mark service sleeping: %w", err)
		}
	}

	insts, err := os.ServiceInstances(ctx, svc.ID, prodEnv.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("load production instances: %w", err)
	}
	var stop []core.Instance
	for _, i := range insts {
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			if err := os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0); err != nil {
				return nil, nil, fmt.Errorf("drain instance: %w", err)
			}
			i.State, i.Weight = core.InstanceDraining, 0
			stop = append(stop, i)
		}
	}
	if err := o.refresh(ctx); err != nil {
		o.log.Warn("sleep service: routes", "service", svc.ID, "err", err)
	}
	rep := &PauseReport{}
	rep.ContainersStopped, rep.ContainersQueued = o.stopAll(ctx, os, stop, map[string]int{svc.ID: svc.StopGrace})
	o.log.Info("service sleeping (scale-to-zero)", "org", orgID, "service", svc.ID, "stopped", rep.ContainersStopped, "queued", rep.ContainersQueued)
	svc, err = os.Service(ctx, svc.ID)
	return svc, rep, err
}

// WakeService clears the Scale-to-Zero sleep mark and queues a zero-rebuild wake deployment
// using the last live production deployment's image. Concurrent wake calls coalesce cleanly:
// if a non-terminal production deployment already exists, it is returned directly.
func (o *Orchestrator) WakeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, *core.Deployment, error) {
	os := o.store.Org(orgID)
	if _, err := os.Service(ctx, serviceID); err != nil {
		return nil, nil, err
	}
	done, ok := o.pauseExclusive(serviceID)
	if !ok {
		return nil, nil, errPauseBusy
	}
	defer done()

	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	if svc.Deleting {
		return nil, nil, fmt.Errorf("service %s is being deleted: %w", svc.ID, core.ErrNotFound)
	}
	if svc.Paused {
		return nil, nil, core.ErrServicePaused
	}
	prodEnv, err := findProductionEnv(ctx, os, svc.ProjectID)
	if err != nil {
		return nil, nil, err
	}

	now := o.cfg.Now()
	prevSleepingAt := svc.SleepingAt
	clearedSleep := false
	restoreSleep := func() {
		if clearedSleep && !prevSleepingAt.IsZero() {
			_ = os.SetServiceSleeping(ctx, svc.ID, prevSleepingAt)
		}
	}
	if svc.Sleeping {
		if err := os.SetServiceSleeping(ctx, svc.ID, time.Time{}); err != nil {
			return nil, nil, fmt.Errorf("clear service sleep: %w", err)
		}
		clearedSleep = true
	}
	_ = os.UpdateServiceLastActive(ctx, svc.ID, now)

	// Coalesce if a deployment is already queued or in flight (ignoring approval-held releases).
	deps, err := os.Deployments(ctx, svc.ID, prodEnv.ID, 20)
	if err != nil {
		restoreSleep()
		return nil, nil, err
	}
	for i := range deps {
		if deps[i].InProgress() {
			svc, err = os.Service(ctx, svc.ID)
			return svc, &deps[i], err
		}
	}

	// If healthy production instances are already running, nothing to queue.
	insts, err := os.ServiceInstances(ctx, svc.ID, prodEnv.ID)
	if err != nil {
		restoreSleep()
		return nil, nil, err
	}
	for _, i := range insts {
		if i.State == core.InstanceHealthy && i.Weight > 0 {
			svc, err = os.Service(ctx, svc.ID)
			return svc, nil, err
		}
	}

	live, err := os.LiveDeployment(ctx, svc.ID, prodEnv.ID)
	if errors.Is(err, core.ErrNotFound) || (err == nil && live.Image == "") {
		svc, err = os.Service(ctx, svc.ID)
		return svc, nil, err
	}
	if err != nil {
		restoreSleep()
		return nil, nil, err
	}

	d := &core.Deployment{
		ID:            newID("dep_"),
		OrgID:         svc.OrgID,
		ProjectID:     svc.ProjectID,
		ServiceID:     svc.ID,
		EnvironmentID: prodEnv.ID,
		Status:        core.DeployQueued,
		Trigger:       core.TriggerWake,
		CreatedBy:     by,
		CreatedAt:     now,
		RollbackOf:    live.ID,
		CommitSHA:     live.CommitSHA,
		CommitMessage: live.CommitMessage,
	}
	if err := os.CreateDeployment(ctx, d); err != nil {
		restoreSleep()
		return nil, nil, err
	}
	o.event(ctx, os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to wake sleeping service from deployment %s.", live.ID))
	if err := o.refresh(ctx); err != nil {
		o.log.Warn("wake service: routes", "service", svc.ID, "err", err)
	}
	o.Kick()
	o.log.Info("service waking (scale-to-zero)", "org", orgID, "service", svc.ID, "deployment", d.ID, "by", by)
	svc, err = os.Service(ctx, svc.ID)
	return svc, d, err
}

func findProductionEnv(ctx context.Context, os store.OrgStore, projectID string) (*core.Environment, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction && !envs[i].CapabilityScope && envs[i].Status != core.EnvDeleted {
			return &envs[i], nil
		}
	}
	return nil, core.ErrNotFound
}

// sweepSleeping stops straggler production instances of Scale-to-Zero services marked sleeping
// (for example on a node that was unreachable when SleepService ran and later reconnected).
func (o *Orchestrator) sweepSleeping(ctx context.Context, live []core.Instance, nodeID string) {
	candidates, err := o.store.System().ScaleToZeroServices(ctx)
	if err != nil || len(candidates) == 0 {
		return
	}
	type key struct{ org, svc string }
	running := map[key]bool{}
	for _, i := range live {
		if nodeID == "" || i.NodeID == nodeID {
			running[key{i.OrgID, i.ServiceID}] = true
		}
	}
	for _, s := range candidates {
		if !s.Sleeping || !running[key{s.OrgID, s.ID}] {
			continue
		}
		o.sweepSleepingService(ctx, s.OrgID, s.ID)
	}
}

func (o *Orchestrator) sweepSleepingService(ctx context.Context, orgID, serviceID string) {
	done, ok := o.pauseExclusive(serviceID)
	if !ok {
		return
	}
	defer done()
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil || !svc.Sleeping || svc.Deleting || svc.Paused {
		return
	}
	prodEnv, err := findProductionEnv(ctx, os, svc.ProjectID)
	if err != nil {
		return
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, prodEnv.ID)
	if err != nil {
		return
	}
	var stop []core.Instance
	for _, i := range insts {
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			_ = os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0)
			i.State, i.Weight = core.InstanceDraining, 0
			stop = append(stop, i)
		}
	}
	if len(stop) == 0 {
		return
	}
	o.log.Info("stopping straggler containers of a sleeping Scale-to-Zero service", "service", svc.ID, "count", len(stop))
	_ = o.refresh(ctx)
	o.stopAll(ctx, os, stop, map[string]int{svc.ID: svc.StopGrace})
}
