package deploy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// VolumeMover copies a Docker named volume from one node to another. It returns nil only once
// the target holds a complete copy; the source volume is left in place.
type VolumeMover interface {
	MoveVolume(ctx context.Context, from, to, volume string) error
}

// Statuses of an OfflineItem.
const (
	OfflineMoving = "moving"
	OfflineMoved  = "moved"
	OfflineFailed = "failed"
)

// OfflineItem is one service of a node taken offline. Reason says why a failed item failed.
type OfflineItem struct {
	DrainItem
	Status string `json:"status"`
}

// OfflineReport is where taking a node offline stands.
type OfflineReport struct {
	NodeID string                `json:"node_id"`
	State  core.NodeOfflineState `json:"state"`
	Items  []OfflineItem         `json:"items"`
}

// offlineMove is the in-memory state of a node's take-offline. The node row keeps the state
// that survives a restart.
type offlineMove struct {
	active bool
	at     time.Time
	rep    OfflineReport
	// cordoned is the cordon the admin had set before the take-offline (which cordons the
	// node itself), restored by BringNodeOnline. Not persisted: after a panel restart the node
	// comes back uncordoned, as before.
	cordoned, cordonKnown bool
}

// offlineJob is one service of the node that has to move; idx is its item in the report.
type offlineJob struct {
	idx     int
	org     string
	env     string
	svc     *core.Service
	insts   []core.Instance
	blocked bool
	dep     string
	dormant bool
}

var errNodeOffline = errors.New("the node is being taken offline")

// SetVolumeMover sets how volumes are copied between nodes. Without one, services with volumes
// fail to move.
func (o *Orchestrator) SetVolumeMover(m VolumeMover) {
	o.mu.Lock()
	o.volumes = m
	o.mu.Unlock()
}

// TakeNodeOffline cordons the node and moves every service with an instance on it to another
// node. Stateful services copy their volumes first. The node becomes offline once they have
// all moved, or failed when some could not (it stays cordoned). The moves run in the background;
// NodeOfflineReport follows them. Errors: core.ErrNotFound for an unknown node, core.ErrConflict
// when a take-offline is running or no other node can take the services.
func (o *Orchestrator) TakeNodeOffline(ctx context.Context, nodeID string) error {
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	n, err := o.store.System().Node(ctx, nodeID)
	if err != nil {
		return err
	}
	if err := o.checkOfflineTarget(ctx, n); err != nil {
		return err
	}
	jobs, items, err := o.planOffline(ctx, nodeID)
	if err != nil {
		return err
	}
	o.mu.Lock()
	m := o.offlineLocked(nodeID)
	if m.active || n.OfflineState == core.NodeOfflineMoving {
		o.mu.Unlock()
		return fmt.Errorf("node %s is already being taken offline: %w", nodeID, core.ErrConflict)
	}
	at := o.cfg.Now()
	m.active, m.at = true, at
	m.rep = OfflineReport{NodeID: nodeID, State: core.NodeOfflineMoving, Items: items}
	m.cordoned, m.cordonKnown = n.Cordoned, true
	o.mu.Unlock()

	fail := func(err error) error {
		o.mu.Lock()
		delete(o.offlines, nodeID)
		o.mu.Unlock()
		return err
	}
	if err := o.store.System().SetNodeScheduling(ctx, nodeID, store.NodeScheduling{Worker: n.Worker, Builder: n.Builder, Cordoned: true}); err != nil {
		return fail(fmt.Errorf("cordon the node: %w", err))
	}
	if err := o.store.System().SetNodeOffline(ctx, nodeID, core.NodeOfflineMoving, "", &at); err != nil {
		return fail(fmt.Errorf("mark the node moving: %w", err))
	}
	// Re-read after fencing placement: an instance may have arrived during the first plan.
	jobs, items, err = o.planOffline(ctx, nodeID)
	if err != nil {
		_ = o.store.System().SetNodeOffline(context.WithoutCancel(ctx), nodeID, core.NodeOfflineFailed, "could not plan the move; retry taking the node offline", &at)
		return fail(err)
	}
	o.mu.Lock()
	m.rep.Items = items
	base := o.runCtx
	o.mu.Unlock()
	o.bg.Add(1)
	go o.runOffline(base, nodeID, jobs)
	return nil
}

