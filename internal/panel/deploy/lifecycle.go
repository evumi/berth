package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

const restartMsg = "The panel restarted while this deployment was in progress. Its new instances were removed and the previous version keeps serving."

// recover fails deployments a previous panel process left in progress, puts the routes they
// were changing back, and removes their containers: at once when the node is connected (its
// Hello may have been handled before recover ran), else when it reconnects. A row is marked
// stopped or failed only once its container is; until then it stays draining, so no stateful
// copy starts next to it.
func (o *Orchestrator) recover(ctx context.Context) {
	for _, e := range o.journal.entries() {
		o.recoverOne(ctx, e)
		if o.keeps(e.DeploymentID) {
			continue // removed once its kept instances are stopped
		}
		if err := o.journal.remove(e.DeploymentID); err != nil {
			o.log.Warn("deploy journal", "err", err)
		}
	}
	// Deployments the journal does not know about (e.g. the journal file was lost), when the
	// store can list them.
	if lister, ok := o.store.System().(interface {
		ActiveDeployments(ctx context.Context) ([][2]string, error)
	}); ok {
		pairs, err := lister.ActiveDeployments(ctx)
		if err != nil {
			o.log.Warn("list active deployments", "err", err)
		}
		for _, p := range pairs {
			o.recoverOne(ctx, journalEntry{OrgID: p[0], DeploymentID: p[1]})
		}
	}
}

func (o *Orchestrator) recoverOne(ctx context.Context, e journalEntry) {
	os := o.store.Org(e.OrgID)
	d, err := os.Deployment(ctx, e.DeploymentID)
	if err != nil {
		return
	}
	if d.BuildExecutor == core.BuildExecutorActions && d.Status.PreStart() && d.Status != core.DeployQueued {
		if err := os.UpdateDeploymentStatus(ctx, d.ID, d.Status, core.DeployQueued, "", o.cfg.Now()); err != nil {
			o.log.Warn("recover remote build", "err", err)
		}
		return
	}
	news, _ := os.Instances(ctx, d.ID)
	switch d.Status {
	case core.DeployLive, core.DeploySuperseded:
		// The switch happened; only the drain of the old instances was interrupted.
		o.finishInterruptedDrain(ctx, os, d, e)
		return
	case core.DeployQueued:
		return // never started; the queue picks it up again
	}
	stoppedOld := map[string]bool{}
	for _, id := range e.Stopped {
		stoppedOld[id] = true
	}
	svc, _ := os.Service(ctx, d.ServiceID)
	grace := 10
	if svc != nil && svc.StopGrace > 0 {
		grace = svc.StopGrace
	}
	// Old instances the run had journaled as stopped: the crash may have come before the stop
	// reached the agent. They were out of the routes; finish the stop.
	if len(e.Stopped) > 0 {
		cur, _ := os.ServiceInstances(ctx, d.ServiceID, d.EnvironmentID)
		for _, i := range cur {
			if stoppedOld[i.ID] && i.DeploymentID != d.ID {
				o.stopInstance(ctx, os, i, grace, core.InstanceStopped)
			}
		}
	}
	if e.RoutesTouched && len(e.Old) > 0 {
		cur, _ := os.ServiceInstances(ctx, d.ServiceID, d.EnvironmentID)
		byID := map[string]core.Instance{}
		for _, i := range cur {
			byID[i.ID] = i
		}
		for _, old := range e.Old {
			i, ok := byID[old.ID]
			if !ok || stoppedOld[old.ID] || i.State == core.InstanceStopped || i.State == core.InstanceFailed {
				continue
			}
			_ = os.UpdateInstanceRouting(ctx, i.ID, i.State, old.State, old.Weight)
		}
	}
	// What else serves the service in this environment once the old routing is back.
	oldServing := 0
	if cur, err := os.ServiceInstances(ctx, d.ServiceID, d.EnvironmentID); err == nil {
		for _, i := range cur {
			if i.DeploymentID != d.ID && i.State == core.InstanceHealthy && i.Weight > 0 {
				oldServing++
			}
		}
	}
	// New instances that had already taken over traffic (finished rolling batches, or a
	// recreate past the stop of the old version) stay routed while they pass a health check:
	// removing them could leave nothing serving. If nothing else serves, any routed new
	// instance that is healthy stays (never zero routed while a healthy instance exists).
	serving := map[string]bool{}
	for _, id := range e.Serving {
		serving[id] = true
	}
	keep := map[string]bool{}
	routed := func(i core.Instance) bool { return i.State == core.InstanceHealthy && i.Weight > 0 }
	for _, i := range news {
		if serving[i.ID] && routed(i) && o.stillHealthy(ctx, svc, i) {
			keep[i.ID] = true
		}
	}
	if len(keep) == 0 && oldServing == 0 && d.Status != core.DeployCancelled {
		for _, i := range news {
			if routed(i) && o.stillHealthy(ctx, svc, i) {
				keep[i.ID] = true
			}
		}
	}
	state := core.InstanceFailed
	if d.Status == core.DeployCancelled {
		state = core.InstanceStopped
	}
	for _, i := range news {
		if keep[i.ID] || i.State == core.InstanceStopped || i.State == core.InstanceFailed {
			continue
		}
		o.stopInstance(ctx, os, i, grace, state)
	}
	// The message says what really serves and whether a retry follows, so the retry is created
	// in the same transaction as the failure status: a failed CreateDeployment never leaves a
	// false promise in the message.
	hadStopped := len(e.Old) > 0 || len(e.Stopped) > 0
	if !d.Status.Terminal() {
		ds, dsErr := os.Deployments(ctx, d.ServiceID, d.EnvironmentID, 100)
		var retry *core.Deployment
		if len(keep) == 0 {
			retry = o.planRetryWith(ctx, os, d, svc, news, ds, dsErr)
		}
		earlier := oldServing > 0 || hadStopped || o.hadEarlierVersionWith(ctx, os, d, ds, dsErr)
		var msg string
		var retried bool
		err := o.store.Tx(ctx, func(tx store.Store) error {
			txo := tx.Org(e.OrgID)
			cur, err := txo.Deployment(ctx, d.ID)
			if err != nil {
				return err
			}
			if cur.Status != d.Status {
				return core.ErrConflict
			}
			if retry != nil {
				if cerr := txo.CreateDeployment(ctx, retry); cerr != nil {
					o.log.Warn("queue retry of interrupted deployment", "deployment", d.ID, "err", cerr)
				} else {
					retried = true
				}
			}
			msg = interruptedMessage(len(keep), oldServing, earlier, hadStopped, retried)
			return txo.UpdateDeploymentStatus(ctx, d.ID, d.Status, core.DeployFailed, msg, o.cfg.Now())
		})
		if err == nil {
			o.event(ctx, os, d.ID, core.DeployFailed, msg)
			o.recovered(ctx, os, d, svc)
			if retried {
				o.announceRetry(ctx, os, d, retry)
			}
		}
	}
	o.log.Info("recovered interrupted deployment", "deployment", d.ID, "was", d.Status, "kept_serving", len(keep), "old_serving", oldServing)
}

