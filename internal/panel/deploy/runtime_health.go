package deploy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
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
	ar := &activeRun{cancel: cancel, done: make(chan struct{}), recovery: true}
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
	// The loop ticks at the recheck cadence; healthy instances are still checked only every
	// RuntimeHealthInterval (healthCheckDue).
	ticker := time.NewTicker(o.cfg.RuntimeHealthRecheck)
	defer ticker.Stop()
	checked := map[string]time.Time{} // instance id -> last check, rebuilt from the live set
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
		now := o.cfg.Now()
		next := make(map[string]time.Time, len(live))
		groups := map[string][]core.Instance{}
		for _, i := range live {
			next[i.ID] = checked[i.ID]
			if !o.healthCheckDue(i, checked[i.ID], now) {
				continue
			}
			next[i.ID] = now
			groups[i.ServiceID+"|"+i.EnvironmentID] = append(groups[i.ServiceID+"|"+i.EnvironmentID], i)
		}
		checked = next
		var wg sync.WaitGroup
		slots := make(chan struct{}, 24)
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

// healthCheckDue reports whether instance i should be probed now. A failing instance, and one
// that waits without traffic for its next checks (its container just started again), is probed at the recheck cadence: a withdrawal is confirmed, and traffic restored, within
// seconds instead of a whole RuntimeHealthInterval. Once its restart budget is spent nothing
// is pending any more, so it falls back to the normal interval.
func (o *Orchestrator) healthCheckDue(i core.Instance, last, now time.Time) bool {
	if last.IsZero() || now.Sub(last) >= o.cfg.RuntimeHealthInterval {
		return true
	}
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[i.ID]
	if r != nil && (r.stopped || r.exhausted) {
		return false
	}
	return r != nil && !r.unhealthySince.IsZero() || i.Weight == 0 && i.BackendAddr != "" && i.State == core.InstanceHealthy
}

// runtimeHealthConfirm is how many consecutive failed checks withdraw a running instance.
// One failed probe window (2x the health timeout) is as often a stall (a GC pause, a CPU
// burst) as a failure, and the ingress health checks (Traefik, the edge pool) already stop
// sending requests to a backend that does not answer.
const runtimeHealthConfirm = 2