func (o *Orchestrator) checkOfflineTarget(ctx context.Context, n *core.Node) error {
	nodes, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	worker, ingress := false, !n.Ingress
	for _, t := range nodes {
		if t.ID == n.ID || t.Status != core.NodeOnline || t.OfflineState != core.NodeInService || !o.connected(t.ID) {
			continue
		}
		worker = worker || (t.Worker && !t.Cordoned)
		ingress = ingress || t.Ingress
	}
	if !ingress {
		return fmt.Errorf("node %s is the last online ingress; configure another ingress and move DNS before taking it offline: %w", n.ID, core.ErrConflict)
	}
	if !worker {
		return fmt.Errorf("no other online worker can take the services of node %s: %w", n.ID, core.ErrConflict)
	}
	return nil
}

// planOffline lists the services with an instance on the node, one job per service and
// environment. A service that cannot move is reported as failed and gets no job to run.
func (o *Orchestrator) planOffline(ctx context.Context, nodeID string) ([]*offlineJob, []OfflineItem, error) {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load instances: %w", err)
	}
	type key struct{ org, svc, env string }
	jobs := map[key]*offlineJob{}
	skip := map[key]bool{}
	for _, i := range live {
		k := key{i.OrgID, i.ServiceID, i.EnvironmentID}
		if i.NodeID != nodeID || skip[k] {
			continue
		}
		if j := jobs[k]; j != nil {
			j.insts = append(j.insts, i)
			continue
		}
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			skip[k] = true
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("load service %s: %w", i.ServiceID, err)
		}
		if svc.Deleting {
			skip[k] = true
			continue
		}
		env, err := os.Environment(ctx, i.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			skip[k] = true
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("load environment %s: %w", i.EnvironmentID, err)
		}
		if env.Status == core.EnvDeleted || env.Status == core.EnvSleeping {
			skip[k] = true
			continue
		}
		jobs[k] = &offlineJob{org: i.OrgID, env: i.EnvironmentID, svc: svc, insts: []core.Instance{i}}
	}

	// Pins survive sleeping previews and stopped containers; moving only live instances loses
	// their data the next time they wake. VolumeScopes also includes managed capability services.
	scopes, err := o.store.System().VolumeScopes(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load volume scopes: %w", err)
	}
	for _, sc := range scopes {
		k := key{sc.OrgID, sc.ServiceID, sc.EnvironmentID}
		if jobs[k] != nil {
			continue
		}
		os := o.store.Org(sc.OrgID)
		svc, err := os.Service(ctx, sc.ServiceID)
		if err != nil {
			return nil, nil, fmt.Errorf("load volume service: %w", err)
		}
		if svc.Deleting {
			continue
		}
		if len(svc.Volumes) == 0 {
			if svc.Source.Type == core.SourceDatabase {
				a, err := os.ExternalAccess(ctx, svc.ID)
				if err != nil && !errors.Is(err, core.ErrNotFound) {
					return nil, nil, err
				}
				env, err := os.Environment(ctx, sc.EnvironmentID)
				if err != nil {
					return nil, nil, err
				}
				if a != nil && a.Enabled && a.NodeID == nodeID && env.Kind == core.EnvProduction {
					jobs[k] = &offlineJob{org: sc.OrgID, env: sc.EnvironmentID, svc: svc, dormant: true}
				}
			}
			continue
		}
		pin, err := os.VolumeNode(ctx, svc.ID, sc.EnvironmentID)
		if err != nil {
			return nil, nil, fmt.Errorf("load volume pin: %w", err)
		}
		if pin == "" && databases.Replicated(svc) {
			members, err := os.DBMembers(ctx, svc.ID, sc.EnvironmentID)
			if err != nil {
				return nil, nil, err
			}
			for _, m := range members {
				if m.NodeID == nodeID {
					pin = nodeID
					break
				}
			}
		}
		if pin == "" {
			insts, err := os.ServiceInstances(ctx, svc.ID, sc.EnvironmentID)
			if err != nil {
				return nil, nil, err
			}
			var newest time.Time
			for _, i := range insts {
				if i.ContainerID != "" && i.State != core.InstanceFailed && (pin == "" || i.CreatedAt.After(newest)) {
					pin, newest = i.NodeID, i.CreatedAt
				}
			}
		}
		if pin != nodeID {
			continue
		}
		jobs[k] = &offlineJob{org: sc.OrgID, env: sc.EnvironmentID, svc: svc, dormant: true}
	}

	list := make([]*offlineJob, 0, len(jobs))
	for _, j := range jobs {
		list = append(list, j)
	}
	sort.Slice(list, func(a, b int) bool {
		x, y := list[a], list[b]
		if x.svc.Name != y.svc.Name {
			return x.svc.Name < y.svc.Name
		}
		return x.svc.ID+x.env < y.svc.ID+y.env
	})
	items := []OfflineItem{}
	for idx, j := range list {
		j.idx = idx
		item := OfflineItem{DrainItem: DrainItem{OrgID: j.org, ServiceID: j.svc.ID, ServiceName: j.svc.Name, EnvironmentID: j.env}, Status: OfflineMoving}
		reason, err := o.offlineBlocker(ctx, j)
		if err != nil {
			return nil, nil, err
		}
		if reason != "" {
			j.blocked = true
			item.Status, item.Reason = OfflineFailed, reason
		}
		items = append(items, item)
	}
	return list, items, nil
}