// planRetry plans one retry (stored with CreateDeployment and announced via announceRetry) of a
// deployment a panel restart interrupted (a panel upgrade restarts the panel, so any deployment
// in flight would otherwise fail). It runs only when the same artifact can be deployed again and
// nothing has overtaken the deployment: it had its image or static bundle, it is still the
// newest of its service and environment, the service is active, and it was not itself such a
// retry (a deployment that crashes the panel must not loop). Nothing is rebuilt and no ref is
// re-resolved: RollbackOf makes the run reuse the interrupted deployment's recorded artifact.
// The release policy and preview pinning ran for the original and the artifact is identical, so
// neither is re-run (the trigger is not a release, see Deployment.IsRelease).
func (o *Orchestrator) planRetry(ctx context.Context, os store.OrgStore, d *core.Deployment, svc *core.Service, news []core.Instance) *core.Deployment {
	ds, err := os.Deployments(ctx, d.ServiceID, d.EnvironmentID, 100)
	return o.planRetryWith(ctx, os, d, svc, news, ds, err)
}

func (o *Orchestrator) planRetryWith(ctx context.Context, os store.OrgStore, d *core.Deployment, svc *core.Service, news []core.Instance, ds []core.Deployment, dsErr error) *core.Deployment {
	switch d.Trigger {
	case core.TriggerRestartRetry, core.TriggerScale, core.TriggerMigrate:
		return nil // scale and migrate have their own flows; a retry is never retried
	}
	if svc == nil || svc.Paused || svc.Deleting || d.AwaitingApproval {
		return nil
	}
	if d.Image == "" && d.StaticBundleSHA256 == "" {
		return nil
	}
	if d.Image != "" && strings.HasPrefix(d.Image, o.cfg.LocalImagePrefix) &&
		!slices.ContainsFunc(news, func(i core.Instance) bool { return i.NodeID != "" }) {
		return nil // a local image lives on a node the retry could not find
	}
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil || env.Status != core.EnvActive || (svc.Sleeping && env.Kind == core.EnvProduction) {
		return nil
	}
	if dsErr != nil {
		return nil
	}
	for _, x := range ds {
		if x.ID != d.ID && (x.CreatedAt.After(d.CreatedAt) || !x.Status.Terminal()) {
			return nil
		}
	}
	r := &core.Deployment{
		ID: newID("dep_"), OrgID: d.OrgID, ProjectID: d.ProjectID, ServiceID: d.ServiceID,
		EnvironmentID: d.EnvironmentID, Status: core.DeployQueued, Trigger: core.TriggerRestartRetry,
		CreatedBy: d.CreatedBy, RollbackOf: d.ID, Image: d.Image, ImageArch: d.ImageArch,
		CommitSHA: d.CommitSHA, CommitMessage: d.CommitMessage, CreatedAt: o.cfg.Now(),
		StaticBundleID: d.StaticBundleID, StaticBundleSHA256: d.StaticBundleSHA256,
		StaticBundleSize: d.StaticBundleSize, StaticFileCount: d.StaticFileCount,
		StaticStorageBackend: d.StaticStorageBackend, StaticStorageKey: d.StaticStorageKey,
		StaticRulesJSON: d.StaticRulesJSON,
	}
	if r.ProjectID == "" {
		r.ProjectID = svc.ProjectID
	}
	return r
}

