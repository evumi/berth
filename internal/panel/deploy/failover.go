package deploy

// P1 multi-node failover: a node that stays offline longer than Config.OfflineGrace gets its
// services redeployed to the nodes that are still up. Traefik's health checks already drop the
// dead backends in the meantime; the redeploy restores the replica count.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// Pace of the retries after a failed failover run: the base doubles up to the max. Variables so
// tests can shorten them.
type failoverAttempt struct{ cancel context.CancelFunc }

var errFailoverPending = errors.New("failover replacement is not live yet")

var (
	failoverRetryBase = 30 * time.Second
	failoverRetryMax  = 5 * time.Minute
)

// NodeDisconnected starts the failover timer for a node and re-renders the routes. The node's
// backends stay in them for the presence grace (its containers keep running through an agent
// restart or a network blip; Traefik's health checks cover the dead ones) and leave when the
// grace ends. Wire it as agentsrv.Hooks.OnDisconnect.
func (o *Orchestrator) NodeDisconnected(nodeID string) {
	o.mu.Lock()
	if o.withdrawn == nil {
		o.withdrawn = map[string]bool{}
	}
	o.withdrawn[nodeID] = true
	o.mu.Unlock()
	o.refreshRoutesAsync(nodeID, false)
	if o.cfg.OfflineGrace < 0 {
		return
	}
	o.armFailover(nodeID, o.cfg.OfflineGrace, 0)
}

// ResumeFailovers arms the failover of every node not connected at startup: offline ones and
// those a previous process left "online" (agentsrv resets them concurrently, so the status read
// here may still be the stale one). The grace counts from now, not from LastSeen: while the panel
// was down it could not tell an unreachable node from its own outage, and agents need a moment
// to reconnect to the new process. The timers do not survive a restart, so call it once the
// store is ready. A node that reconnects cancels its entry.
func (o *Orchestrator) ResumeFailovers(ctx context.Context) error {
	if o.cfg.OfflineGrace < 0 {
		return nil
	}
	nodes, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	// A node that has not found a restored panel yet still runs its services: failing it over
	// would start second copies and promote replicas next to running primaries.
	grace := max(o.cfg.OfflineGrace, o.cfg.FailoverHoldUntil.Sub(o.cfg.Now()))
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, n := range nodes {
		if (n.Status != core.NodeOffline && n.Status != core.NodeOnline) || n.LastSeen.IsZero() || o.offline[n.ID] != nil || o.connected(n.ID) {
			continue
		}
		o.armFailoverLocked(n.ID, grace, 0)
	}
	return nil
}

// cancelFailover stops a pending failover. OnHello (the node reconnected) and NodeRemoved call
// it; the routes are pushed again so a reconnected node gets its backends back.
func (o *Orchestrator) cancelFailover(nodeID string) {
	o.mu.Lock()
	// Withdrawn even when no failover is pending any more (it completed, or grace is off).
	wasOffline := o.offline[nodeID] != nil || o.failovers[nodeID] != nil || o.withdrawn[nodeID]
	delete(o.withdrawn, nodeID)
	if t := o.offline[nodeID]; t != nil {
		t.Stop()
		delete(o.offline, nodeID)
	}
	if a := o.failovers[nodeID]; a != nil {
		a.cancel()
		delete(o.failovers, nodeID)
	}
	o.mu.Unlock()
	// OnHello already refreshes this node. A cluster-wide refresh is only needed
	// when disconnect handling previously withdrew its backends on other nodes.
	if wasOffline {
		o.refreshRoutesAsync(nodeID, true)
	}
}

// refreshRoutesAsync re-renders the routes after a node went offline or came back; the router
// also pushes the east-west backends. It runs in its own goroutine so the agent callback does not
// wait for the pushes. With onlineOnly the push is skipped while the node is not online.
func (o *Orchestrator) refreshRoutesAsync(nodeID string, onlineOnly bool) {
	o.mu.Lock()
	base := o.runCtx
	o.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(base, o.cfg.RouteTimeout)
		defer cancel()
		if onlineOnly {
			n, err := o.store.System().Node(ctx, nodeID)
			if err != nil {
				if !errors.Is(err, core.ErrNotFound) && base.Err() == nil {
					o.log.Warn("refresh routes: load node", "node", nodeID, "err", err)
				}
				return
			}
			if n.Status != core.NodeOnline {
				return
			}
		}
		if err := o.router.RefreshRoutes(ctx); err != nil && base.Err() == nil {
			o.log.Warn("refresh routes after node status change", "node", nodeID, "err", err)
		}
		o.syncPublicTCP(ctx)
	}()
}