// offlineBlocker is why a service cannot move at all ("" when it can). Without a registry an
// image built on the node exists only there, and a replicated database moves member by member.
func (o *Orchestrator) offlineBlocker(ctx context.Context, j *offlineJob) (string, error) {
	if j.svc.Platform == core.PlatformStorage {
		return "managed object storage requires its replication migration workflow; move it explicitly", nil
	}
	if databases.Replicated(j.svc) {
		members, err := o.store.Org(j.org).DBMembers(ctx, j.svc.ID, j.env)
		if err != nil {
			return "", err
		}
		if j.svc.Replicas > 1 || len(members) > 1 {
			return "a replicated database moves member by member; move it explicitly", nil
		}
		if len(members) == 1 && (members[0].Ordinal != 0 || members[0].PromotionPending) {
			return "the database needs member reconciliation before its data can move", nil
		}
	}
	live, err := o.store.Org(j.org).LiveDeployment(ctx, j.svc.ID, j.env)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return "", fmt.Errorf("load the live deployment of %s: %w", j.svc.ID, err)
	}
	if err == nil && live != nil && strings.HasPrefix(live.Image, o.cfg.LocalImagePrefix) {
		return "its image is built on this node, and without a registry no other node can run it", nil
	}
	return "", nil
}

// runOffline moves the services in the background and then records the node's state. A panel
// stop leaves the state as it is; RecoverNodeOffline marks it failed on the next start.
func (o *Orchestrator) runOffline(ctx context.Context, nodeID string, jobs []*offlineJob) {
	defer o.bg.Done()
	for _, j := range jobs {
		if ctx.Err() != nil {
			return
		}
		if !j.blocked {
			o.moveStateful(ctx, nodeID, j)
		}
	}
	if ctx.Err() != nil {
		return
	}
	o.finishOffline(ctx, nodeID)
}