// announceRetry links a stored restart-retry deployment to the interrupted deployment on both
// timelines and wakes the queue.
func (o *Orchestrator) announceRetry(ctx context.Context, os store.OrgStore, d, r *core.Deployment) {
	o.event(ctx, os, d.ID, core.DeployFailed, "Re-queued as "+r.ID+" after the panel restart.")
	o.event(ctx, os, r.ID, core.DeployQueued, "Retry of "+d.ID+", interrupted by a panel restart.")
	o.Kick()
}

// hadEarlierVersionWith reports whether the service in this environment ever had a deployment
// that went live before d. It checks LiveDeployment first so many failed attempts never hide
// an earlier live version.
func (o *Orchestrator) hadEarlierVersionWith(ctx context.Context, os store.OrgStore, d *core.Deployment, ds []core.Deployment, dsErr error) bool {
	if live, err := os.LiveDeployment(ctx, d.ServiceID, d.EnvironmentID); err == nil {
		if live.ID != d.ID {
			return true
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		return true // unknown: keep the long-standing wording
	}
	if dsErr != nil {
		return true // unknown: keep the long-standing wording
	}
	for _, x := range ds {
		if x.ID == d.ID {
			continue
		}
		switch x.Status {
		case core.DeployLive, core.DeploySuperseded, core.DeployRolledBack:
			return true
		}
	}
	return false
}

// interruptedMessage is the failure text of a deployment a panel restart cut off. earlier says
// a version existed before it, hadStopped that the run had already stopped the old version.
func interruptedMessage(kept, oldServing int, earlier, hadStopped, retried bool) string {
	const head = "The panel restarted while this deployment was in progress."
	if kept > 0 {
		return fmt.Sprintf(head+" %d new instance(s) that were already serving passed a health check and keep serving; the other new instances were removed. Partially rolled out: %d new, %d old serving.",
			kept, kept, oldServing)
	}
	var msg string
	switch {
	case oldServing > 0:
		msg = restartMsg
	case hadStopped:
		msg = head + " Its new instances were removed, and the previous version had already been stopped, so nothing serves until a deployment succeeds."
	case !earlier:
		msg = head + " Its new instances were removed. There was no earlier version, so nothing serves yet."
	default:
		msg = head + " Its new instances were removed, and no earlier version is serving, so nothing serves until a deployment succeeds."
	}
	if retried {
		msg += " The deployment will be retried once."
	}
	return msg
}

// stillHealthy health-checks an instance once at recovery. A node that cannot be reached (its
// agent is likely still reconnecting to the restarted panel) does not count as unhealthy: the
// instance was serving, and node failover handles a node that stays away.
func (o *Orchestrator) stillHealthy(ctx context.Context, svc *core.Service, i core.Instance) bool {
	if svc == nil || !probed(&i) {
		return true
	}
	h := svc.Health
	timeout := max(h.TimeoutSeconds, 1)
	start := max(3*timeout, 10)
	cctx, cancel := context.WithTimeout(ctx, time.Duration(start+10)*time.Second)
	defer cancel()
	res, err := o.agents.Send(cctx, i.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Health{Health: WithProbeHost(cctx, o.store.Org(i.OrgID), svc, i.EnvironmentID, HealthProbe(svc, &i, &agentpb.CheckHealth{
		BackendAddr: i.BackendAddr, Path: h.Path, IntervalSeconds: 1, TimeoutSeconds: int32(timeout),
		HealthyThreshold: 1, StartTimeoutSeconds: int32(start), ContainerId: i.ContainerID,
	}))}})
	if err != nil {
		o.log.Warn("recovery: could not health-check a serving instance; keeping it", "instance", i.ID, "node", i.NodeID, "err", err)
		return true
	}
	if !res.GetOk() {
		return false
	}
	if hr := res.GetHealth(); hr != nil && !hr.GetHealthy() {
		return false
	}
	return true
}

