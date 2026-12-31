package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/store"
)

// Container recovery: Docker's on-failure policy restarts a crashed container, but not one
// whose restart manager was cancelled (`docker kill -s <signal>`), that used up its retries, or
// that exited while the node was away. A live instance in that state serves nothing until
// someone redeploys. The panel starts such a container again, a bounded number of times, and
// only while the instance is still meant to serve. The agent checks and starts in one step, so
// a container Docker is restarting is never started twice.

// healthReasonKind identifies why Berth recorded a health reason on an instance, so a manual
// container start or passing probe can clear it without matching prose.
type healthReasonKind int

const (
	reasonNone healthReasonKind = iota
	reasonStoppedOutside
	reasonRestartsSpent
	reasonProbeFailed
)

// recovery is the per-instance state; it lives in memory only (a panel restart resets the
// budget, and the reconnect Hellos that follow find what is still down).
type recovery struct {
	node           string
	container      string
	cancel         context.CancelFunc // pending attempt; nil when none is scheduled
	gen            int                // tells a cancelled attempt from the current one
	attempts       []time.Time
	engine         []time.Time // starts after the engine came back; not counted as attempts
	stopped        bool        // `docker stop` outside Berth: honoured, never undone
	exhausted      bool        // the budget ran out; reported once
	unhealthySince time.Time
	nextRestart    time.Time
	weight         int
	failures       int       // consecutive failed runtime health checks
	holding        bool      // kept routed as the last replica while failing; reported once
	restartingTill time.Time // Berth's own restart is in flight: the stop event it causes is not an operator's
	spentReason    string    // the health reason written when the budget ran out; kept while it stays out
	reasonKind     healthReasonKind
	networkLost    bool // the container runs without its network: the next attempt restarts it
	lossReported   bool // a lost network Berth does not repair itself; reported once
}

// scheduleRecovery arms one attempt for the instance after delay, unless one is pending or the
// instance must not be recovered any more. Only the instance's own node and container count.
func (o *Orchestrator) scheduleRecovery(inst core.Instance, nodeID, containerID string, delay time.Duration) {
	o.scheduleRecoveryOf(inst, nodeID, containerID, delay, causeCrash)
}

// scheduleCleanRestart arms the restart of a clean exit (cleanRestart) after cleanExitDelay; the
// attempt does not count against the budget.
func (o *Orchestrator) scheduleCleanRestart(inst core.Instance, nodeID, containerID string) {
	o.scheduleRecoveryOf(inst, nodeID, containerID, cleanExitDelay, causeCleanExit)
}

// scheduleNetworkRepair arms the recovery of a running container that lost its environment
// network (RunningContainer.network_lost). It counts against the budget like any other.
func (o *Orchestrator) scheduleNetworkRepair(inst core.Instance, nodeID, containerID string) {
	o.recoverMu.Lock()
	r := o.recoveries[inst.ID]
	if r == nil || r.container != containerID || r.node != nodeID {
		r = &recovery{node: nodeID, container: containerID}
		o.recoveries[inst.ID] = r
	}
	r.networkLost = true
	o.recoverMu.Unlock()
	o.scheduleRecovery(inst, nodeID, containerID, 0)
}

// takeNetworkLost reads and clears the mark scheduleNetworkRepair left.
func (o *Orchestrator) takeNetworkLost(instID string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || !r.networkLost {
		return false
	}
	r.networkLost = false
	return true
}

func (o *Orchestrator) markNetworkLost(instID string) {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	if r := o.recoveries[instID]; r != nil {
		r.networkLost = true
	}
}

// networkRepairWaiting reports a repair that was skipped, because a deployment held the service,
// and that nothing has armed since. The runtime health loop arms it again.
func (o *Orchestrator) networkRepairWaiting(instID string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	return r != nil && r.networkLost && r.cancel == nil && !r.stopped && !r.exhausted
}

// reportLossOnce is true the first time it is called for a container.
func (o *Orchestrator) reportLossOnce(instID, nodeID, containerID string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || r.container != containerID || r.node != nodeID {
		r = &recovery{node: nodeID, container: containerID}
		o.recoveries[instID] = r
	}
	first := !r.lossReported
	r.lossReported = true
	return first
}