// moveStateful moves a service whose data is on the node. Its external access and volumes go to
// a target node and it starts there. Until the volumes are pinned to the target, a failure leaves
// the data on the node, and when its instances were already stopped it is started again there.
func (o *Orchestrator) moveStateful(ctx context.Context, nodeID string, j *offlineJob) {
	fail := func(reason string) { o.setOfflineItem(nodeID, j.idx, OfflineFailed, reason) }
	mover := o.volumeMover()
	if len(j.svc.Volumes) > 0 && mover == nil {
		fail("volume transfer is not configured")
		return
	}
	if !o.connected(nodeID) {
		fail("the node is unreachable, so its writers cannot be stopped")
		return
	}
	os := o.store.Org(j.org)
	releaseHold := o.stopRuns(ctx, j.svc.ID+"|"+j.env, errNodeOffline)
	var once sync.Once
	release := func() { once.Do(releaseHold) }
	defer release()
	if ctx.Err() != nil {
		return
	}
	// Reload configuration after cancelling an in-flight deployment.
	fresh, err := os.Service(ctx, j.svc.ID)
	if err != nil || fresh.Deleting {
		fail("the service is no longer available")
		return
	}
	j.svc = fresh
	if reason, err := o.offlineBlocker(ctx, j); err != nil || reason != "" {
		fail("service configuration changed; reconcile it before retrying")
		return
	}
	target, err := o.offlineTarget(ctx, j.svc)
	if err != nil {
		fail(offlineTargetReason(j.svc, err))
		return
	}
	pin, err := os.VolumeNode(ctx, j.svc.ID, j.env)
	if err != nil {
		fail("could not load its volume pin")
		return
	}
	if len(j.svc.Volumes) > 0 && pin != "" && pin != nodeID {
		fail("its volumes are pinned to another node; reconcile placement first")
		return
	}
	var prevMembers []core.DBMember
	if databases.Replicated(j.svc) {
		prevMembers, err = os.DBMembers(ctx, j.svc.ID, j.env)
		if err != nil || len(prevMembers) > 1 || j.svc.Replicas > 1 {
			fail("replicated database membership changed; retry after reconciling it")
			return
		}
	}
	var prevExt *store.ExternalAccess
	env, err := os.Environment(ctx, j.env)
	if err != nil {
		fail("could not load the deployment environment")
		return
	}
	if j.svc.Source.Type == core.SourceDatabase && env.Kind == core.EnvProduction {
		a, err := os.ExternalAccess(ctx, j.svc.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			fail("could not load external access")
			return
		}
		if err == nil && a.Enabled && a.NodeID == nodeID {
			prev := *a
			prevExt = &prev
		}
	}
	if len(j.svc.Volumes) == 0 && prevExt == nil {
		id, err := o.queueOffline(ctx, j, "to move off the node being taken offline")
		if err != nil {
			fail("could not queue replacement")
			return
		}
		j.dep = id
		release()
		live, _, err := o.awaitDeployment(ctx, j.org, id)
		if err != nil || !live {
			fail("replacement did not become live; source retained")
			return
		}
		stopHold := o.stopRuns(ctx, j.svc.ID+"|"+j.env, errNodeOffline)
		defer stopHold()
		var stopped bool
		if err := o.stopOffline(ctx, os, j, nodeID, &stopped); err != nil {
			fail("replacement is live but source containers could not all stop")
			return
		}
		if err := o.verifyOffline(ctx, nodeID, j); err != nil {
			fail("replacement is not healthy elsewhere")
			return
		}
		o.setOfflineItem(nodeID, j.idx, OfflineMoved, "")
		return
	}
	stopped := false
	placementCommitted := false
	var copied []string
	rollback := func(reason string) {
		// Do not restart a source writer until every target writer is confirmed stopped.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RunTimeout)
		defer cancel()
		if j.dep != "" {
			stopTarget := o.stopRuns(rctx, j.svc.ID+"|"+j.env, errNodeOffline)
			defer stopTarget()
		}
		if j.dep != "" && len(copied) > 0 {
			// A started destination can contain writes absent on the source. Keep
			// its durable pins authoritative; never silently roll back that data.
			insts, err := os.Instances(rctx, j.dep)
			if err != nil {
				fail(reason + "; destination outcome unknown; source remains stopped")
				return
			}
			all, err := os.ServiceInstances(rctx, j.svc.ID, j.env)
			if err != nil {
				fail(reason + "; destination outcome unknown; source remains stopped")
				return
			}
			for _, i := range all {
				if i.NodeID != nodeID {
					insts = append(insts, i)
				}
			}
			if destinationRan(insts) {
				fail(reason + "; destination may contain newer writes; source remains stopped and destination pins retained for recovery")
				return
			}
		}
		if j.dep != "" {
			var touched bool
			if err := o.stopOffline(rctx, os, j, target, &touched); err != nil {
				fail(reason + "; target could not be stopped, source remains fenced")
				return
			}
		}
		// Only copies completed by this attempt, before any target deployment, are
		// disposable. Once a target was started its volume may contain new writes.
		if j.dep == "" {
			for _, name := range copied {
				if _, err := o.call(rctx, target, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: name}}}); err != nil {
					reason += "; destination copy cleanup needs operator attention"
				}
			}
		} else if len(copied) > 0 {
			reason += "; destination data retained for inspection before retry"
		}
		if err := o.store.Tx(rctx, func(tx store.Store) error {
			os := tx.Org(j.org)
			if placementCommitted {
				for _, member := range prevMembers {
					if err := os.PutDBMember(rctx, &member); err != nil {
						return err
					}
				}
				if len(j.svc.Volumes) > 0 {
					if err := os.SetVolumeNode(rctx, j.svc.ID, j.env, nodeID); err != nil {
						return err
					}
				}
				if prevExt != nil {
					if err := o.moveOfflineExternal(rctx, tx, j.org, j.svc.ID, target, nodeID); err != nil {
						return err
					}
				}
			}
			// Recovery needs the failed state and source pins before it can dispatch.
			if err := tx.System().SetNodeOffline(rctx, nodeID, core.NodeOfflineFailed, "a workload could not move; source recovery requested", nil); err != nil {
				return err
			}
			if stopped && !j.dormant {
				_, err := o.queueOfflineStored(rctx, os, j, "to restore the service on its source after a failed move")
				return err
			}
			return nil
		}); err != nil {
			fail(reason + "; source recovery could not be recorded; source remains fenced")
			return
		}
		release()
		o.Kick()
		fail(reason)
	}
	if err := o.stopOffline(ctx, os, j, nodeID, &stopped); err != nil {
		rollback("source writers could not all be stopped; no data copied")
		return
	}
	for _, v := range j.svc.Volumes {
		name := dockerVolumeName(j.org, j.svc.ID, j.env, v.Name)
		if err := mover.MoveVolume(ctx, nodeID, target, name); err != nil {
			rollback("volume transfer failed; source data retained")
			return
		}
		copied = append(copied, name)
	}
	// Persist placement and the replacement together: a restart after moving the pins must
	// still find a deployment to start the destination.
	var destination string
	if err := o.store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(j.org)
		if prevExt != nil {
			if err := o.moveOfflineExternal(ctx, tx, j.org, j.svc.ID, nodeID, target); err != nil {
				return err
			}
		}
		if len(j.svc.Volumes) > 0 {
			if err := os.SetVolumeNode(ctx, j.svc.ID, j.env, target); err != nil {
				return err
			}
		}
		for _, member := range prevMembers {
			member.NodeID = target
			if err := os.PutDBMember(ctx, &member); err != nil {
				return err
			}
		}
		if !j.dormant {
			id, err := o.queueOfflineStored(ctx, os, j, "after moving off the node being taken offline")
			if err != nil {
				return err
			}
			destination = id
		}
		return nil
	}); err != nil {
		rollback("could not record destination placement")
		return
	}
	placementCommitted = true
	if j.dormant {
		o.setOfflineItem(nodeID, j.idx, OfflineMoved, "data moved; environment remains asleep")
		return
	}
	j.dep = destination
	// Dispatch needs this same hold. Release before waiting for the replacement.
	release()
	o.Kick()
	live, _, err := o.awaitDeployment(ctx, j.org, destination)
	if err != nil || !live {
		rollback("destination deployment did not become live")
		return
	}
	if err := o.verifyOffline(ctx, nodeID, j); err != nil {
		rollback("destination is not serving safely elsewhere")
		return
	}
	o.setOfflineItem(nodeID, j.idx, OfflineMoved, "")
}