// finishInterruptedDrain hands the old instances a crash left draining to the kept set: they
// are stopped once every connected ingress confirms routes without them (right after the
// startup route push, usually).
func (o *Orchestrator) finishInterruptedDrain(ctx context.Context, os store.OrgStore, d *core.Deployment, e journalEntry) {
	if len(e.Old) == 0 {
		return
	}
	cur, _ := os.ServiceInstances(ctx, d.ServiceID, d.EnvironmentID)
	want := map[string]bool{}
	for _, x := range e.Old {
		want[x.ID] = true
	}
	grace := 10
	if svc, err := os.Service(ctx, d.ServiceID); err == nil && svc.StopGrace > 0 {
		grace = svc.StopGrace
	}
	var keep []core.Instance
	for _, i := range cur {
		if want[i.ID] && i.State == core.InstanceDraining {
			keep = append(keep, i)
		}
	}
	if len(keep) > 0 {
		o.keep(e.OrgID, d.ID, keep, grace)
	}
}

// stopInstance takes an instance out of the routes and stops its container now (queued for
// the node's reconnect when that fails). The row gets `to` only once the container is stopped;
// until then it stays draining with weight 0, which keeps a stateful service from starting a
// second copy and lets the next sweep try again.
func (o *Orchestrator) stopInstance(ctx context.Context, os store.OrgStore, i core.Instance, grace int, to core.InstanceState) {
	if i.State != core.InstanceDraining || i.Weight != 0 {
		if err := os.UpdateInstanceRouting(ctx, i.ID, i.State, core.InstanceDraining, 0); err != nil {
			return // changed meanwhile (someone else stops it)
		}
	}
	if err := o.removeInstance(i, grace, to); err != nil {
		o.log.Warn("instance left draining: its container could not be stopped yet", "instance", i.ID, "node", i.NodeID, "err", err)
		return
	}
	_ = os.UpdateInstanceRouting(ctx, i.ID, core.InstanceDraining, to, 0)
}

// OnHello reconciles a node that (re)connected: live instances whose port changed get the new
// address and ingress nodes receive the current routes first, then queued removals run,
// containers the panel no longer knows are removed, and leftovers of finished deployments on
// the node are stopped. Routes go first so an ingress node never routes to a container that
// is removed while it still has the routes of before its disconnect. Wire it as
// agentsrv.Hooks.OnHello.
func (o *Orchestrator) OnHello(ctx context.Context, node core.Node, hello *agentpb.Hello) {
	defer o.Kick() // deployments may be waiting for a node
	defer o.writeRouteNodeBack(node.ID)
	o.mu.Lock()
	o.helloAt[node.ID] = o.cfg.Now()
	o.mu.Unlock()
	o.cancelFailover(node.ID)
	o.proxyMembersNodeBack(node.ID)
	// First, and apart from the hello: a Redis primary promoted away from while the node was
	// offline must stop answering as a primary before anything else reaches it.
	o.bg.Go(func() { o.fenceRedisUntilDone(node.ID) })
	o.bg.Go(func() { o.fenceLibSQLUntilDone(node.ID) })
	// A PostgreSQL or MySQL primary that a forced promotion replaced must refuse writes at once.
	o.bg.Go(func() { o.fencePromotedUntilDone(node.ID) })
	if o.cfg.StorageReturned != nil {
		o.bg.Go(func() { o.cfg.StorageReturned(context.WithoutCancel(ctx), node.ID) })
	}
	if node.Ingress && hello.GetStaticEdge() {
		o.bg.Go(func() { o.syncStaticBundlesToNode(node.ID) })
	}
	changed := false
	var untracked []string // container ids
	var exited []exitedInstance
	var cutOff []core.Instance // running without their environment network
	var cutOffCtr []string
	var running []core.Instance
	if len(hello.GetContainers()) > 0 {
		live, err := o.store.System().AllLiveInstances(ctx)
		if err != nil {
			o.log.Warn("reconcile node: load instances", "node", node.ID, "err", err)
		} else {
			byID := map[string]core.Instance{}
			for _, i := range live {
				byID[i.ID] = i
			}
			o.mu.Lock()
			inflight := maps.Clone(o.inflight)
			o.mu.Unlock()
			for _, c := range hello.GetContainers() {
				id := c.GetInstanceId()
				if id == "" {
					continue
				}
				if inst, ok := byID[id]; ok {
					if o.adoptAddr(ctx, node.ID, inst, c.GetContainerId(), c.GetBackendAddr(), c.GetExtraBackendAddrs()) {
						changed = true
					}
					if c.GetState() == "running" && inst.NodeID == node.ID {
						running = append(running, inst)
					}
					if c.GetState() == "exited" && inst.State == core.InstanceHealthy {
						if c.GetStoppedOutside() && inst.NodeID == node.ID && (inst.ContainerID == "" || inst.ContainerID == c.GetContainerId()) {
							// This panel may not have seen the stop: it restarted since, or the
							// agent was disconnected.
							o.noteStoppedOutside(ctx, inst, c.GetContainerId())
						} else {
							exited = append(exited, exitedInstance{inst, c.GetContainerId()})
						}
					}
					if c.GetNetworkLost() && c.GetState() == "running" && inst.State == core.InstanceHealthy {
						cutOff = append(cutOff, inst)
						cutOffCtr = append(cutOffCtr, c.GetContainerId())
					}
					continue
				}
				if inflight[id] {
					continue
				}
				untracked = append(untracked, c.GetContainerId())
			}
		}
	}
	rctx, cancel := context.WithTimeout(ctx, o.cfg.RouteTimeout)
	var err error
	if changed {
		err = o.router.RefreshRoutes(rctx)
	} else {
		if node.Ingress {
			err = o.router.RefreshNode(rctx, node.ID)
		}
		// Every other ingress node may still hold routes rendered while this node was away,
		// without its backends (its disconnect grace or the startup window ran out), even
		// though no address changed. Whether that happened is the router's to know, not this
		// process's failover state (a fresh panel never saw the node leave), so ask it to
		// bring every ingress node that lacks the current routes up to date.
		if cerr := o.router.Converge(rctx); err == nil {
			err = cerr
		}
	}
	o.syncPublicTCP(rctx)
	cancel()
	if err != nil {
		o.log.Warn("push routes to reconnected node", "node", node.ID, "err", err)
	}
	o.flushCleanup(node.ID)
	for _, id := range untracked {
		o.log.Info("removing a container the panel no longer tracks", "node", node.ID, "container", id)
		_ = o.removeContainer(node.ID, cleanupItem{container: id}, 10)
	}
	if len(untracked) > 0 {
		o.flushCleanup(node.ID) // volumes those containers still held
	}
	o.sweepLeftovers(ctx, node.ID)
	o.sweepTornDown(ctx, node.ID)
	// Containers that exited while the node was away, or that Docker gave up on: Docker's
	// own restarts are over by now, so no grace.
	var members []exitedInstance
	for _, x := range exited {
		if o.replicatedCluster(ctx, x.Instance) {
			members = append(members, x)
			continue
		}
		o.scheduleRecovery(x.Instance, node.ID, x.container, 0)
	}
	o.recoverExitedMembers(ctx, node, members)
	o.reopenMySQLOf(ctx, running)
	for k, i := range cutOff {
		if i.Member != databases.ProxyMember && o.replicatedCluster(ctx, i) {
			// Bringing such a member back in place could revive a replaced primary, and a
			// redeploy takes a running one for reachable.
			if !o.reportLossOnce(i.ID, node.ID, cutOffCtr[k]) {
				continue
			}
			o.log.Warn("database member runs without its network; redeploy the database", "node", node.ID, "instance", i.ID)
			o.event(ctx, o.store.Org(i.OrgID), i.DeploymentID, "", fmt.Sprintf(
				"Database member %s runs without its environment network, so nothing reaches it. Berth does not reconnect members of a database with automatic failover; stop its container, then redeploy the database.", i.ID))
			continue
		}
		o.scheduleNetworkRepair(i, node.ID, cutOffCtr[k])
	}
}