func (o *Orchestrator) armFailover(nodeID string, d time.Duration, failures int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.armFailoverLocked(nodeID, d, failures)
}

// armFailoverLocked needs o.mu. The callback takes o.mu before it reads its timer, so it cannot
// run before the timer is stored.
func (o *Orchestrator) armFailoverLocked(nodeID string, d time.Duration, failures int) {
	if o.runCtx.Err() != nil {
		return
	}
	if t := o.offline[nodeID]; t != nil {
		t.Stop()
	}
	if a := o.failovers[nodeID]; a != nil {
		a.cancel()
		delete(o.failovers, nodeID)
	}
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		o.mu.Lock()
		fired := t
		o.mu.Unlock()
		o.failover(nodeID, fired, failures)
	})
	o.offline[nodeID] = t
}

// failover runs a node's failover when its timer fires. A timer that was cancelled or replaced
// does nothing. A failed run is retried, with backoff, for as long as the node stays offline.
func (o *Orchestrator) failover(nodeID string, fired *time.Timer, failures int) {
	o.mu.Lock()
	if o.offline[nodeID] != fired {
		o.mu.Unlock()
		return
	}
	base := o.runCtx
	ctx, cancel := context.WithTimeout(base, time.Minute)
	if o.failovers == nil {
		o.failovers = map[string]*failoverAttempt{}
	}
	a := &failoverAttempt{cancel: cancel}
	o.failovers[nodeID] = a
	o.failoverWG.Add(1)
	o.mu.Unlock()
	defer o.failoverWG.Done()
	err := o.failoverNow(ctx, nodeID)
	cancel()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failovers[nodeID] != a || o.offline[nodeID] != fired {
		return
	}
	delete(o.failovers, nodeID)
	delete(o.offline, nodeID)
	if err == nil || base.Err() != nil {
		return
	}
	delay, nextFailures := failoverRetryBase, 0
	if !errors.Is(err, errFailoverPending) {
		nextFailures = failures + 1
		delay = failoverRetryDelay(nextFailures)
		o.log.Warn("failover failed; retrying", "node", nodeID, "retry_in", delay, "err", err)
	}
	o.armFailoverLocked(nodeID, delay, nextFailures)
}

func (o *Orchestrator) stopFailovers() {
	o.mu.Lock()
	for id, t := range o.offline {
		t.Stop()
		delete(o.offline, id)
	}
	for id, a := range o.failovers {
		a.cancel()
		delete(o.failovers, id)
	}
	o.mu.Unlock()
	o.failoverWG.Wait()
}

func failoverRetryDelay(failures int) time.Duration {
	d := failoverRetryBase
	for i := 1; i < failures && d < failoverRetryMax; i++ {
		d *= 2
	}
	return min(d, failoverRetryMax)
}

// failoverNow queues the redeploys of the services that have an instance on the node, while the
// node is still offline and another worker is online. An error means the run must be retried.
func (o *Orchestrator) failoverNow(ctx context.Context, nodeID string) error {
	n, err := o.offlineNode(ctx, nodeID)
	if n == nil || err != nil {
		return err
	}
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return fmt.Errorf("load instances: %w", err)
	}
	// Promotion needs no worker: replicas already run on other nodes.
	promoted := o.promoteRedisPrimaries(ctx, nodeID, live)
	if promoted != nil && !errors.Is(promoted, errFailoverPending) {
		o.log.Warn("redis failover failed; retrying", "node", nodeID, "err", promoted)
	}
	if err := o.promoteLibSQLPrimaries(ctx, nodeID, live); err != nil {
		if !errors.Is(err, errFailoverPending) {
			o.log.Warn("libsql failover failed; retrying", "node", nodeID, "err", err)
		}
		promoted = errors.Join(promoted, err)
	}
	// Storage standbys already run elsewhere too; volumes are never moved.
	if o.cfg.PromoteStorage != nil {
		if err := o.cfg.PromoteStorage(ctx, nodeID); err != nil {
			o.log.Warn("object storage failover failed; retrying", "node", nodeID, "err", err)
			promoted = errors.Join(promoted, err)
		}
	}
	// Without another worker the redeploys would wait in the queue and then rerun on this node
	// once it is back, so the run waits until a worker is online.
	if _, err := o.placer.BuildNode(ctx, scheduler.BuildOpts{NeedWorker: true}); err != nil {
		return errors.Join(fmt.Errorf("pick a worker: %w", err), promoted)
	}
	// The node may have reconnected while the instances were read.
	if n, err = o.offlineNode(ctx, nodeID); n == nil || err != nil {
		return err
	}
	o.log.Warn("node offline past the grace period; moving its services", "node", nodeID, "grace", o.cfg.OfflineGrace)
	if err := o.queueFailover(ctx, n, live); err != nil {
		return err
	}
	return promoted
}