// Move only placement on the current policy, preserving concurrent disables and CIDR edits.
// The caller holds a store transaction so the reservation and volume pins commit together.
func (o *Orchestrator) moveOfflineExternal(ctx context.Context, tx store.Store, orgID, svcID, from, to string) error {
	a, err := tx.Org(orgID).ExternalAccess(ctx, svcID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.NodeID != from {
		return fmt.Errorf("external placement changed during node migration: %w", core.ErrConflict)
	}
	a.NodeID = to
	return dbexternal.Assign(ctx, tx, orgID, a, o.cfg.ExternalPolicy)
}

func (o *Orchestrator) verifyOffline(ctx context.Context, nodeID string, j *offlineJob) error {
	insts, err := o.store.Org(j.org).ServiceInstances(ctx, j.svc.ID, j.env)
	if err != nil {
		return err
	}
	healthy := 0
	for _, i := range insts {
		if i.NodeID == nodeID && (i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining) {
			return errors.New("source still has a writer")
		}
		if i.DeploymentID == j.dep && i.State == core.InstanceHealthy && o.connected(i.NodeID) {
			healthy++
		}
	}
	if healthy < max(j.svc.Replicas, 1) {
		return errors.New("replacement instances are not healthy elsewhere")
	}
	return nil
}

// stopOffline takes the service's instances on the node out of the routes and stops them. It
// sets stopped as soon as a container may have been stopped, and fails when one is still live.
func (o *Orchestrator) stopOffline(ctx context.Context, os store.OrgStore, j *offlineJob, nodeID string, stopped *bool) (retErr error) {
	insts, err := os.ServiceInstances(ctx, j.svc.ID, j.env)
	if err != nil {
		return fmt.Errorf("load instances: %w", err)
	}
	var stop []core.Instance
	for _, i := range insts {
		if i.NodeID != nodeID {
			if j.dep == "" && len(j.svc.Volumes) > 0 && (i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining) {
				return errors.New("another node may still have a writer")
			}
			continue
		}
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			stop = append(stop, i)
		}
	}
	if len(stop) == 0 {
		if len(j.svc.Volumes) > 0 && len(o.pendingCleanup(j.svc.ID, j.env)) > 0 {
			return errors.New("a previous writer still awaits confirmed cleanup")
		}
		return nil
	}
	confirmed := map[string]bool{}
	grace := j.svc.StopGrace
	if grace <= 0 {
		grace = 10
	}
	// A failed remote stop leaves that container running. Restore its route without
	// changing any instance whose stop was acknowledged.
	defer func() {
		if retErr == nil {
			return
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
		defer cancel()
		for _, i := range stop {
			if confirmed[i.ID] {
				continue
			}
			_ = os.UpdateInstanceRouting(rctx, i.ID, core.InstanceDraining, i.State, i.Weight)
		}
		_ = o.refresh(rctx)
	}()
	for _, i := range stop {
		if err := os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0); err != nil {
			return fmt.Errorf("take instance %s out of the routes: %w", i.ID, err)
		}
		o.unkeep(i.ID)
	}
	if err := o.refresh(ctx); err != nil {
		return fmt.Errorf("source route withdrawal was not confirmed: %w", err)
	}
	for _, i := range stop {
		cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: i.ContainerID, GraceSeconds: int32(grace)}}}
		if i.ContainerID == "" {
			cmd = &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{InstanceId: i.ID}}}
		}
		if _, err := o.call(ctx, i.NodeID, cmd); err != nil {
			return fmt.Errorf("source stop was not acknowledged: %w", err)
		}
		confirmed[i.ID] = true
		*stopped = true
		if err := os.UpdateInstanceRouting(ctx, i.ID, core.InstanceDraining, core.InstanceStopped, 0); err != nil {
			return err
		}
		o.dequeueItem(i.NodeID, cleanupItem{container: i.ContainerID, instance: i.ID})
	}
	if len(j.svc.Volumes) > 0 && len(o.pendingCleanup(j.svc.ID, j.env)) > 0 {
		return errors.New("a previous writer still awaits confirmed cleanup")
	}
	left, err := os.ServiceInstances(ctx, j.svc.ID, j.env)
	if err != nil {
		return fmt.Errorf("load instances: %w", err)
	}
	for _, i := range left {
		if i.NodeID != nodeID {
			continue
		}
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			return fmt.Errorf("its container on node %s could not be stopped yet", nodeID)
		}
	}
	return nil
}