// recoverProxy starts an exited database proxy again on its own node, at once.
func (o *Orchestrator) recoverProxy(ctx context.Context, inst core.Instance, containerID string) {
	rctx, cancel := context.WithTimeout(ctx, o.cfg.RunTimeout)
	defer cancel()
	res, err := o.agents.Send(rctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RecoverContainer{
		RecoverContainer: &agentpb.RecoverContainer{InstanceId: inst.ID, ContainerId: containerID, NetworkAliases: o.networkAliases(rctx, &inst)},
	}})
	if err != nil || !res.GetOk() {
		o.log.Warn("database proxy recovery", "instance", inst.ID, "err", err, "result", res.GetError())
		return
	}
	if res.GetRecoverContainer().GetOutcome() == "started" {
		o.event(ctx, o.store.Org(inst.OrgID), inst.DeploymentID, "", fmt.Sprintf("Database proxy %s exited while its node was away; Berth started it again.%s", inst.ID, networkRepairedNote(res.GetRecoverContainer())))
	}
}

// replicatedCluster reports whether inst belongs to a database whose members container recovery
// leaves to a redeploy (recoverableRun, autoPromoting).
func (o *Orchestrator) replicatedCluster(ctx context.Context, inst core.Instance) bool {
	svc, err := o.store.Org(inst.OrgID).Service(ctx, inst.ServiceID)
	return err == nil && autoPromoting(svc)
}