// offlineNode returns the node while it is out of contact; nil when it is online or was removed.
func (o *Orchestrator) offlineNode(ctx context.Context, nodeID string) (*core.Node, error) {
	n, err := o.store.System().Node(ctx, nodeID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load node: %w", err)
	}
	if n.Status != core.NodeOffline || n.OfflineState != core.NodeInService || o.connected(nodeID) {
		return nil, nil
	}
	return n, nil
}

// queueFailover queues one redeploy per service and environment with an instance on the node,
// unless the service already has a deployment created since the node was last seen that is in
// progress or live. A run that failed part way is therefore completed by the retry without
// duplicating the redeploys it already queued.
func (o *Orchestrator) queueFailover(ctx context.Context, n *core.Node, live []core.Instance) error {
	o.failoverMu.Lock()
	defer o.failoverMu.Unlock()
	defer o.Kick()
	why := "which has been offline for more than " + o.cfg.OfflineGrace.String()
	type key struct{ org, svc, env string }
	seen := map[key]bool{}
	pending := false
	for _, i := range live {
		k := key{i.OrgID, i.ServiceID, i.EnvironmentID}
		if i.NodeID != n.ID || seen[k] {
			continue
		}
		seen[k] = true
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load service %s: %w", i.ServiceID, err)
		}
		if svc.Deleting || svc.Paused || len(svc.Volumes) > 0 || databases.Replicated(svc) {
			continue
		}
		env, err := os.Environment(ctx, i.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load environment %s: %w", i.EnvironmentID, err)
		}
		if env.Status != core.EnvActive && env.Kind == core.EnvPreview {
			continue // a closed or sleeping preview has nothing to move
		}
		if svc.Sleeping && env.Kind == core.EnvProduction {
			continue // a sleeping Scale-to-Zero service runs no production containers on purpose
		}
		moved, waiting, failed, err := movedSince(ctx, os, svc.ID, env.ID, n.ID, svc.ReplicasIn(env.Kind), n.LastSeen)
		if err != nil {
			return err
		}
		if !moved && failed >= maxFailoverReplacements {
			// The replacement itself is broken (image, capacity, config): queueing it again on
			// every retry fixes nothing. Its failed deployments say why; a new deployment or the
			// node coming back ends this.
			o.log.Warn("failover replacement failed repeatedly; not queued again", "node", n.ID, "service", svc.ID, "failed", failed)
			continue
		}
		if moved {
			pending = pending || waiting
			continue
		}
		// Cancellation and fresh connection checks cover a reconnect while tenant rows were read.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if current, err := o.offlineNode(ctx, n.ID); current == nil || err != nil {
			return err
		}
		if svc.Source.Type != core.SourceDatabase && env.Kind == core.EnvProduction {
			ports, err := os.ServicePublicPorts(ctx, svc.ID)
			if err != nil {
				return fmt.Errorf("load public ports of %s: %w", svc.ID, err)
			}
			if dbexternal.HasDirectPorts(ports) && dbexternal.DirectNode(ports) == n.ID {
				target, err := o.findPublicPortTarget(ctx, n.ID, svc, env.ID, ports)
				if err != nil {
					return fmt.Errorf("find failover target for public ports of %s: %w", svc.ID, err)
				}
				if target == "" {
					o.log.Warn("skipping failover: direct public port conflicts on all online workers", "node", n.ID, "service", svc.ID)
					continue
				}
				if err := o.migrateDirectPublicPorts(ctx, i.OrgID, svc.ID, target, ports); err != nil {
					o.log.Warn("skipping failover: could not migrate direct public ports", "node", n.ID, "service", svc.ID, "target", target, "err", err)
					continue
				}
			}
		}
		pending = true
		d := &core.Deployment{
			ID: newID("dep_"), OrgID: i.OrgID, ProjectID: svc.ProjectID, ServiceID: svc.ID,
			EnvironmentID: i.EnvironmentID, Status: core.DeployQueued, Trigger: "config",
			CreatedAt: o.cfg.Now(),
		}
		o.keepImage(ctx, os, d)
		if err := os.CreateDeployment(ctx, d); err != nil {
			return fmt.Errorf("queue redeploy of %s: %w", svc.ID, err)
		}
		if current, err := o.offlineNode(ctx, n.ID); ctx.Err() != nil || current == nil || err != nil {
			_ = os.UpdateDeploymentStatus(context.WithoutCancel(ctx), d.ID, core.DeployQueued, core.DeployCancelled, "node reconnected before failover dispatch", o.cfg.Now())
			return err
		}
		o.event(ctx, os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to move the service off node %s, %s.", n.ID, why))
	}
	if pending {
		return errFailoverPending
	}
	return nil
}