// networkAliases are the names a new container of inst would get on its environment's network
// (appSpec, cluster.go), for one that lost them. nil when they cannot be told.
func (o *Orchestrator) networkAliases(ctx context.Context, inst *core.Instance) []string {
	os := o.store.Org(inst.OrgID)
	svc, err := os.Service(ctx, inst.ServiceID)
	if err != nil {
		return nil
	}
	env, err := os.Environment(ctx, inst.EnvironmentID)
	if err != nil {
		return nil
	}
	aliases := []string{svc.Slug}
	if databases.Replicated(svc) && inst.Member != databases.ProxyMember {
		aliases = memberAliases(svc, inst.Member)
	} else if duckdb.PeerAddressed(svc) {
		aliases = append(aliases, duckdb.InstanceAlias(svc.Slug, inst.ID))
	}
	return serviceNetworkAliases(aliases, svc, env)
}

// memberAliases are a database member's names: its own, and the service's when clients reach
// members without a proxy.
func memberAliases(svc *core.Service, m int) []string {
	aliases := []string{databases.MemberAlias(svc.Slug, m)}
	if !databases.UsesProxy(svc.Source.DatabaseKind) {
		aliases = append(aliases, svc.Slug)
	}
	return aliases
}

// networkRepairedNote ends a recovery's timeline entry when the container had lost its network.
func networkRepairedNote(r *agentpb.RecoverContainerResult) string {
	if !r.GetNetworkRepaired() {
		return ""
	}
	return " Its environment network was missing and was reconnected (a fault in Docker 29.0 to 29.9 after a failed start; Docker 29.10 fixes it)."
}

func (o *Orchestrator) scheduleRecoveryOf(inst core.Instance, nodeID, containerID string, delay time.Duration, cause recoveryCause) {
	if o.cfg.RecoverGrace < 0 || inst.NodeID != nodeID || containerID == "" ||
		(inst.ContainerID != "" && inst.ContainerID != containerID) {
		return
	}
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[inst.ID]
	if r == nil || r.container != containerID || r.node != nodeID {
		r = &recovery{node: nodeID, container: containerID}
		o.recoveries[inst.ID] = r
	}
	if r.cancel != nil || r.stopped || r.exhausted {
		return
	}
	if o.runCtx.Err() != nil {
		return // shutting down; the next Hello reports the container again
	}
	ctx, cancel := context.WithCancel(o.runCtx)
	r.gen++
	r.cancel = cancel
	gen := r.gen
	o.bg.Go(func() {
		defer cancel()
		if err := o.cfg.Sleep(ctx, delay); err != nil {
			return
		}
		if !o.takeRecovery(inst.ID, gen) {
			return
		}
		o.attemptRecovery(ctx, inst, containerID, cause)
	})
}

// takeRecovery clears the pending attempt gen, reporting false when it was cancelled.
func (o *Orchestrator) takeRecovery(instID string, gen int) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || r.gen != gen || r.cancel == nil {
		return false
	}
	r.cancel = nil
	return true
}

// cancelRecovery drops a pending attempt: Docker or an operator started the container.
// When the container had been stopped outside Berth or its restart budget was spent, the start
// is an explicit manual start and resets recovery state so the container can be monitored and
// recovered again. It returns the health reason kind carried before the start.
func (o *Orchestrator) cancelRecovery(nodeID, instID, containerID string) healthReasonKind {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || r.node != nodeID || r.container != containerID {
		return reasonNone
	}
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	kind := r.reasonKind
	if r.stopped || r.exhausted {
		r.stopped = false // an explicit start re-enables recovery after an operator stop or spent budget
		r.exhausted = false
		r.spentReason = ""
		r.attempts = nil
		r.reasonKind = reasonNone
	}
	r.unhealthySince = time.Time{} // every new process gets its startup grace, never traffic
	r.failures, r.holding = 0, false
	return kind
}

// stoppedOutside keeps a container stopped: an explicit `docker stop` (the panel's own stops
// drain the instance first, so OnEvent only sees one for an instance that still serves), or a
// stop the panel made to close a port (external.go).
func (o *Orchestrator) stoppedOutside(nodeID, instID, containerID string) {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || r.container != containerID || r.node != nodeID {
		r = &recovery{node: nodeID, container: containerID}
		o.recoveries[instID] = r
	}
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.stopped = true
	r.reasonKind = reasonStoppedOutside
}