// shouldWithdraw decides whether a failing routed instance loses its traffic. A process that
// is gone serves nothing and leaves at once. A running one that fails its probes leaves once
// the failure is confirmed, but never as the last routed replica of its service: when every
// replica stalls together, withdrawing all of them turns a slow service into a 503 page and
// takes the backends out of the ingress pool, whose own checks would have restored them on
// the first answer. The last replica leaves only when a restart is due (a sustained failure).
// last is true only when the sibling lookup succeeded and found no other serving replica.
func (o *Orchestrator) shouldWithdraw(ctx context.Context, os store.OrgStore, i core.Instance, outcome string, failures int, due bool) (withdraw, last bool) {
	switch {
	case outcome != "unhealthy" || due:
		return true, false
	case failures < runtimeHealthConfirm:
		return false, false
	}
	siblings, err := os.ServiceInstances(ctx, i.ServiceID, i.EnvironmentID)
	if err != nil {
		return false, false // unknown: keep serving, the ingress check still applies
	}
	for _, s := range siblings {
		if s.ID == i.ID || !routing.Routable(s) {
			continue
		}
		// The router drops replicas on nodes that are out of service, so only an online node
		// counts. This is stricter than the router's disconnect grace, which errs toward
		// keeping this replica.
		if n, err := o.store.System().Node(ctx, s.NodeID); err == nil && n.Status == core.NodeOnline {
			return true, false
		}
	}
	return false, true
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
	if o.networkRepairWaiting(i.ID) {
		o.scheduleNetworkRepair(*i, i.NodeID, i.ContainerID) // runs once this check releases the service
		return
	}
	os := o.store.Org(i.OrgID)
	svc, err := os.Service(ctx, i.ServiceID)
	if err != nil || !probed(i) {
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
	// An instance stopped outside Berth is still checked: its traffic is withdrawn (below), it is
	// never restarted, and it gets its traffic back once its operator starts it again.
	timeout := max(svc.Health.TimeoutSeconds, 1)
	// A routed instance stays with one answer in the window: two in a row inside 2x the
	// timeout made one slow response a failure. A withdrawn one needs two to get traffic back.
	threshold := int32(2)
	if i.Weight > 0 {
		threshold = 1
	}
	request := &agentpb.RecoverContainer{
		InstanceId: i.ID, ContainerId: i.ContainerID, InspectOnly: true, GraceSeconds: int32(max(svc.StopGrace, 1)),
		Health: WithProbeHost(ctx, os, svc, i.EnvironmentID, HealthProbe(svc, i, &agentpb.CheckHealth{ContainerId: i.ContainerID, BackendAddr: i.BackendAddr,
			Path: svc.Health.Path, IntervalSeconds: 1, TimeoutSeconds: int32(timeout), HealthyThreshold: threshold,
			StartTimeoutSeconds: int32(max(2*timeout, 4))})),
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
		r.failures, r.holding = 0, false
		r.exhausted = false
		r.spentReason = ""
		r.attempts, r.engine = nil, nil
		r.reasonKind = reasonNone
		o.recoverMu.Unlock()
		o.setHealthReason(ctx, os, i, "") // passing again: the console shows it healthy
		// A background service (no port) has no traffic to restore.
		if i.Weight == 0 && i.BackendAddr != "" {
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
	r.failures++
	if i.Weight > 0 {
		r.weight = i.Weight
	}
	// Give a restarted process its configured startup window before intervening again.
	due := now.Sub(r.unhealthySince) >= time.Duration(max(svc.Health.StartTimeoutSecs, 1))*time.Second && !now.Before(r.nextRestart)
	stopped = r.stopped
	failures := r.failures
	spent := r.spentReason
	o.recoverMu.Unlock()
	reason := func(last bool) string {
		if spent != "" && !stopped {
			return spent // the budget ran out: that is what the operator must act on
		}
		if !stopped {
			o.recoverMu.Lock()
			if cur := o.recoveries[i.ID]; cur == r && cur.reasonKind == reasonNone {
				cur.reasonKind = reasonProbeFailed
			}
			o.recoverMu.Unlock()
		}
		return runtimeFailureReason(outcome, stopped, last)
	}
	if i.Weight == 0 || i.BackendAddr == "" || stopped {
		// Not routed (a background service, or one already withdrawn), or stopped outside
		// Berth: nothing else tells the console.
		o.setHealthReason(ctx, os, i, reason(false))
	}
	if i.Weight > 0 && i.BackendAddr != "" {
		if withdraw, last := o.shouldWithdraw(ctx, os, *i, outcome, failures, due); !withdraw {
			o.recoverMu.Lock()
			report := last && !r.holding
			r.holding = r.holding || report
			o.recoverMu.Unlock()
			if last {
				o.setHealthReason(ctx, os, i, reason(true))
			}
			if report {
				o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s is failing runtime health checks (%s) but is the last replica serving traffic; it keeps its traffic and the ingress health check decides per backend. Berth restarts it if it does not recover.", i.ID, outcome))
			}
		} else {
			if ctx.Err() != nil || os.UpdateInstanceRouting(ctx, i.ID, core.InstanceHealthy, core.InstanceHealthy, 0) != nil {
				return
			}
			o.setHealthReason(ctx, os, i, reason(false))
			o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s failed runtime health checks (%s); traffic withdrawn. Berth will verify recovery before restoring it.", i.ID, outcome))
			o.settleRoutes()
		}
	}
	if stopped || !due || outcome == "restarting" || ctx.Err() != nil {
		return
	}
	n, ok, report := o.reserveAttempt(i.ID, causeCrash)
	if !ok {
		if report {
			o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s is still unhealthy: automatic recovery stopped after %d attempts within %s. Redeploy the service to start it again.", i.ID, n, o.cfg.RecoverWindow))
			o.setSpentReason(ctx, os, i, fmt.Sprintf("%s Automatic restarts stopped after %d attempts within %s; redeploy the service to start it again.", runtimeFailureReason(outcome, stopped, false), n, o.cfg.RecoverWindow))
		}
		return
	}
	request.NetworkAliases = o.networkAliases(ctx, i)
	request.InspectOnly = false // agent rechecks health under the instance lock before restarting
	// The engine's restart emits a stop event: it is Berth's, not an operator's.
	o.markRestarting(i.NodeID, i.ID, i.ContainerID, o.cfg.Now().Add(time.Duration(int(request.Health.StartTimeoutSeconds)+int(request.GraceSeconds)+15)*time.Second+restartWindow))
	result, err = call()
	o.markRestarting(i.NodeID, i.ID, i.ContainerID, o.cfg.Now().Add(restartWindow))
	o.recoverMu.Lock()
	r.nextRestart = o.cfg.Now().Add(max(o.recoveryDelayLocked(r), time.Duration(max(svc.Health.StartTimeoutSecs, 1))*time.Second))
	o.recoverMu.Unlock()
	if err != nil {
		o.refundAttempt(i.ID)
		return
	}
	if !result.GetOk() {
		o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s runtime recovery failed (attempt %d of %d): %s", i.ID, n, o.cfg.RecoverMaxAttempts, result.GetError()))
		return
	}
	if result.GetRecoverContainer().GetNetworkRepaired() {
		o.takeNetworkLost(i.ID)
	}
	if result.GetRecoverContainer().GetOutcome() == "started" {
		o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf("Instance %s failed to recover health; Berth restarted it (attempt %d of %d). Waiting for healthy probes before restoring traffic.%s", i.ID, n, o.cfg.RecoverMaxAttempts, networkRepairedNote(result.GetRecoverContainer())))
	} else {
		o.refundAttempt(i.ID)
		if result.GetRecoverContainer().GetOutcome() == "stopped_outside" {
			o.noteStoppedOutside(ctx, *i, i.ContainerID)
		}
	}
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

// runtimeFailureReason is the short text the instance shows while a runtime check fails. last:
// the instance keeps its traffic only because it is its service's last routed replica.
func runtimeFailureReason(outcome string, stopped, last bool) string {
	switch {
	case stopped:
		return stoppedOutsideReason
	case outcome == "exited":
		return "The container is not running."
	case outcome == "restarting":
		return "The container is restarting."
	case last:
		return "The container runs but fails its runtime health check; it keeps its traffic only as the last replica serving."
	}
	return "The container runs but fails its runtime health check, so its traffic was withdrawn."
}