// maxFailoverReplacements is how many failed replacements of one service a node's outage
// queues before the failover leaves that service alone.
const maxFailoverReplacements = 3

// movedSince separates a pending replacement from a completed recovery. Creation times
// are not evidence of placement: the old live version may have been created just before loss.
// failed counts the newest deployments in a row that were created after lost and failed.
func movedSince(ctx context.Context, os store.OrgStore, svcID, envID, failedNode string, replicas int, lost time.Time) (moved, pending bool, failed int, err error) {
	ds, err := os.Deployments(ctx, svcID, envID, 50)
	if err != nil {
		return false, false, 0, fmt.Errorf("list deployments of %s: %w", svcID, err)
	}
	streak := true
	for _, d := range ds {
		if d.AwaitingApproval || d.Trigger == core.TriggerScale {
			// A release held for approval may wait for hours and a scale replaces nothing:
			// neither is the replacement, nor a reason to wait for one.
			continue
		}
		if d.InProgress() {
			return true, true, failed, nil
		}
		if streak && d.Status == core.DeployFailed && d.CreatedAt.After(lost) {
			failed++
		} else {
			streak = false
		}
		if d.Status == core.DeployLive {
			insts, err := os.Instances(ctx, d.ID)
			if err != nil {
				return false, false, failed, err
			}
			onFailedNode, healthy := false, 0
			for _, i := range insts {
				if i.NodeID == failedNode && i.State != core.InstanceStopped && i.State != core.InstanceFailed {
					onFailedNode = true
				}
				if i.NodeID != failedNode && i.State == core.InstanceHealthy {
					healthy++
				}
			}
			if !onFailedNode && healthy >= replicas {
				return true, false, failed, nil
			}
		}
	}
	return false, false, failed, nil
}

// keepImage makes a move redeploy run the version that is live now instead of rebuilding from
// the branch head, when that image can run anywhere (pulled from a registry). Images that exist
// only in one node's Docker store (P0 local builds) are rebuilt, from the live commit (not the
// branch head) so the move does not change the version.
// KeepImage is keepImage for redeploys queued outside the orchestrator.
func (o *Orchestrator) KeepImage(ctx context.Context, os store.OrgStore, d *core.Deployment) {
	o.keepImage(ctx, os, d)
}

func (o *Orchestrator) keepImage(ctx context.Context, os store.OrgStore, d *core.Deployment) {
	live, err := os.LiveDeployment(ctx, d.ServiceID, d.EnvironmentID)
	if err != nil || live.Image == "" {
		return
	}
	if strings.HasPrefix(live.Image, o.cfg.LocalImagePrefix) {
		d.CommitSHA, d.CommitMessage = live.CommitSHA, live.CommitMessage
		return
	}
	d.Image, d.ImageArch, d.CommitSHA, d.CommitMessage = live.Image, live.ImageArch, live.CommitSHA, live.CommitMessage
}