func (o *Orchestrator) offlineTarget(ctx context.Context, svc *core.Service) (string, error) {
	all, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return "", err
	}
	var allowed []string
	for _, n := range all {
		if n.Worker && !n.Cordoned && n.Status == core.NodeOnline && n.OfflineState == core.NodeInService && o.connected(n.ID) {
			allowed = append(allowed, n.ID)
		}
	}
	if len(allowed) == 0 {
		return "", errors.New("no eligible destination worker")
	}
	// The destination is where the service runs next: inside its deployment regions.
	if allowed = regionDestinations(all, allowed, svc.DeploymentRegions); len(allowed) == 0 {
		return "", errNoRegionDestination
	}
	ctx = scheduler.WithRegions(ctx, svc.DeploymentRegions)
	nodes, err := o.placer.Place(ctx, 1, svc.Resources.MemoryMB, allowed)
	if err != nil {
		return "", fmt.Errorf("no other node can take the service: %w", err)
	}
	if len(nodes) == 0 {
		return "", errors.New("no other node can take the service")
	}
	return nodes[0].ID, nil
}

// queueOffline queues a config redeploy of the job's service, which lands off the node
// (cordoned, so it is not a candidate; a volume or external pin decides where it runs).
func (o *Orchestrator) queueOffline(ctx context.Context, j *offlineJob, why string) (string, error) {
	id, err := o.queueOfflineStored(ctx, o.store.Org(j.org), j, why)
	if err == nil {
		o.Kick()
	}
	return id, err
}

