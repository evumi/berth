package deploy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// Recovery shares the deployment slot: stop/delete cancels and waits for it, and a
// deployment cannot switch routes underneath a health check or restart.
func (o *Orchestrator) claimRecovery(parent context.Context, i core.Instance) (context.Context, func(), *activeRun) {
	key := i.ServiceID + "|" + i.EnvironmentID
	o.mu.Lock()
	defer o.mu.Unlock()
	if parent.Err() != nil || o.active[key] != nil || o.heldLocked(i.ServiceID, i.EnvironmentID) {
		return parent, nil, nil
	}
	ctx, cancel := context.WithCancelCause(parent)
	ar := &activeRun{cancel: cancel, done: make(chan struct{})}
	o.active[key] = ar
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			cancel(nil)
			o.mu.Lock()
			delete(o.active, key)
			close(ar.done)
			o.mu.Unlock()
			o.Kick()
		})
	}, ar
}

func (o *Orchestrator) runtimeHealthLoop(ctx context.Context) {
	if o.cfg.RuntimeHealthInterval < 0 || o.cfg.RecoverGrace < 0 {
		return
	}
	ticker := time.NewTicker(o.cfg.RuntimeHealthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		live, err := o.store.System().AllLiveInstances(ctx)
		if err != nil {
			continue
		}
		o.pruneRecoveries(live)
		groups := map[string][]core.Instance{}
		for _, i := range live {
			groups[i.ServiceID+"|"+i.EnvironmentID] = append(groups[i.ServiceID+"|"+i.EnvironmentID], i)
		}
		var wg sync.WaitGroup
		slots := make(chan struct{}, 4)
		for _, instances := range groups {
			if ctx.Err() != nil {
				break
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
			}
			if ctx.Err() != nil {
				break
			}
			wg.Go(func() {
				defer func() { <-slots }()
				// Replicas share one service slot; check siblings sequentially so none starves.
				for _, i := range instances {
					o.checkRuntimeHealth(ctx, i)
				}
			})
		}
		wg.Wait()
	}
}