// queueClusterRestarts redeploys each multi-member database that lost members on a
// node that was away (a reboot). Starting such a member in place could revive a primary another
// member replaced meanwhile; a deployment recovers the primary first and replaces the rest,
// which is the clusters' own recovery. One that is queued already does for these members too;
// while one runs, they are looked at again once it is over.
func (o *Orchestrator) queueClusterRestarts(ctx context.Context, node core.Node, exited []core.Instance) {
	type key struct{ org, svc, env string }
	seen := map[key]bool{}
	for _, i := range exited {
		k := key{i.OrgID, i.ServiceID, i.EnvironmentID}
		if seen[k] {
			continue
		}
		seen[k] = true
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if err != nil || svc.Deleting || svc.Paused {
			continue
		}
		if env, err := os.Environment(ctx, i.EnvironmentID); err != nil || env.Status != core.EnvActive {
			continue
		}
		ds, err := os.Deployments(ctx, i.ServiceID, i.EnvironmentID, 20)
		if err != nil || slices.ContainsFunc(ds, deploying) {
			var same []core.Instance
			for _, x := range exited {
				if (key{x.OrgID, x.ServiceID, x.EnvironmentID}) == k {
					same = append(same, x)
				}
			}
			o.restartMembersLater(node, same)
			continue
		}
		if slices.ContainsFunc(ds, func(d core.Deployment) bool { return d.InProgress() }) {
			continue // queued: it looks at the members itself when it starts (dropExited)
		}
		d := &core.Deployment{
			ID: newID("dep_"), OrgID: i.OrgID, ProjectID: svc.ProjectID, ServiceID: svc.ID,
			EnvironmentID: i.EnvironmentID, Status: core.DeployQueued, Trigger: "config",
			CreatedAt: o.cfg.Now(),
		}
		o.keepImage(ctx, os, d)
		if err := os.CreateDeployment(ctx, d); err != nil {
			o.log.Error("restart database members: queue redeploy", "service", svc.ID, "err", err)
			continue
		}
		o.event(ctx, os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to restart the database members and proxies that stopped while node %s was away.", node.Name))
	}
}

// sweepLeftovers stops instances (on nodeID, or everywhere for "") that are still draining,
// or healthy without traffic, although their deployment is over (superseded, failed or
// cancelled) and nothing in this process is draining them: what a crash mid-drain leaves when
// the journal does not know them. Routes already exclude them (weight 0), so they are stopped
// right away.
func (o *Orchestrator) sweepLeftovers(ctx context.Context, nodeID string) {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Warn("sweep leftover instances", "err", err)
		return
	}
	o.mu.Lock()
	inflight := maps.Clone(o.inflight)
	busy := map[string]bool{}
	for _, i := range live {
		k := i.ServiceID + "|" + i.EnvironmentID
		busy[k] = o.active[k] != nil || o.heldLocked(i.ServiceID, i.EnvironmentID)
	}
	o.mu.Unlock()
	for _, i := range live {
		if nodeID != "" && i.NodeID != nodeID || inflight[i.ID] || busy[i.ServiceID+"|"+i.EnvironmentID] {
			continue
		}
		if i.State != core.InstanceDraining && (i.State != core.InstanceHealthy || i.Weight != 0) {
			continue
		}
		os := o.store.Org(i.OrgID)
		d, err := os.Deployment(ctx, i.DeploymentID)
		if err != nil {
			continue
		}
		switch d.Status {
		case core.DeploySuperseded, core.DeployFailed, core.DeployCancelled:
		default:
			continue
		}
		if o.withdrawnProxy(ctx, i, live) {
			continue
		}
		o.log.Info("stopping a leftover instance of a finished deployment", "instance", i.ID, "deployment", d.ID, "was", i.State)
		o.stopInstance(ctx, os, i, 10, core.InstanceStopped)
	}
}

// withdrawnProxy reports whether i is a database's proxy whose traffic the runtime health check
// took away, not a leftover. A database keeps its proxies across deployments, so the one of a
// node may carry a finished deployment; a second one next to a routed proxy is a leftover.
func (o *Orchestrator) withdrawnProxy(ctx context.Context, i core.Instance, live []core.Instance) bool {
	if i.Member != databases.ProxyMember || i.State != core.InstanceHealthy {
		return false
	}
	if _, err := o.store.Org(i.OrgID).LiveDeployment(ctx, i.ServiceID, i.EnvironmentID); err != nil {
		return !errors.Is(err, core.ErrNotFound) // unknown: the next sweep decides
	}
	return !slices.ContainsFunc(live, func(x core.Instance) bool {
		return x.ID != i.ID && x.Member == i.Member && x.ServiceID == i.ServiceID && x.EnvironmentID == i.EnvironmentID &&
			x.NodeID == i.NodeID && x.State == core.InstanceHealthy && x.Weight > 0
	})
}

// adoptAddr records the address a node reports for one of its instances' containers, and those
// of its extra ports, when they differ from the stored ones. Only a container of the instance
// on that node may move them: a node never redirects another node's (or another org's)
// instance. Only the addresses are written: a whole row from this copy would undo routing
// changes a deployment made since it was read. It reports whether an address changed (the
// caller pushes routes, which also refreshes east-west).
func (o *Orchestrator) adoptAddr(ctx context.Context, nodeID string, inst core.Instance, containerID, addr string, extra map[int32]string) bool {
	if inst.NodeID != nodeID {
		return false
	}
	if containerID != "" && inst.ContainerID != "" && containerID != inst.ContainerID {
		return false
	}
	changed := false
	if addr != "" && addr != inst.BackendAddr {
		if err := o.store.Org(inst.OrgID).UpdateInstanceAddr(ctx, inst.ID, "", addr); err == nil {
			o.noteAddr(inst.ID, addr)
			o.log.Info("instance address changed", "node", nodeID, "instance", inst.ID, "from", inst.BackendAddr, "to", addr)
			changed = true
		}
	}
	if x, ok := movedExtra(inst.ExtraBackends, extra); ok {
		if err := o.store.Org(inst.OrgID).UpdateInstanceExtraBackends(ctx, inst.ID, x); err == nil {
			o.log.Info("instance extra port addresses changed", "node", nodeID, "instance", inst.ID, "from", inst.ExtraBackends, "to", x)
			changed = true
		}
	}
	return changed
}