func (o *Orchestrator) queueOfflineStored(ctx context.Context, os store.OrgStore, j *offlineJob, why string) (string, error) {
	d := &core.Deployment{
		ID: newID("dep_"), OrgID: j.org, ProjectID: j.svc.ProjectID, ServiceID: j.svc.ID,
		EnvironmentID: j.env, Status: core.DeployQueued, Trigger: "config", CreatedAt: o.cfg.Now(),
	}
	o.keepImage(ctx, os, d)
	if err := os.CreateDeployment(ctx, d); err != nil {
		return "", fmt.Errorf("queue the redeploy: %w", err)
	}
	o.event(ctx, os, d.ID, core.DeployQueued, "Queued "+why+".")
	return d.ID, nil
}

// awaitDeployment waits until the deployment reaches a final status; live reports whether it
// is live, msg is its error.
func (o *Orchestrator) awaitDeployment(ctx context.Context, org, depID string) (live bool, msg string, err error) {
	os := o.store.Org(org)
	for {
		d, err := os.Deployment(ctx, depID)
		if err != nil {
			return false, "", err
		}
		if d.Status.Terminal() {
			return d.Status == core.DeployLive, d.Error, nil
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(o.cfg.PollInterval):
		}
	}
}

func (o *Orchestrator) finishOffline(ctx context.Context, nodeID string) {
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	o.mu.Lock()
	m := o.offlineLocked(nodeID)
	var failed []string
	for _, it := range m.rep.Items {
		if it.Status == OfflineFailed {
			failed = append(failed, it.ServiceName)
		}
	}
	at := m.at
	o.mu.Unlock()

	state, msg := core.NodeOfflineDone, ""
	remaining, _, err := o.planOffline(ctx, nodeID)
	if err != nil || len(remaining) > 0 {
		state, msg = core.NodeOfflineFailed, "workloads or pinned data remain on the node; retry the move"
	}
	if len(failed) > 0 {
		state = core.NodeOfflineFailed
		msg = fmt.Sprintf("%d service(s) could not be moved: %s", len(failed), strings.Join(failed, ", "))
	}
	if err := o.store.System().SetNodeOffline(ctx, nodeID, state, msg, &at); err != nil {
		o.log.Error("take node offline: record the state", "node", nodeID, "err", err)
		o.mu.Lock()
		m.active = false
		m.rep.State = core.NodeOfflineFailed
		o.mu.Unlock()
		return
	}
	o.mu.Lock()
	m.rep.State = state
	m.active = false
	o.mu.Unlock()
	_ = o.refresh(ctx)
}