func (o *Orchestrator) checkRuntimeHealth(ctx context.Context, ev core.Instance) {
	ctx, release, own := o.claimRecovery(ctx, ev)
	if release == nil {
		return
	}
	defer release()
	i, _ := o.recoverableRun(ctx, ev, ev.ContainerID, own)
	if i == nil {
		return
	}
	os := o.store.Org(i.OrgID)
	svc, err := os.Service(ctx, i.ServiceID)
	if err != nil || svc.Port == 0 || i.BackendAddr == "" {
		return
	}
	o.recoverMu.Lock()
	r := o.recoveries[i.ID]
	if r == nil || r.node != i.NodeID || r.container != i.ContainerID {
		r = &recovery{node: i.NodeID, container: i.ContainerID}
		o.recoveries[i.ID] = r
	}
	stopped := r.stopped
	o.recoverMu.Unlock()
	if stopped {
		return
	}
	timeout := max(svc.Health.TimeoutSeconds, 1)
	probe, pw := databases.HealthProbe(svc)
	request := &agentpb.RecoverContainer{
		InstanceId: i.ID, ContainerId: i.ContainerID, InspectOnly: true, GraceSeconds: int32(max(svc.StopGrace, 1)),
		Health: &agentpb.CheckHealth{ContainerId: i.ContainerID, BackendAddr: i.BackendAddr,
			Path: svc.Health.Path, IntervalSeconds: 1, TimeoutSeconds: int32(timeout), HealthyThreshold: 2,
			StartTimeoutSeconds: int32(max(2*timeout, 4)), Probe: probe, ProbePasswordEnv: pw},
	}
	call := func() (*agentpb.CommandResult, error) {
		cctx, cancel := context.WithTimeout(ctx, time.Duration(int(request.Health.StartTimeoutSeconds)+int(request.GraceSeconds)+15)*time.Second)
		defer cancel()
		return o.agents.Send(cctx, i.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RecoverContainer{RecoverContainer: request}})
	}
	result, err := call()
	// A disconnected/old agent is unknown, not evidence that the application failed.
	if err != nil || !result.GetOk() || ctx.Err() != nil {
		return
	}
	outcome := result.GetRecoverContainer().GetOutcome()
	if outcome == "healthy" {
		o.recoverMu.Lock()
		weight := r.weight
		r.unhealthySince = time.Time{}
		r.nextRestart = time.Time{}
		o.recoverMu.Unlock()
		if i.Weight == 0 {
			if weight <= 0 {
				weight = 100
			} // persisted withdrawal survives a panel restart
			if os.UpdateInstanceRouting(ctx, i.ID, core.InstanceHealthy, core.InstanceHealthy, weight) == nil {
				o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s passed runtime health checks; traffic restored.", i.ID))
				o.settleRoutes()
			}
		}
		return
	}
	if outcome != "unhealthy" && outcome != "exited" && outcome != "restarting" {
		return
	}
	now := o.cfg.Now()
	o.recoverMu.Lock()
	if r.unhealthySince.IsZero() {
		r.unhealthySince = now
	}
	if i.Weight > 0 {
		r.weight = i.Weight
	}
	// Give a restarted process its configured startup window before intervening again.
	due := now.Sub(r.unhealthySince) >= time.Duration(max(svc.Health.StartTimeoutSecs, 1))*time.Second && !now.Before(r.nextRestart)
	stopped = r.stopped
	o.recoverMu.Unlock()
	if stopped {
		return
	}
	if i.Weight > 0 {
		if os.UpdateInstanceRouting(ctx, i.ID, core.InstanceHealthy, core.InstanceHealthy, 0) != nil {
			return
		}
		o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s failed runtime health checks (%s); traffic withdrawn. Berth will verify recovery before restoring it.", i.ID, outcome))
		o.settleRoutes()
	}
	if !due || outcome == "restarting" || ctx.Err() != nil {
		return
	}
	n, ok, report := o.reserveAttempt(i.ID)
	if !ok {
		if report {
			o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s is still unhealthy: automatic recovery stopped after %d attempts within %s. Redeploy the service to start it again.", i.ID, n, o.cfg.RecoverWindow))
		}
		return
	}
	request.InspectOnly = false // agent rechecks health under the instance lock before restarting
	result, err = call()
	o.recoverMu.Lock()
	r.nextRestart = o.cfg.Now().Add(max(o.recoveryDelayUnlocked(r), time.Duration(max(svc.Health.StartTimeoutSecs, 1))*time.Second))
	o.recoverMu.Unlock()
	if err != nil {
		o.refundAttempt(i.ID)
		return
	}
	if !result.GetOk() {
		o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s runtime recovery failed (attempt %d of %d): %s", i.ID, n, o.cfg.RecoverMaxAttempts, result.GetError()))
		return
	}
	if result.GetRecoverContainer().GetOutcome() == "started" {
		o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s failed to recover health; Berth restarted it (attempt %d of %d). Waiting for healthy probes before restoring traffic.", i.ID, n, o.cfg.RecoverMaxAttempts))
	} else {
		o.refundAttempt(i.ID)
	}
}

func (o *Orchestrator) recoveryDelayUnlocked(r *recovery) time.Duration {
	d := o.cfg.RecoverGrace
	for _, at := range r.attempts {
		if o.cfg.Now().Sub(at) < o.cfg.RecoverWindow {
			d *= 4
		}
	}
	return d
}

// UnhealthyInstances returns, by instance id, when runtime health checks of each instance
// that is failing them started failing (alerting). The state lives in this process only, so
// it starts empty after a panel restart.
func (o *Orchestrator) UnhealthyInstances() map[string]time.Time {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	out := map[string]time.Time{}
	for id, r := range o.recoveries {
		if !r.unhealthySince.IsZero() && !r.stopped {
			out[id] = r.unhealthySince
		}
	}
	return out
}