// pruneRecoveries forgets instances that are no longer live.
func (o *Orchestrator) pruneRecoveries(live []core.Instance) {
	ids := make(map[string]bool, len(live))
	for _, i := range live {
		ids[i.ID] = true
	}
	o.recoverMu.Lock()
	for id, r := range o.recoveries {
		if !ids[id] {
			if r.cancel != nil {
				r.cancel()
			}
			delete(o.recoveries, id)
		}
	}
	o.recoverMu.Unlock()
	o.forgetExits(ids)
}

// reserveAttempt counts one attempt against the budget. It returns false, and whether the
// caller should report that recovery stopped, when the budget is spent.
func (o *Orchestrator) reserveAttempt(instID string, cause recoveryCause) (n int, ok, report bool) {
	now := o.cfg.Now()
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || r.stopped || r.exhausted {
		return 0, false, false
	}
	switch cause {
	case causeCleanExit:
		return 0, true, false // not counted (n 0)
	case causeEngine:
		// Not counted either, up to a limit of its own: a container whose start brings the
		// engine down must not do so for ever.
		r.engine = slices.DeleteFunc(r.engine, func(at time.Time) bool { return now.Sub(at) >= o.cfg.RecoverWindow })
		if len(r.engine) < o.cfg.RecoverMaxAttempts {
			r.engine = append(r.engine, now)
			return 0, true, false
		}
	}
	kept := r.attempts[:0]
	for _, at := range r.attempts {
		if now.Sub(at) < o.cfg.RecoverWindow {
			kept = append(kept, at)
		}
	}
	r.attempts = kept
	if len(r.attempts) >= o.cfg.RecoverMaxAttempts {
		r.exhausted = true
		return len(r.attempts), false, true
	}
	r.attempts = append(r.attempts, now)
	return len(r.attempts), true, false
}

// recoveryDelay is the wait before the next attempt: the grace, times 4 per attempt already
// made in the window, at most a quarter of the window (30 s, 2 min, 7.5 min with the defaults).
func (o *Orchestrator) recoveryDelay(instID string) time.Duration {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	return o.recoveryDelayLocked(o.recoveries[instID])
}

func (o *Orchestrator) recoveryDelayLocked(r *recovery) time.Duration {
	d := o.cfg.RecoverGrace
	limit := max(o.cfg.RecoverWindow/4, o.cfg.RecoverGrace)
	if r != nil {
		now := o.cfg.Now()
		for _, at := range r.attempts {
			if now.Sub(at) < o.cfg.RecoverWindow {
				d *= 4
				if limit > 0 && d > limit {
					return limit
				}
			}
		}
	}
	// Capped well inside the window: a wait longer than the window (32 min after three
	// attempts with the defaults) let every earlier attempt age out before the next one was
	// counted, so a crash loop never spent its budget and never said so.
	// Never below the configured grace itself.
	if limit > 0 && d > limit {
		d = limit
	}
	return d
}

// recoverable re-reads everything that decides whether the instance should still serve: the
// copy the event came with may be stale by the time the grace has passed.
func (o *Orchestrator) recoverable(ctx context.Context, ev core.Instance, containerID string) (*core.Instance, string) {
	return o.recoverableRun(ctx, ev, containerID, nil)
}