// BringNodeOnline clears the node's offline state and puts back the cordon it had before it was
// taken offline (none, when this process did not take it offline). The moves already done stay.
func (o *Orchestrator) BringNodeOnline(ctx context.Context, nodeID string) error {
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	n, err := o.store.System().Node(ctx, nodeID)
	if err != nil {
		return err
	}
	o.mu.Lock()
	m := o.offlineLocked(nodeID)
	busy := m.active || n.OfflineState == core.NodeOfflineMoving
	cordoned := m.cordonKnown && m.cordoned
	o.mu.Unlock()
	if busy {
		return fmt.Errorf("node %s is being taken offline: %w", nodeID, core.ErrConflict)
	}
	if err := o.store.System().SetNodeScheduling(ctx, nodeID, store.NodeScheduling{Worker: n.Worker, Builder: n.Builder, Cordoned: cordoned}); err != nil {
		return fmt.Errorf("restore the node's scheduling: %w", err)
	}
	if err := o.store.System().SetNodeOffline(ctx, nodeID, core.NodeInService, "", nil); err != nil {
		return fmt.Errorf("clear the offline state: %w", err)
	}
	o.mu.Lock()
	delete(o.offlines, nodeID)
	o.mu.Unlock()
	o.Kick()
	_ = o.refresh(ctx)
	return nil
}

// NodeOfflineReport is the report of the node's last take-offline since this panel started.
func (o *Orchestrator) NodeOfflineReport(nodeID string) (OfflineReport, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m := o.offlines[nodeID]
	if m == nil {
		return OfflineReport{}, false
	}
	rep := m.rep
	rep.Items = append([]OfflineItem{}, m.rep.Items...)
	return rep, true
}

// RecoverNodeOffline marks nodes whose take-offline was running when the panel stopped as
// failed. Their moves do not resume; taking the node offline again retries them. Call it once
// at startup.
func (o *Orchestrator) RecoverNodeOffline(ctx context.Context) error {
	nodes, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	for _, n := range nodes {
		if n.OfflineState != core.NodeOfflineMoving {
			continue
		}
		if err := o.store.System().SetNodeOffline(ctx, n.ID, core.NodeOfflineFailed, "interrupted by a panel restart; take it offline again to retry", n.OfflineAt); err != nil {
			return fmt.Errorf("mark node %s failed: %w", n.ID, err)
		}
	}
	return nil
}

func (o *Orchestrator) setOfflineItem(nodeID string, idx int, status, reason string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if m := o.offlines[nodeID]; m != nil && idx < len(m.rep.Items) {
		m.rep.Items[idx].Status = status
		m.rep.Items[idx].Reason = reason
	}
}

// destinationRan reports whether any instance of the destination may have run a container: it
// has one recorded, or it is not a failed row. A row that failed before RunContainer (the node
// fence, the TLS preparation, the port hold, an image pull) never served a client, so the
// source's data is still the only data and the move can roll back to it.
func destinationRan(insts []core.Instance) bool {
	for _, i := range insts {
		if i.ContainerID != "" || i.State != core.InstanceFailed {
			return true
		}
	}
	return false
}

func (o *Orchestrator) offlineLocked(nodeID string) *offlineMove {
	if o.offlines == nil {
		o.offlines = map[string]*offlineMove{}
	}
	m := o.offlines[nodeID]
	if m == nil {
		m = &offlineMove{}
		o.offlines[nodeID] = m
	}
	return m
}

func (o *Orchestrator) volumeMover() VolumeMover {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.volumes
}