// movedExtra merges the reported addresses of the recorded extra ports into the stored ones;
// false when none of them moved. A port the panel never recorded is not adopted.
func movedExtra(stored map[int]string, reported map[int32]string) (map[int]string, bool) {
	out := maps.Clone(stored)
	moved := false
	for p, old := range stored {
		if a := reported[int32(p)]; a != "" && a != old {
			out[p] = a
			moved = true
		}
	}
	return out, moved
}

// OnEvent records container crashes on the deployment timeline and arms their recovery
// (recovery.go), and follows a container that Docker restarted onto another port (one created
// without a fixed port, by an older agent). Wire it as agentsrv.Hooks.OnEvent.
func (o *Orchestrator) OnEvent(nodeID string, ev *agentpb.ContainerEvent) {
	switch ev.GetAction() {
	case "die", "oom", "stop", "start":
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// One indexed read: a crash-looping container sends these often.
	ip, err := o.store.System().LiveInstance(ctx, ev.GetInstanceId())
	if err != nil {
		return
	}
	i := *ip
	if i.NodeID != nodeID || (i.ContainerID != "" && i.ContainerID != ev.GetContainerId()) {
		return
	}
	if ev.GetAction() == "start" {
		o.noteStart(i.ID)
		o.writeRouteStarted(i)
		kind := o.cancelRecovery(nodeID, i.ID, ev.GetContainerId())
		if i.HealthReason != "" {
			o.clearStoppedReason(ctx, &i, kind)
		}
		if (ev.GetBackendAddr() != "" || len(ev.GetExtraBackendAddrs()) > 0) &&
			o.adoptAddr(ctx, nodeID, i, ev.GetContainerId(), ev.GetBackendAddr(), ev.GetExtraBackendAddrs()) {
			rctx, rcancel := context.WithTimeout(context.Background(), o.cfg.RouteTimeout)
			if err := o.router.RefreshRoutes(rctx); err != nil {
				o.log.Warn("push routes after an instance moved", "instance", i.ID, "err", err)
			}
			o.syncPublicTCP(rctx)
			rcancel()
		}
		o.proxyMembersStarted(i)
		o.reopenMySQLOf(ctx, []core.Instance{i})
		return
	}
	if ev.GetAction() == "stop" {
		// The panel drains an instance before it stops it: a stop of a healthy one came
		// from outside Berth (docker stop, podman stop), and is left as it is.
		if i.State == core.InstanceHealthy && !o.restartInFlight(nodeID, i.ID, ev.GetContainerId()) {
			o.noteStoppedOutside(ctx, i, ev.GetContainerId())
		}
		return
	}
	if ev.GetMissed() {
		o.recoverAfterEngine(ctx, i, ev)
		return
	}
	o.recordExit(ctx, i, ev)
	o.log.Warn("instance exited", "node", nodeID, "instance", i.ID, "action", ev.GetAction(), "exit_code", ev.GetExitCode())
	// A clean exit (code 0), which the engine's on-failure policy never restarts, is started
	// again after a short wait instead of the engine's grace.
	if i.State == core.InstanceHealthy {
		o.pruneStaleRecoveries(ctx, i.ID)
		if o.cleanRestart(i, ev.GetAction(), ev.GetExitCode()) {
			o.scheduleCleanRestart(i, nodeID, ev.GetContainerId())
		} else {
			o.scheduleRecovery(i, nodeID, ev.GetContainerId(), o.exitRecoveryDelay(i.ID, ev.GetAction(), ev.GetExitCode()))
		}
	}
}

// pruneStaleRecoveries drops armed recoveries and exit logs of instances that are no longer
// live, as pruneRecoveries does, reading only those instances instead of every live one.
func (o *Orchestrator) pruneStaleRecoveries(ctx context.Context, keep string) {
	o.recoverMu.Lock()
	seen := make(map[string]bool, len(o.recoveries)+len(o.exitLogs))
	for id := range o.recoveries {
		if id != keep {
			seen[id] = true
		}
	}
	for id := range o.exitLogs {
		if id != keep {
			seen[id] = true
		}
	}
	o.recoverMu.Unlock()
	for id := range seen {
		if _, err := o.store.System().LiveInstance(ctx, id); !errors.Is(err, core.ErrNotFound) {
			continue
		}
		o.recoverMu.Lock()
		if r := o.recoveries[id]; r != nil {
			if r.cancel != nil {
				r.cancel()
			}
			delete(o.recoveries, id)
		}
		delete(o.exitLogs, id)
		o.recoverMu.Unlock()
	}
}

// exitMessage words a container event for the timeline. Docker's oom event is the evidence
// of an out-of-memory kill, against the container's own memory limit (not the node's memory).
// Exit code 137 only says the process got SIGKILL: an OOM kill, a stop timeout or an operator
// kill all look the same. With a memory limit it is reported as "usually out of memory", since
// gVisor may not raise the oom event; without one it stays a plain SIGKILL. Only an instance
// that was serving gets that reading: one Berth is draining or starting is killed after its
// stop grace when it ignores SIGTERM, which is the ordinary end of a version.
func exitMessage(ev *agentpb.ContainerEvent, res *core.Resources, state core.InstanceState) string {
	mem := 0
	if res != nil && (state == core.InstanceHealthy || ev.GetAction() == "oom") {
		mem = res.MemoryMB
	}
	return core.InstanceExitMessage(ev.GetInstanceId(), ev.GetAction(), ev.GetExitCode(), mem)
}

// moveOff queues one redeploy per service with live instances on the node (see failover.go).
func (o *Orchestrator) moveOff(ctx context.Context, nodeID, why string) {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Error("move services off node: load instances", "node", nodeID, "err", err)
		return
	}
	o.queueMoves(ctx, live, nodeID, why)
}