func (o *Orchestrator) recoverableRun(ctx context.Context, ev core.Instance, containerID string, own *activeRun) (*core.Instance, string) {
	os := o.store.Org(ev.OrgID)
	inst, err := os.Instance(ctx, ev.ID)
	if err != nil {
		return nil, "instance not found"
	}
	if inst.NodeID != ev.NodeID || (inst.ContainerID != "" && inst.ContainerID != containerID) {
		return nil, "instance moved"
	}
	if inst.State != core.InstanceHealthy {
		return nil, "instance is " + string(inst.State)
	}
	o.mu.Lock()
	// Not o.inflight: a run leaves its serving instances marked after it ends.
	ar := o.active[inst.ServiceID+"|"+inst.EnvironmentID]
	busy := (ar != nil && ar != own) || o.heldLocked(inst.ServiceID, inst.EnvironmentID)
	_, kept := o.kept[inst.ID]
	o.mu.Unlock()
	if busy || kept {
		return nil, "a deployment or stop of the service is in progress"
	}
	// A database keeps its proxies across deployments, so a proxy may carry an older one.
	proxy := inst.Member == databases.ProxyMember
	d, err := os.LiveDeployment(ctx, inst.ServiceID, inst.EnvironmentID)
	if err != nil || (d.ID != inst.DeploymentID && !proxy) || d.Status != core.DeployLive {
		return nil, "deployment is not the live one"
	}
	ds, err := os.Deployments(ctx, inst.ServiceID, inst.EnvironmentID, 20)
	if err != nil {
		return nil, "deployments unavailable"
	}
	for _, x := range ds {
		// A release held for approval may wait for hours; the instance is recovered meanwhile.
		if x.InProgress() {
			return nil, "a newer deployment is queued or running"
		}
	}
	svc, err := os.Service(ctx, inst.ServiceID)
	if err != nil || svc.Deleting {
		return nil, "service is deleted"
	}
	if svc.Paused {
		return nil, "service is paused"
	}
	// A database member restarts in place like any container, which is all a node reboot
	// needs: nothing else starts it again, and Postgres, MySQL and MongoDB members keep the role
	// they were created with (the panel promotes none behind a deployment's back). Redis and
	// libSQL clusters with more members promote a replica when a node goes away, so starting the
	// old primary in place could split them: those redeploy (lifecycle.go).
	if !proxy && autoPromoting(svc) {
		return nil, "database cluster members have their own recovery"
	}
	env, err := os.Environment(ctx, inst.EnvironmentID)
	if err != nil || env.Status != core.EnvActive || (svc.Sleeping && env.Kind == core.EnvProduction) {
		return nil, "environment is not active"
	}
	if len(svc.Volumes) > 0 && !proxy {
		// Single writer: nothing else of the service may hold its volumes. A database's proxy
		// mounts none, so after a node reboot it must not keep the database itself down.
		others, err := os.ServiceInstances(ctx, inst.ServiceID, inst.EnvironmentID)
		if err != nil {
			return nil, "instances unavailable"
		}
		for _, x := range others {
			// Every cluster member has its own volume; a proxy has none.
			if x.Member != inst.Member {
				continue
			}
			if svc.VolumeOverlap && svc.Source.Type != core.SourceDatabase && x.DeploymentID == inst.DeploymentID {
				continue
			}
			if x.ID != inst.ID && (x.State == core.InstanceStarting || x.State == core.InstanceHealthy || x.State == core.InstanceDraining) {
				return nil, "another instance of the service holds its volumes"
			}
		}
	}
	return inst, ""
}

