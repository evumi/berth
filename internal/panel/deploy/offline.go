package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
// CopiedBytes is how much of its volumes' archives has reached the destination (no total is
// known before a copy ends).
type OfflineItem struct {
	DrainItem
	Status      string `json:"status"`
	CopiedBytes int64  `json:"copied_bytes,omitempty"`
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
	// resuming: a panel restart interrupted the take-offline and resumeOffline has not taken
	// over its moves yet; their rows are left to it (RecoverServiceMigrations skips them).
	resuming bool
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
	// down: the service is meant to run, and an interrupted move left it stopped on the node
	// (wasStoppedByMove). It is moved like a running one: started on the destination, or
	// again on the node when the move fails.
	down bool
}

var errNodeOffline = errors.New("the node is being taken offline")

// errNoArchDestination: every other eligible worker has another architecture than the image.
var errNoArchDestination = errors.New("no eligible destination worker runs the service's image")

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
	// A retry finds the cordon its earlier attempt set: keep what that attempt recorded, or,
	// lost to a panel restart, leave it unknown (the node comes back uncordoned).
	if n.OfflineState == core.NodeInService {
		m.cordoned, m.cordonKnown = n.Cordoned, true
	}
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
		if svc.Deleting || svc.Paused {
			skip[k] = true // a paused service runs nothing; its volumes move below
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
		if env.Status == core.EnvDeleted || env.Status == core.EnvSleeping || (svc.Sleeping && env.Kind == core.EnvProduction) {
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
			} else {
				ports, err := os.ServicePublicPorts(ctx, svc.ID)
				if err != nil {
					return nil, nil, err
				}
				if dbexternal.HasDirectPorts(ports) && dbexternal.DirectNode(ports) == nodeID {
					env, err := os.Environment(ctx, sc.EnvironmentID)
					if err != nil {
						return nil, nil, err
					}
					if env.Kind == core.EnvProduction {
						jobs[k] = &offlineJob{org: sc.OrgID, env: sc.EnvironmentID, svc: svc, dormant: true}
					}
				}
			}
			continue
		}
		pin, err := os.VolumeNode(ctx, svc.ID, sc.EnvironmentID)
		if err != nil {
			return nil, nil, fmt.Errorf("load volume pin: %w", err)
		}
		multi := false
		if databases.Replicated(svc) {
			members, err := os.DBMembers(ctx, svc.ID, sc.EnvironmentID)
			if err != nil {
				return nil, nil, err
			}
			// With several members each holds its own volume: the service's pin only names
			// where member 0 once bootstrapped, so the members alone say what is on the node.
			if multi = len(members) > 1 || svc.Replicas > 1; multi {
				pin = ""
			}
			if pin == "" {
				for _, m := range members {
					if m.NodeID == nodeID {
						pin = nodeID
						break
					}
				}
			}
		}
		if pin == "" && !multi {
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
	// Nothing of these runs: asleep, or stopped by a move that never finished.
	for _, j := range jobs {
		if !j.dormant {
			continue
		}
		down, err := o.wasStoppedByMove(ctx, o.store.Org(j.org), j.svc.ID, j.env, nodeID)
		if err != nil {
			return nil, nil, err
		}
		j.down, j.dormant = down, !down
	}

	// Also include dormant services with no volume scopes that reserve direct public ports on nodeID.
	if allPub, err := o.store.System().AllServicePublicPorts(ctx); err != nil {
		return nil, nil, fmt.Errorf("load service public ports: %w", err)
	} else {
		for _, p := range allPub {
			if p.Mode != core.PublicPortDirect || p.ListenerNodeID != nodeID {
				continue
			}
			os := o.store.Org(p.OrgID)
			svc, err := os.Service(ctx, p.ServiceID)
			if err != nil {
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				return nil, nil, fmt.Errorf("load public port service: %w", err)
			}
			if svc.Deleting {
				continue
			}
			envs, err := os.Environments(ctx, svc.ProjectID)
			if err != nil {
				return nil, nil, err
			}
			for _, e := range envs {
				if e.Kind != core.EnvProduction {
					continue
				}
				k := key{p.OrgID, svc.ID, e.ID}
				if jobs[k] == nil {
					jobs[k] = &offlineJob{org: p.OrgID, env: e.ID, svc: svc, dormant: true}
				}
			}
		}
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

// offlineFailureReason is offlineTargetReason plus what the operator can do about a region
// constraint: regions are hard, so the way out is a worker in them or wider regions.
func offlineFailureReason(svc *core.Service, err error) string {
	reason := offlineTargetReason(svc, err)
	if len(svc.DeploymentRegions) == 0 || !strings.Contains(reason, "deployment regions") {
		return reason
	}
	return reason + "; add an online worker in those regions or widen the service's deployment regions, then take the node offline again"
}

// rebuildable says whether a service whose live image exists only on one node can be built
// again on another worker at the same commit: the queued move redeploy carries no image
// (keepImage), so run.go rebuilds from the source at the live commit while the old instances
// keep serving. A service with volumes keeps the failure: its data move is the bounded outage
// and rebuilding on top of it would mix two risks.
func rebuildable(svc *core.Service, live *core.Deployment) bool {
	return len(svc.Volumes) == 0 && (svc.Source.Type == core.SourceGit || svc.Source.Type == core.SourceWorker) && live.CommitSHA != ""
}

// offlineBlocker is why a service cannot move at all ("" when it can). Without a registry an
// image built on the node exists only there, and a replicated database moves member by member.
func (o *Orchestrator) offlineBlocker(ctx context.Context, j *offlineJob) (string, error) {
	if j.svc.Platform == core.PlatformStorage {
		return "managed object storage requires its replication migration workflow; move it explicitly", nil
	}
	if reason, err := o.shareBlocker(ctx, j.org, j.svc); err != nil || reason != "" {
		return reason, err
	}
	if databases.Replicated(j.svc) {
		members, err := o.store.Org(j.org).DBMembers(ctx, j.svc.ID, j.env)
		if err != nil {
			return "", err
		}
		if (j.svc.Replicas > 1 || len(members) > 1) && !databases.RegionMovable(j.svc) {
			return "a " + j.svc.Source.DatabaseKind + " database cannot move its members by replication, so its members on this node stay: remove them (lower its replicas) or move its data explicitly, then take the node offline again", nil
		}
		// A running single member of any ordinal moves by replication (its volume is not copied);
		// otherwise only member 0 has the volume the copy moves.
		if len(members) == 1 && (members[0].PromotionPending || members[0].Ordinal != 0 && !runsInPlan(j, members[0])) {
			return "the database needs member reconciliation before its data can move", nil
		}
	}
	live, err := o.store.Org(j.org).LiveDeployment(ctx, j.svc.ID, j.env)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return "", fmt.Errorf("load the live deployment of %s: %w", j.svc.ID, err)
	}
	if err == nil && live != nil && strings.HasPrefix(live.Image, o.cfg.LocalImagePrefix) && !rebuildable(j.svc, live) {
		return "its image exists only on this node (built without a registry) and cannot be rebuilt: it has no Git or Worker source at a known commit; deploy it from source or configure a registry first", nil
	}
	return "", nil
}

// runsInPlan: the plan saw member m's container healthy on its node.
func runsInPlan(j *offlineJob, m core.DBMember) bool {
	return slices.ContainsFunc(j.insts, func(i core.Instance) bool {
		return i.Member == m.Ordinal && i.NodeID == m.NodeID && i.State == core.InstanceHealthy
	})
}

// runOffline moves the services in the background and then records the node's state. A panel
// stop leaves the state as it is; RecoverNodeOffline continues the take-offline on the next start.
func (o *Orchestrator) runOffline(ctx context.Context, nodeID string, jobs []*offlineJob) {
	defer o.bg.Done()
	o.offlineJobs(ctx, nodeID, jobs)
}

func (o *Orchestrator) offlineJobs(ctx context.Context, nodeID string, jobs []*offlineJob) {
	for _, j := range jobs {
		if ctx.Err() != nil {
			return
		}
		if j.blocked {
			// It cannot move at all; when an interrupted move had stopped it, it runs here again.
			if j.down {
				_ = o.restoreOnSource(ctx, nodeID, j, o.offlineMoveSpec(ctx, nodeID, j).rollback)
			}
			continue
		}
		// Its own migration already has the service stopped and its volumes in a copy.
		if busy, err := o.migrating(ctx, j.org, j.svc.ID, j.env); err != nil || busy {
			o.setOfflineItem(nodeID, j.idx, OfflineFailed, "the service is being migrated to another node; take the node offline again when that has finished")
			continue
		}
		o.moveStateful(ctx, nodeID, j, o.offlineMoveSpec(ctx, nodeID, j))
	}
	if ctx.Err() != nil {
		return
	}
	o.finishOffline(ctx, nodeID)
}

// moveSpec is what differs between the callers of moveStateful: taking a whole node offline,
// and migrating one service to a chosen node (service_migrate.go).
type moveSpec struct {
	// cause cancels the service's running deployments.
	cause error
	// report gets the outcome once: OfflineMoved or OfflineFailed with why.
	report func(status, reason string)
	// target picks the destination node for the service in the environment.
	target func(ctx context.Context, svc *core.Service, envID string) (string, error)
	// volumesOnly refuses a service without data on the node instead of redeploying it: only a
	// cordoned source makes such a redeploy land elsewhere.
	volumesOnly bool
	// phase records a step before it starts (core.Migration*), with the volumes it concerns.
	phase func(ctx context.Context, phase string, volumes []string) error
	// progress gets the bytes copied to the destination so far, over all volumes of the move.
	// It is called from moveStateful's goroutine.
	progress func(ctx context.Context, copiedBytes int64)
	// commit runs in the transaction that pins the volumes to the target and queues its deployment.
	commit func(ctx context.Context, tx store.Store, target string) error
	// rollback runs in the transaction that gives the service back to the source; committed
	// says whether commit's transaction was applied.
	rollback func(ctx context.Context, tx store.Store, target string, committed bool) error
}

// offlineMoveSpec records the move of a service's data in a service_migrations row, as a
// migration does: the row says how far the move was when the panel stopped (the step, the
// destination, what a copy left there), and a later move to a node finds the copies to clear.
// The source volumes of a done move are kept (no SourceCleanupAt): the node is going away.
func (o *Orchestrator) offlineMoveSpec(ctx context.Context, nodeID string, j *offlineJob) moveSpec {
	os := o.store.Org(j.org)
	var row *core.ServiceMigration // created with the first recorded step
	var target string
	return moveSpec{
		cause: errNodeOffline,
		report: func(status, reason string) {
			o.setOfflineItem(nodeID, j.idx, status, reason)
			if row == nil {
				return
			}
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
			defer cancel()
			row.State, row.Reason, row.FinishedAt = core.MigrationFailed, reason, o.cfg.Now()
			if status == OfflineMoved {
				row.State = core.MigrationDone
			}
			// The pin says where the data is, whatever step failed afterwards. A move without
			// volumes (a database's external port only) has none: it switched when it is done.
			if len(row.Volumes) == 0 {
				if status == OfflineMoved {
					row.Phase = core.MigrationSwitched
				}
			} else if pin, err := os.VolumeNode(fctx, j.svc.ID, j.env); err == nil && pin == row.ToNodeID {
				row.Phase = core.MigrationSwitched
			}
			if err := os.UpdateServiceMigration(fctx, row); err != nil {
				o.log.Error("take node offline: record a move's outcome", "migration", row.ID, "state", row.State, "err", err)
			}
		},
		target: func(ctx context.Context, svc *core.Service, envID string) (string, error) {
			var err error
			target, err = o.offlineTarget(ctx, svc, envID)
			return target, err
		},
		phase: func(ctx context.Context, phase string, volumes []string) error {
			if row != nil {
				row.Phase, row.Volumes = phase, volumes
				return os.UpdateServiceMigration(ctx, row)
			}
			m := &core.ServiceMigration{ID: newID("mig_"), OrgID: j.org, ServiceID: j.svc.ID, EnvironmentID: j.env, FromNodeID: nodeID, ToNodeID: target,
				State: core.MigrationMoving, Phase: phase, Volumes: volumes, Dormant: j.dormant, CreatedAt: o.cfg.Now()}
			if err := os.CreateServiceMigration(ctx, m); err != nil {
				return err
			}
			row = m
			return nil
		},
		progress: func(_ context.Context, n int64) {
			if row != nil {
				row.CopiedBytes = n // written with the next step or the outcome
			}
			o.mu.Lock()
			defer o.mu.Unlock()
			if m := o.offlines[nodeID]; m != nil && j.idx < len(m.rep.Items) {
				m.rep.Items[j.idx].CopiedBytes = n
			}
		},
		commit: func(ctx context.Context, tx store.Store, _ string) error {
			if row == nil {
				return nil
			}
			switched := *row
			switched.Phase = core.MigrationSwitched
			return tx.Org(j.org).UpdateServiceMigration(ctx, &switched)
		},
		// Recovery needs the failed state and source pins before it can dispatch.
		rollback: func(ctx context.Context, tx store.Store, _ string, _ bool) error {
			return tx.System().SetNodeOffline(ctx, nodeID, core.NodeOfflineFailed, "a workload could not move; source recovery requested", nil)
		},
	}
}

// wasStoppedByMove reports whether the service runs nothing on the node because a move that
// never finished stopped it: its newest move in the environment left the node, failed before
// the switch, had found the service running, and no deployment went live since. Such a
// service is not asleep. A sleeping or removed environment is.
func (o *Orchestrator) wasStoppedByMove(ctx context.Context, os store.OrgStore, serviceID, envID, nodeID string) (bool, error) {
	rows, err := os.ServiceMigrations(ctx, serviceID, 100)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(rows, func(m core.ServiceMigration) bool { return m.EnvironmentID == envID })
	if i < 0 {
		return false, nil
	}
	last := rows[i]
	if last.State != core.MigrationFailed || last.FromNodeID != nodeID || last.Dormant || (last.Phase != core.MigrationStopping && last.Phase != core.MigrationCopying) {
		return false, nil
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if env.Status == core.EnvSleeping || env.Status.RemovesData() {
		return false, nil
	}
	if svc, err := os.Service(ctx, serviceID); err == nil && (svc.Paused || (svc.Sleeping && env.Kind == core.EnvProduction)) {
		return false, nil // stopped by its pause or Scale-to-Zero sleep, whatever the move did
	}
	live, err := os.LiveDeployment(ctx, serviceID, envID)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A deployment that went live after the move brought the service back; what stopped it
	// since is not the move.
	return live != nil && !live.CreatedAt.After(last.CreatedAt), nil
}

// moveStateful moves a service whose data is on the node. Its external access and volumes go to
// a target node and it starts there. Until the volumes are pinned to the target, a failure leaves
// the data on the node, and when its instances were already stopped it is started again there.
func (o *Orchestrator) moveStateful(ctx context.Context, nodeID string, j *offlineJob, spec moveSpec) {
	// ctx ends only when the panel stops. Whatever fails then is the stop, not the move: it is
	// neither reported nor rolled back, and the next start continues from what the store says
	// (RecoverNodeOffline, RecoverServiceMigrations), as after a crash at the same point.
	release := func() {}
	// early: nothing was stopped or copied by this move yet. A failure then leaves a service
	// an interrupted move had stopped (j.down) exactly as it was, stopped with its data on the
	// node, so it is deployed there again; later failures go through rollback, which does it.
	early := true
	fail := func(reason string) {
		if ctx.Err() != nil {
			return
		}
		if early && j.down {
			release()
			if err := o.restoreOnSource(ctx, nodeID, j, spec.rollback); err != nil {
				reason += "; the service could not be queued to start again on this node"
			}
		}
		spec.report(OfflineFailed, reason)
	}
	mover := o.volumeMover()
	if !o.connected(nodeID) {
		fail("the node is unreachable, so its writers cannot be stopped")
		return
	}
	os := o.store.Org(j.org)
	var (
		once        sync.Once
		releaseHold func()
	)
	hold := func() {
		once = sync.Once{}
		releaseHold = o.stopRuns(ctx, j.svc.ID+"|"+j.env, spec.cause)
	}
	hold()
	release = func() { once.Do(releaseHold) }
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
	if databases.RegionMovable(j.svc) {
		if members, err := os.DBMembers(ctx, j.svc.ID, j.env); err == nil {
			if j.svc.Replicas > 1 || len(members) > 1 {
				o.moveClusterOffline(ctx, nodeID, j, spec, release, fail, nil)
				return
			}
			// One running copy moves by replication too, so it is not down while its volume is
			// copied. When that cannot run, its volume is copied as before, and the item says why.
			single, why, err := o.replicatesSingleCopy(ctx, os, j, nodeID, members)
			if err != nil {
				fail("could not load the database's instances")
				return
			}
			if single != nil {
				if why = o.moveClusterOffline(ctx, nodeID, j, spec, release, fail, single); why == "" {
					return
				}
				hold() // the redeploy is over and nothing of the database moved
				j.dep = ""
			}
			if why != "" {
				report := spec.report
				spec.report = func(status, reason string) {
					switch {
					case status != OfflineMoved:
						reason += " (it could not be moved by replication either: " + why + ")"
					case reason == "":
						reason = "moved by copying its volume; a move by replication was not possible: " + why
					}
					report(status, reason)
				}
			}
		}
	}
	if len(j.svc.Volumes) > 0 && mover == nil {
		fail("volume transfer is not configured")
		return
	}
	target, err := spec.target(ctx, j.svc, j.env)
	if err != nil {
		fail(offlineFailureReason(j.svc, err))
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
		// Only member 0's volume is the one copied below.
		if len(prevMembers) == 1 && prevMembers[0].Ordinal != 0 {
			fail("the database needs member reconciliation before its data can move")
			return
		}
	}
	var prevExt *store.ExternalAccess
	var prevPubPorts []core.ServicePublicPort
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
	} else if env.Kind == core.EnvProduction {
		ports, err := os.ServicePublicPorts(ctx, j.svc.ID)
		if err != nil {
			fail("could not load public ports")
			return
		}
		if dbexternal.HasDirectPorts(ports) && dbexternal.DirectNode(ports) == nodeID {
			prevPubPorts = ports
		}
	}
	if len(j.svc.Volumes) == 0 && prevExt == nil && len(prevPubPorts) == 0 && spec.volumesOnly {
		fail("the service no longer has data on the node; nothing was moved")
		return
	}
	if len(j.svc.Volumes) == 0 && prevExt == nil && len(prevPubPorts) == 0 {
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
		stopHold := o.stopRuns(ctx, j.svc.ID+"|"+j.env, spec.cause)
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
		spec.report(OfflineMoved, "")
		return
	}
	// A service an interrupted move left stopped is restored like one this move stopped.
	stopped := j.down
	placementCommitted := false
	var copied []string
	early = false
	rollback := func(reason string) {
		if ctx.Err() != nil {
			return
		}
		// Do not restart a source writer until every target writer is confirmed stopped.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RunTimeout)
		defer cancel()
		if j.dep != "" {
			stopTarget := o.stopRuns(rctx, j.svc.ID+"|"+j.env, spec.cause)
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
				if len(prevPubPorts) > 0 {
					if err := o.moveOfflinePublicPorts(rctx, tx, j.org, j.svc.ID, target, nodeID); err != nil {
						return err
					}
				}
			}
			if spec.rollback != nil {
				if err := spec.rollback(rctx, tx, target, placementCommitted); err != nil {
					return err
				}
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
		if placementCommitted && len(prevPubPorts) > 0 {
			o.notifyPublicPortsDNS()
		}
		release()
		o.Kick()
		fail(reason)
	}
	gen, err := os.VolumeGeneration(ctx, j.svc.ID, j.env)
	if err != nil {
		rollback("could not load the service's volume generation; source data retained")
		return
	}
	names := make([]string, 0, len(j.svc.Volumes))
	for _, v := range j.svc.OwnVolumes() { // a shared volume is its owner's (and blocks the move)
		names = append(names, DockerVolumeNameGen(j.org, j.svc.ID, j.env, v.Name, gen))
	}
	step := func(phase string) bool {
		if spec.phase == nil {
			return true
		}
		if err := spec.phase(ctx, phase, names); err != nil {
			rollback("could not record the move's progress; source data retained")
			return false
		}
		return true
	}
	if !step(core.MigrationStopping) {
		return
	}
	if err := o.stopOffline(ctx, os, j, nodeID, &stopped); err != nil {
		rollback("source writers could not all be stopped; no data copied")
		return
	}
	if !step(core.MigrationCopying) {
		return
	}
	// A copy an earlier migration kept on the destination has the volumes' names, and an
	// import refuses a volume that exists.
	if err := o.clearKeptCopies(ctx, os, j.svc.ID, j.env, target, names, ""); err != nil {
		rollback("an earlier copy of the volumes on the destination could not be removed; source data retained")
		return
	}
	var copiedBytes int64
	for _, name := range names {
		var volumeBytes int64
		// The mover calls this from MoveVolume's own goroutine, so nothing here is shared.
		cctx := core.WithVolumeProgress(ctx, func(n int64) {
			volumeBytes = n
			if spec.progress != nil {
				spec.progress(ctx, copiedBytes+n)
			}
		})
		if err := mover.MoveVolume(cctx, nodeID, target, name); err != nil {
			o.log.Warn("move a volume", "service", j.svc.ID, "volume", name, "from", nodeID, "to", target, "copied_bytes", copiedBytes+volumeBytes, "err", err)
			if errors.Is(err, core.ErrVolumeStalled) {
				rollback("volume transfer stalled: no data moved for too long; source data retained")
			} else {
				rollback("volume transfer failed; source data retained")
			}
			return
		}
		copiedBytes += volumeBytes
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
		if len(prevPubPorts) > 0 {
			if err := o.moveOfflinePublicPorts(ctx, tx, j.org, j.svc.ID, nodeID, target); err != nil {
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
		if spec.commit != nil {
			if err := spec.commit(ctx, tx, target); err != nil {
				return err
			}
		}
		if !j.dormant {
			id, err := o.queueOfflineStored(ctx, os, j, "after moving its data to another node")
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
	if len(prevPubPorts) > 0 {
		o.notifyPublicPortsDNS()
	}
	if j.dormant {
		spec.report(OfflineMoved, "data moved; environment remains asleep")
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
	spec.report(OfflineMoved, "")
}

// restoreOnSource queues a deployment of a service that runs nothing although it should
// (offlineJob.down), on the node its data is still on. markFailed is the move's rollback hook:
// for a take-offline it sets the node failed in the same transaction, which is what lets a
// service with its volumes there start on it. Nothing is queued when the data is elsewhere,
// the service is going away, or a deployment is already waiting.
func (o *Orchestrator) restoreOnSource(ctx context.Context, nodeID string, j *offlineJob, markFailed func(context.Context, store.Store, string, bool) error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
	defer cancel()
	err := o.store.Tx(rctx, func(tx store.Store) error {
		os := tx.Org(j.org)
		svc, err := os.Service(rctx, j.svc.ID)
		if errors.Is(err, core.ErrNotFound) || (err == nil && (svc.Deleting || svc.Paused)) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(svc.Volumes) > 0 {
			if pin, err := os.VolumeNode(rctx, svc.ID, j.env); err != nil || (pin != "" && pin != nodeID) {
				return err
			}
		}
		ds, err := os.Deployments(rctx, svc.ID, j.env, 50)
		if err != nil {
			return err
		}
		if markFailed != nil {
			if err := markFailed(rctx, tx, "", false); err != nil {
				return err
			}
		}
		if slices.ContainsFunc(ds, func(d core.Deployment) bool { return d.Status == core.DeployQueued && d.InProgress() }) {
			return nil
		}
		_, err = o.queueOfflineStored(rctx, os, &offlineJob{org: j.org, env: j.env, svc: svc}, "to start the service again on its node: an interrupted move had stopped it, and it could not be moved")
		return err
	})
	if err != nil {
		o.log.Error("restore a stopped service on its node", "service", j.svc.ID, "node", nodeID, "err", err)
		return err
	}
	o.Kick()
	return nil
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

func (o *Orchestrator) moveOfflinePublicPorts(ctx context.Context, tx store.Store, orgID, svcID, from, to string) error {
	ports, err := tx.Org(orgID).ServicePublicPorts(ctx, svcID)
	if errors.Is(err, core.ErrNotFound) || len(ports) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if !dbexternal.HasDirectPorts(ports) {
		return nil
	}
	if dbexternal.DirectNode(ports) != from {
		return fmt.Errorf("public port placement changed during node migration: %w", core.ErrConflict)
	}
	node, err := tx.System().Node(ctx, to)
	if err != nil {
		return err
	}
	for _, p := range ports {
		if p.Mode != core.PublicPortDirect {
			continue
		}
		if len(p.AllowCIDRs) > 0 && !node.ExternalAllowlist {
			return fmt.Errorf("destination node does not enforce public port allowlists: %w", core.ErrConflict)
		}
		if p.Protocol == core.PublicPortUDP && o.pubPortHooks.SupportsPublicUDP != nil && !o.pubPortHooks.SupportsPublicUDP(node.ID) {
			return fmt.Errorf("destination node does not support UDP public ports: %w", core.ErrConflict)
		}
	}
	settings, err := dbexternal.LoadPublicPortSettings(ctx, tx.System())
	if err != nil {
		return err
	}
	custom, _, err := dbexternal.ParseCustomPortRanges(settings.AllowedCustomPorts, o.cfg.ExternalPolicy)
	if err != nil {
		return err
	}
	moved := make([]core.ServicePublicPort, len(ports))
	copy(moved, ports)
	for i := range moved {
		if moved[i].Mode == core.PublicPortDirect {
			moved[i].ListenerNodeID = to
		}
	}
	_, err = dbexternal.AssignServicePublicPorts(ctx, tx, orgID, svcID, moved, o.cfg.ExternalPolicy, custom)
	return err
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
	want := max(j.svc.Replicas, 1)
	if env, err := o.store.Org(j.org).Environment(ctx, j.env); err == nil {
		want = j.svc.ReplicasIn(env.Kind)
	}
	if healthy < want {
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
	// The rolling replace that just went live retires the old instances on its own; one that
	// it stopped between our read and our update has nothing left to stop.
	gone := func(i core.Instance) bool {
		cur, err := os.ServiceInstances(ctx, j.svc.ID, j.env)
		if err != nil {
			return false
		}
		for _, c := range cur {
			if c.ID == i.ID {
				return c.State == core.InstanceStopped || c.State == core.InstanceFailed
			}
		}
		return true
	}
	retired := map[string]bool{}
	for _, i := range stop {
		if err := os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0); err != nil {
			if errors.Is(err, core.ErrConflict) && gone(i) {
				retired[i.ID], confirmed[i.ID] = true, true
				continue
			}
			return fmt.Errorf("take instance %s out of the routes: %w", i.ID, err)
		}
		o.unkeep(i.ID)
	}
	if err := o.refresh(ctx); err != nil {
		return fmt.Errorf("source route withdrawal was not confirmed: %w", err)
	}
	for _, i := range stop {
		if retired[i.ID] {
			continue
		}
		cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: i.ContainerID, GraceSeconds: int32(grace)}}}
		if i.ContainerID == "" {
			cmd = &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{InstanceId: i.ID}}}
		}
		if _, err := o.call(ctx, i.NodeID, cmd); err != nil {
			return fmt.Errorf("source stop was not acknowledged: %w", err)
		}
		confirmed[i.ID] = true
		*stopped = true
		if err := os.UpdateInstanceRouting(ctx, i.ID, core.InstanceDraining, core.InstanceStopped, 0); err != nil && !(errors.Is(err, core.ErrConflict) && gone(i)) {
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

func (o *Orchestrator) offlineTarget(ctx context.Context, svc *core.Service, envID string) (string, error) {
	all, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return "", err
	}
	arch, err := o.movedImageArch(ctx, svc, envID)
	if err != nil {
		return "", err
	}
	var allowed []string
	wrongArch := false
	for _, n := range all {
		// What moves is bound to a node by its data or its port: never to an ephemeral one.
		if n.Worker && !n.Cordoned && !n.Ephemeral && n.Status == core.NodeOnline && n.OfflineState == core.NodeInService && o.connected(n.ID) {
			// The move reuses the live image; a node of another architecture cannot start it.
			if core.ArchMismatch(arch, n.Arch) {
				wrongArch = true
				continue
			}
			allowed = append(allowed, n.ID)
		}
	}
	if len(allowed) == 0 {
		if wrongArch {
			return "", fmt.Errorf("%w: its image is built for %s", errNoArchDestination, arch)
		}
		return "", errors.New("no eligible destination worker")
	}
	// The destination is where the service runs next: inside its deployment regions.
	if allowed = regionDestinations(all, allowed, svc.DeploymentRegions); len(allowed) == 0 {
		return "", errNoRegionDestination
	}
	// If this production service has direct public ports, keep only destinations where all
	// direct ports are free and required allowlist/UDP capabilities are available.
	if svc.Source.Type != core.SourceDatabase {
		if env, err := o.store.Org(svc.OrgID).Environment(ctx, envID); err == nil && env.Kind == core.EnvProduction {
			ports, err := o.store.Org(svc.OrgID).ServicePublicPorts(ctx, svc.ID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return "", err
			}
			if dbexternal.HasDirectPorts(ports) {
				byID := make(map[string]core.Node, len(all))
				for _, n := range all {
					byID[n.ID] = n
				}
				var filtered []string
				for _, nid := range allowed {
					ok, _, err := o.publicPortNodeCanHost(ctx, byID[nid], svc.ID, ports)
					if err != nil {
						return "", err
					}
					if ok {
						filtered = append(filtered, nid)
					}
				}
				if len(filtered) == 0 {
					return "", errors.New("no eligible destination worker has the service's direct public port(s) available")
				}
				allowed = filtered
			}
		}
	}
	ctx = scheduler.WithRegions(ctx, svc.DeploymentRegions)
	// Its data pins every replica to the destination, so the node must take all of them.
	node, err := o.roomFor(ctx, svc, allowed)
	if err != nil {
		return "", fmt.Errorf("no other node can take the service's %d replica(s): %w", max(svc.Replicas, 1), err)
	}
	return node.ID, nil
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

// RecoverNodeOffline continues the take-offlines that were running when the panel stopped,
// in the background (resumeOffline). The node stays `moving` meanwhile, so nothing else
// starts on it. Calling it again for a node that is being continued does nothing.
func (o *Orchestrator) RecoverNodeOffline(ctx context.Context) error {
	nodes, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	for _, n := range nodes {
		if n.OfflineState != core.NodeOfflineMoving {
			continue
		}
		o.mu.Lock()
		m := o.offlineLocked(n.ID)
		if m.active {
			o.mu.Unlock()
			continue
		}
		m.active, m.resuming, m.at = true, true, o.cfg.Now()
		if n.OfflineAt != nil {
			m.at = *n.OfflineAt
		}
		m.rep = OfflineReport{NodeID: n.ID, State: core.NodeOfflineMoving, Items: []OfflineItem{}}
		base := o.runCtx
		o.mu.Unlock()
		if base == nil {
			base = ctx
		}
		o.bg.Add(1)
		go o.resumeOffline(base, n.ID)
	}
	return nil
}

// resuming reports whether the node's interrupted take-offline is waiting to be continued.
func (o *Orchestrator) resuming(nodeID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	m := o.offlines[nodeID]
	return m != nil && m.active && m.resuming
}

// resumeOffline continues a take-offline a panel restart interrupted. It plans again from the
// store, which makes it safe to repeat: a service whose data has switched is no longer on the
// node and is not moved twice (its queued deployment starts it on the destination), one still
// on the node is moved from the beginning (what an interrupted copy left on a destination is
// removed before the next import, clearKeptCopies), and one the interrupted move had stopped
// is started on its destination (wasStoppedByMove). The agents reconnect after a restart, so
// it first waits for the node and for a destination; when they do not come back within
// OfflineResumeWait the node becomes `failed`, with the stopped services started again on it.
func (o *Orchestrator) resumeOffline(ctx context.Context, nodeID string) {
	defer o.bg.Done()
	select {
	case <-o.loaded:
	case <-ctx.Done():
		return
	}
	deadline := time.Now().Add(o.cfg.OfflineResumeWait)
	for {
		n, err := o.store.System().Node(ctx, nodeID)
		if ctx.Err() != nil {
			return // still `moving`: the next start continues
		}
		if errors.Is(err, core.ErrNotFound) || (err == nil && n.OfflineState != core.NodeOfflineMoving) {
			o.mu.Lock()
			delete(o.offlines, nodeID)
			o.mu.Unlock()
			return
		}
		// The destinations the interrupted moves had chosen should be back too: with only
		// some worker reconnected the plan would pick, or fail to find, another one.
		ready := err == nil && o.connected(nodeID) && o.checkOfflineTarget(ctx, n) == nil
		if ready && o.destinationsBack(ctx, nodeID) {
			break
		}
		if time.Now().After(deadline) {
			if ready {
				break // those destinations stay away: continue with the workers there are
			}
			o.abandonOffline(ctx, nodeID, nil, fmt.Sprintf("interrupted by a panel restart, and the node or a destination worker did not reconnect within %s; take it offline again to retry", o.cfg.OfflineResumeWait))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(o.cfg.PollInterval):
		}
	}
	// As TakeNodeOffline: plan under the lock a migration and the source sweep also take.
	o.nodeOps.Lock()
	jobs, items, taken, err := o.takeOverOffline(ctx, nodeID)
	o.nodeOps.Unlock()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		o.log.Error("continue an interrupted take-offline", "node", nodeID, "err", err)
		o.abandonOffline(ctx, nodeID, taken, "interrupted by a panel restart, and the moves could not be planned again; take it offline again to retry")
		return
	}
	o.mu.Lock()
	m := o.offlineLocked(nodeID)
	m.rep.Items, m.resuming = items, false
	o.mu.Unlock()
	o.log.Info("continuing an interrupted take-offline", "node", nodeID, "services", len(jobs))
	o.offlineJobs(ctx, nodeID, jobs)
}

// destinationsBack reports whether the destinations of the node's interrupted moves are
// connected (one that no longer exists or left service is not waited for).
func (o *Orchestrator) destinationsBack(ctx context.Context, nodeID string) bool {
	pending, err := o.store.System().PendingServiceMigrations(ctx)
	if err != nil {
		return false
	}
	for _, m := range pending {
		if m.State != core.MigrationMoving || m.FromNodeID != nodeID || o.connected(m.ToNodeID) {
			continue
		}
		if n, err := o.store.System().Node(ctx, m.ToNodeID); err == nil && n.Worker && !n.Cordoned && n.OfflineState == core.NodeInService {
			return false
		}
	}
	return true
}

// takeOverOffline closes the rows of the node's interrupted moves and plans the take-offline
// again. A row whose data has switched is settled as after any restart; one still on the node
// is closed without starting the service there: the plan moves it (and starts it on its
// destination when the interrupted move had stopped it). taken are the rows closed that way,
// also when a later step fails: their services are then still stopped, and abandonOffline
// starts them on the node again.
func (o *Orchestrator) takeOverOffline(ctx context.Context, nodeID string) (jobs []*offlineJob, items []OfflineItem, taken []core.ServiceMigration, err error) {
	pending, err := o.store.System().PendingServiceMigrations(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list service migrations: %w", err)
	}
	for _, m := range pending {
		if m.State != core.MigrationMoving || m.FromNodeID != nodeID {
			continue
		}
		if err := o.settleInterrupted(ctx, m, false); err != nil {
			return nil, nil, taken, err
		}
		taken = append(taken, m)
	}
	jobs, items, err = o.planOffline(ctx, nodeID)
	return jobs, items, taken, err
}

// abandonOffline gives up continuing: the node becomes `failed` (taking it offline again
// retries), and the services its interrupted moves had stopped start again on it, which the
// failed state allows for a service whose volumes are there. taken are rows takeOverOffline
// had already closed without starting their service.
func (o *Orchestrator) abandonOffline(ctx context.Context, nodeID string, taken []core.ServiceMigration, msg string) {
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	o.mu.Lock()
	m := o.offlineLocked(nodeID)
	at := m.at
	o.mu.Unlock()
	if err := o.store.System().SetNodeOffline(ctx, nodeID, core.NodeOfflineFailed, msg, &at); err != nil {
		// Still `moving` in the store: the next start tries again.
		o.log.Error("take node offline: record the interrupted state", "node", nodeID, "err", err)
		return
	}
	o.mu.Lock()
	m.active, m.resuming = false, false
	m.rep.State = core.NodeOfflineFailed
	o.mu.Unlock()
	for _, p := range taken {
		os := o.store.Org(p.OrgID)
		down, err := o.wasStoppedByMove(ctx, os, p.ServiceID, p.EnvironmentID, nodeID)
		if err != nil || !down {
			continue
		}
		svc, err := os.Service(ctx, p.ServiceID)
		if err != nil {
			continue
		}
		_ = o.restoreOnSource(ctx, nodeID, &offlineJob{org: p.OrgID, env: p.EnvironmentID, svc: svc}, nil)
	}
	pending, err := o.store.System().PendingServiceMigrations(ctx)
	if err != nil {
		o.log.Error("take node offline: list the interrupted moves", "node", nodeID, "err", err)
		return
	}
	for _, p := range pending {
		if p.State != core.MigrationMoving || p.FromNodeID != nodeID {
			continue
		}
		if err := o.settleInterrupted(ctx, p, true); err != nil {
			o.log.Error("take node offline: settle an interrupted move", "migration", p.ID, "err", err)
		}
	}
	o.Kick()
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

// singleCopy is a database that runs as one copy on the node, taken before a move by replication
// so that a failed one can be told apart from one that changed something.
type singleCopy struct {
	members []core.DBMember // the sole member
	copy    core.Instance   // its running container
}

// replicatesSingleCopy says whether a database that is one member moves off the node being taken
// offline by replication: a second member starts on another node and copies it, the primary is
// switched over, and the old member is removed. Nil when it does not apply: the database is
// not an engine that replicates, is not a single copy on the node, does not run (replication
// has nothing to copy from, so its volume is copied), or the node is not being taken offline
// (a service migration copies the volume to the node it was asked for). why says what forces
// the volume copy for a database that otherwise would replicate.
func (o *Orchestrator) replicatesSingleCopy(ctx context.Context, os store.OrgStore, j *offlineJob, nodeID string, members []core.DBMember) (single *singleCopy, why string, err error) {
	if !databases.RegionMovable(j.svc) || j.svc.Replicas > 1 || len(members) > 1 {
		return nil, "", nil
	}
	n, err := o.store.System().Node(ctx, nodeID)
	if err != nil {
		return nil, "", err
	}
	if !evacuating(*n) {
		return nil, "", nil
	}
	insts, err := os.ServiceInstances(ctx, j.svc.ID, j.env)
	if err != nil {
		return nil, "", err
	}
	var copies []core.Instance
	for _, i := range insts {
		if i.Member != databases.ProxyMember && liveInstance(i.State) {
			copies = append(copies, i)
		}
	}
	if len(copies) != 1 || copies[0].NodeID != nodeID || copies[0].State != core.InstanceHealthy {
		return nil, "", nil
	}
	if len(members) == 0 {
		// Replication starts from a member, and a container that never ran as one becomes member 0
		// by a restart in place, which a node being taken offline refuses (checkStartNode).
		return nil, "it still runs as a plain single container: it needs one deployment to become member 0 before it can be moved by replication", nil
	}
	if m := members[0]; m.NodeID != nodeID || m.Role != core.DBPrimary || m.PromotionPending || copies[0].Member != m.Ordinal {
		return nil, "", nil
	}
	env, err := os.Environment(ctx, j.env)
	if err != nil {
		return nil, "", err
	}
	if j.svc.Source.Type == core.SourceDatabase && env.Kind == core.EnvProduction {
		a, err := os.ExternalAccess(ctx, j.svc.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, "", err
		}
		// The port is reserved on this node and a replication move does not move the reservation
		// (a member placed anywhere would leave external clients on the node going away).
		if err == nil && a.Enabled && a.NodeID == nodeID {
			return nil, "its external-access port is reserved on this node, which only a volume copy moves", nil
		}
	}
	return &singleCopy{members: members, copy: copies[0]}, "", nil
}

// singleCopyUnchanged reports whether a failed redeploy left the single copy as it was: the same members
// and the one container still running (it fails before changing anything when no member fits,
// the primary cannot be reached from other nodes, ...). Then the volume can still be copied.
func (o *Orchestrator) singleCopyUnchanged(ctx context.Context, os store.OrgStore, j *offlineJob, single *singleCopy) bool {
	now, err := os.DBMembers(ctx, j.svc.ID, j.env)
	if err != nil || len(now) != len(single.members) {
		return false
	}
	for i, m := range now {
		if b := single.members[i]; m.Ordinal != b.Ordinal || m.NodeID != b.NodeID || m.Role != b.Role {
			return false
		}
	}
	insts, err := os.ServiceInstances(ctx, j.svc.ID, j.env)
	if err != nil {
		return false
	}
	running := false
	for _, i := range insts {
		if i.Member == databases.ProxyMember || !liveInstance(i.State) {
			continue
		}
		if i.ID != single.copy.ID || i.State != core.InstanceHealthy {
			return false
		}
		running = true
	}
	return running
}

// followVolumePin records the node of the only member as the node of the service's volumes,
// which the pin named while member 0 ran on the node the database has left.
func (o *Orchestrator) followVolumePin(ctx context.Context, os store.OrgStore, j *offlineJob, members []core.DBMember) error {
	if len(j.svc.Volumes) == 0 || len(members) != 1 {
		return nil
	}
	return os.SetVolumeNode(ctx, j.svc.ID, j.env, members[0].NodeID)
}

// moveClusterOffline evacuates a replicated database's members and proxies from the node: a
// redeploy treats the node as outside (cluster_regions.go evacuating), adds members elsewhere
// that copy the primary, switches the primary over when it is on the node, and removes the
// members there. Clients reconnect through the other proxies; no data is copied off the node.
// A single copy (single != nil: replicatesSingleCopy) is moved the same way, ending with one
// member on another node; when the redeploy fails before it changed anything, the reason is
// returned for the caller to copy the volume instead. Every other outcome is reported here.
func (o *Orchestrator) moveClusterOffline(ctx context.Context, nodeID string, j *offlineJob, spec moveSpec, release func(), fail func(string), single *singleCopy) (fallback string) {
	why := "to move its members off the node being taken offline"
	if single != nil {
		why = "to move the database off the node being taken offline by replication"
	}
	id, err := o.queueOffline(ctx, j, why)
	if err != nil {
		fail("could not queue the redeploy that moves its members")
		return ""
	}
	j.dep = id
	release()
	live, msg, err := o.awaitDeployment(ctx, j.org, id)
	os := o.store.Org(j.org)
	if err != nil || !live {
		reason := "the redeploy that moves its members did not go live; they stay on this node"
		if msg != "" {
			reason += ": " + msg
		}
		if err == nil && single != nil && o.singleCopyUnchanged(ctx, os, j, single) {
			if msg == "" {
				msg = "the redeploy did not go live"
			}
			return msg
		}
		fail(reason)
		return ""
	}
	members, err := os.DBMembers(ctx, j.svc.ID, j.env)
	if err != nil {
		fail("could not load its members")
		return ""
	}
	for _, m := range members {
		if m.NodeID == nodeID {
			fail(fmt.Sprintf("member %d is still on this node", m.Ordinal))
			return ""
		}
	}
	insts, err := os.ServiceInstances(ctx, j.svc.ID, j.env)
	if err != nil {
		fail("could not load its instances")
		return ""
	}
	for _, i := range insts {
		if i.NodeID == nodeID && (i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining) {
			fail("a member or proxy still runs on this node")
			return ""
		}
	}
	if err := o.followVolumePin(ctx, os, j, members); err != nil {
		fail("the database moved, but the node of its volumes could not be recorded")
		return ""
	}
	spec.report(OfflineMoved, "")
	return ""
}