// queueMoves queues one redeploy per (service, environment) with an instance in live on the node.
func (o *Orchestrator) queueMoves(ctx context.Context, live []core.Instance, nodeID, why string) {
	type key struct{ org, svc, env string }
	seen := map[key]bool{}
	for _, i := range live {
		k := key{i.OrgID, i.ServiceID, i.EnvironmentID}
		if i.NodeID != nodeID || seen[k] {
			continue
		}
		seen[k] = true
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if err != nil || svc.Deleting || svc.Paused {
			continue
		}
		if env, err := os.Environment(ctx, i.EnvironmentID); err != nil || env.Status == core.EnvDeleted || env.Status == core.EnvSleeping || (svc.Sleeping && env.Kind == core.EnvProduction) {
			continue // a closed/sleeping preview or sleeping Scale-to-Zero service has nothing to move
		}
		d := &core.Deployment{
			ID: newID("dep_"), OrgID: i.OrgID, ProjectID: svc.ProjectID, ServiceID: svc.ID,
			EnvironmentID: i.EnvironmentID, Status: core.DeployQueued, Trigger: "config",
			CreatedAt: o.cfg.Now(),
		}
		o.keepImage(ctx, os, d)
		if err := os.CreateDeployment(ctx, d); err != nil {
			o.log.Error("move services off node: queue redeploy", "service", svc.ID, "err", err)
			continue
		}
		o.event(ctx, os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to move the service off node %s, %s.", nodeID, why))
	}
	if len(seen) > 0 {
		o.Kick()
	}
}

// StopService implements core.ServiceStopper. Call it before deleting the service row: it reads
// the service to find its environments (it falls back to the live route table otherwise).
func (o *Orchestrator) StopService(ctx context.Context, orgID, serviceID string) error {
	defer o.stopRuns(ctx, serviceID+"|", errServiceStopped)()

	os := o.store.Org(orgID)
	envs := map[string]bool{}
	if svc, err := os.Service(ctx, serviceID); err == nil {
		list, err := os.Environments(ctx, svc.ProjectID)
		if err != nil {
			return fmt.Errorf("list environments: %w", err)
		}
		for _, e := range list {
			envs[e.ID] = true
		}
	} else {
		live, err := o.store.System().AllLiveInstances(ctx)
		if err != nil {
			return fmt.Errorf("load instances: %w", err)
		}
		for _, i := range live {
			if i.OrgID == orgID && i.ServiceID == serviceID {
				envs[i.EnvironmentID] = true
			}
		}
	}
	envIDs := make([]string, 0, len(envs))
	for e := range envs {
		envIDs = append(envIDs, e)
	}
	sort.Strings(envIDs)

	var stop []core.Instance
	for _, env := range envIDs {
		if ds, err := os.Deployments(ctx, serviceID, env, 100); err == nil {
			for _, d := range ds {
				if d.Status == core.DeployQueued {
					_ = os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", o.cfg.Now())
				}
			}
		}
		insts, err := os.ServiceInstances(ctx, serviceID, env)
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
		o.unkeep(i.ID)
		i.State, i.Weight = core.InstanceDraining, 0
		o.stopInstance(ctx, os, i, 10, core.InstanceStopped) // left draining (and queued) if it cannot be stopped now
	}
	if routeErr != nil {
		return fmt.Errorf("instances stopped, but %w", routeErr)
	}
	return nil
}