// attemptRecovery runs one attempt and, when the start itself failed, arms the next one.
func (o *Orchestrator) attemptRecovery(ctx context.Context, ev core.Instance, containerID string, cause recoveryCause) {
	ctx, release, own := o.claimRecovery(ctx, ev)
	if release == nil {
		// A reboot exits every instance of a service at once (a database and its proxy): wait for
		// the other recovery instead of leaving this one to the runtime health loop.
		if done := o.recoveryInFlight(ev); done != nil {
			select {
			case <-done:
				o.scheduleRecoveryOf(ev, ev.NodeID, containerID, 0, cause)
			case <-ctx.Done():
			}
			return
		}
		o.retryAfterDeployment(ctx, ev, containerID, cause)
		return
	}
	defer release()
	rctx, cancel := context.WithTimeout(ctx, o.cfg.RunTimeout)
	defer cancel()
	inst, why := o.recoverableRun(rctx, ev, containerID, own)
	if inst == nil {
		o.log.Debug("container recovery skipped", "instance", ev.ID, "reason", why)
		release()
		o.retryAfterDeployment(ctx, ev, containerID, cause)
		return
	}
	os := o.store.Org(inst.OrgID)
	n, ok, report := o.reserveAttempt(inst.ID, cause)
	if !ok {
		if report {
			o.event(rctx, os, inst.DeploymentID, "", fmt.Sprintf(
				"Instance %s keeps exiting: automatic recovery stopped after %d attempts within %s. Redeploy the service to start it again.",
				inst.ID, n, o.cfg.RecoverWindow))
			o.setSpentReason(rctx, os, inst, fmt.Sprintf("Not running: automatic restarts stopped after %d attempts within %s. Redeploy the service to start it again.", n, o.cfg.RecoverWindow))
			o.log.Warn("container recovery budget spent", "instance", inst.ID, "attempts", n)
		}
		return
	}
	req := &agentpb.RecoverContainer{InstanceId: inst.ID, ContainerId: containerID, NetworkAliases: o.networkAliases(rctx, inst)}
	lost := o.takeNetworkLost(inst.ID)
	if lost {
		if svc, err := os.Service(rctx, inst.ServiceID); err == nil {
			req.GraceSeconds = int32(svc.StopGrace)
		}
		// The agent waits up to the stop grace, which may be longer than RunTimeout.
		wait := o.cfg.RunTimeout + time.Duration(req.GraceSeconds)*time.Second
		var done context.CancelFunc
		rctx, done = context.WithTimeout(ctx, wait)
		defer done()
		// The restart emits a stop event: it is Berth's, not an operator's.
		o.markRestarting(inst.NodeID, inst.ID, containerID, o.cfg.Now().Add(wait+restartWindow))
	}
	res, err := o.agents.Send(rctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RecoverContainer{RecoverContainer: req}})
	if lost {
		o.markRestarting(inst.NodeID, inst.ID, containerID, o.cfg.Now().Add(restartWindow))
	}
	if err != nil {
		// Not delivered (old agent, node away): no attempt was made. The node's next Hello
		// reports the container again.
		if n > 0 {
			o.refundAttempt(inst.ID)
		}
		o.log.Info("container recovery not sent", "instance", inst.ID, "node", inst.NodeID, "err", err)
		return
	}
	if !res.GetOk() {
		attempt := fmt.Sprintf("attempt %d of %d", n, o.cfg.RecoverMaxAttempts)
		if n == 0 {
			attempt = "restart after a clean exit"
			if cause == causeEngine {
				attempt = "restart after the container engine came back"
			}
		}
		msg := "Instance %s exited and the container engine did not restart it. Berth could not start it again (%s): %s"
		if lost {
			msg = "Instance %s runs without its environment network, so nothing reaches it. Berth could not reconnect it (%s): %s"
		}
		o.event(rctx, os, inst.DeploymentID, "", fmt.Sprintf(msg, inst.ID, attempt, res.GetError()))
		o.log.Warn("container recovery failed", "instance", inst.ID, "attempt", n, "err", res.GetError())
		// Release the service slot before arming the next attempt, including zero-delay clocks.
		release()
		if lost {
			o.markNetworkLost(inst.ID)
		}
		o.scheduleRecovery(*inst, inst.NodeID, containerID, o.recoveryDelay(inst.ID))
		return
	}
	r := res.GetRecoverContainer()
	switch r.GetOutcome() {
	case "started":
		if r.GetNetworkRepaired() && r.GetState() == "running" {
			o.event(rctx, os, inst.DeploymentID, "", fmt.Sprintf(
				"Instance %s was running without a network; Berth restarted it (attempt %d of %d).%s",
				inst.ID, n, o.cfg.RecoverMaxAttempts, networkRepairedNote(r)))
		} else if n == 0 && cause == causeEngine {
			o.event(rctx, os, inst.DeploymentID, "", fmt.Sprintf(
				"Instance %s was found stopped after the container engine on its node came back; Berth started it again. This does not count against the restart limit.%s",
				inst.ID, networkRepairedNote(r)))
		} else if n == 0 {
			o.event(rctx, os, inst.DeploymentID, "", fmt.Sprintf(
				"Instance %s exited with code 0 after running for at least %s; Berth started it again. A running service that exits cleanly is restarted like Compose's restart: unless-stopped, and this does not count against the restart limit.%s",
				inst.ID, cleanExitMinRun, networkRepairedNote(r)))
		} else {
			o.event(rctx, os, inst.DeploymentID, "", fmt.Sprintf(
				"Instance %s exited with code %d and the container engine did not restart it. Berth started it again (attempt %d of %d).%s",
				inst.ID, r.GetExitCode(), n, o.cfg.RecoverMaxAttempts, networkRepairedNote(r)))
		}
		o.log.Warn("container recovered", "instance", inst.ID, "node", inst.NodeID, "attempt", n, "exit_code", r.GetExitCode(), "oom_killed", r.GetOomKilled())
	case "running", "restarting":
		if n > 0 {
			o.refundAttempt(inst.ID) // Docker had it in hand
		}
	case "stopped_outside":
		if n > 0 {
			o.refundAttempt(inst.ID)
		}
		o.noteStoppedOutside(rctx, *inst, containerID)
	default:
		if n > 0 {
			o.refundAttempt(inst.ID)
		}
		o.log.Info("container recovery found nothing to start", "instance", inst.ID, "outcome", r.GetOutcome())
	}
}

// retryAfterDeployment arms a recovery again that a deployment of the service held up: if that
// deployment fails, the instance is still the one to serve, and nothing else would start it. A
// crash is left to the engine's and the runtime health loop's restarts, as ever.
func (o *Orchestrator) retryAfterDeployment(ctx context.Context, ev core.Instance, containerID string, cause recoveryCause) {
	if cause == causeEngine && o.runCtx.Err() == nil && o.deploymentPending(context.WithoutCancel(ctx), o.store.Org(ev.OrgID), ev) {
		o.scheduleRecoveryOf(ev, ev.NodeID, containerID, o.cfg.RecoverGrace, cause)
	}
}

// setSpentReason writes the reason shown once the budget ran out and keeps it for the runtime
// checks that follow, which would otherwise replace it with a plainer one ("not running").
func (o *Orchestrator) setSpentReason(ctx context.Context, os store.OrgStore, i *core.Instance, reason string) {
	o.recoverMu.Lock()
	if r := o.recoveries[i.ID]; r != nil {
		r.spentReason = reason
		r.reasonKind = reasonRestartsSpent
	}
	o.recoverMu.Unlock()
	o.setHealthReason(ctx, os, i, reason)
}

// refundAttempt takes back the newest attempt when nothing was started.
func (o *Orchestrator) refundAttempt(instID string) {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	if r := o.recoveries[instID]; r != nil && len(r.attempts) > 0 {
		r.attempts = r.attempts[:len(r.attempts)-1]
	}
}

// recoveryInFlight is the done channel of a container recovery holding inst's service, or nil
// when nothing or a deployment holds it.
func (o *Orchestrator) recoveryInFlight(inst core.Instance) <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if ar := o.active[inst.ServiceID+"|"+inst.EnvironmentID]; ar != nil && ar.recovery {
		return ar.done
	}
	return nil
}

// autoPromoting reports a database whose replicas the panel promotes when the primary's node
// goes away (cluster_promote.go, cluster_promote_libsql.go).
func autoPromoting(svc *core.Service) bool {
	if !databases.Replicated(svc) || svc.Replicas <= 1 {
		return false
	}
	switch svc.Source.DatabaseKind {
	case "redis", "libsql":
		return true
	}
	return false
}

// restartWindow is how long after Berth's own container restart a stop event of that container
// is still taken as Berth's (the engine emits stop, then start, for a restart).
const restartWindow = 10 * time.Second

// markRestarting records that Berth restarts the instance's container until the given time.
func (o *Orchestrator) markRestarting(nodeID, instID, containerID string, until time.Time) {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil || r.container != containerID || r.node != nodeID {
		r = &recovery{node: nodeID, container: containerID}
		o.recoveries[instID] = r
	}
	r.restartingTill = until
}

// restartInFlight reports whether a stop event belongs to a restart Berth itself made.
func (o *Orchestrator) restartInFlight(nodeID, instID, containerID string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	return r != nil && r.container == containerID && r.node == nodeID && o.cfg.Now().Before(r.restartingTill)
}

// clearStoppedReason removes the "stopped outside Berth" reason of an instance that was started
// again, and the "restarts stopped" one when nothing else will (an instance without a runtime
// probe: a passing probe is what clears the reason of the others).
func (o *Orchestrator) clearStoppedReason(ctx context.Context, i *core.Instance, kind healthReasonKind) {
	switch kind {
	case reasonStoppedOutside:
	case reasonRestartsSpent:
		if probed(i) {
			return
		}
	case reasonProbeFailed:
		return
	default:
		// Safe fallback after a panel restart when in-memory recovery state was lost.
		switch {
		case strings.HasPrefix(i.HealthReason, "Stopped outside Berth"):
		case !probed(i) && (strings.Contains(i.HealthReason, "Automatic restarts stopped") || strings.Contains(i.HealthReason, "automatic restarts stopped")):
		default:
			return
		}
	}
	o.setHealthReason(ctx, o.store.Org(i.OrgID), i, "")
}
