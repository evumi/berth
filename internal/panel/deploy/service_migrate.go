package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

var errServiceMigrating = errors.New("the service is being migrated to another node")

// MigrateService moves one service with volumes to the node the admin chose: its writers stop,
// the volumes are copied and verified, and the volume pin and a deployment switch to the
// destination together (moveStateful, as taking a node offline does for every service on it).
// The move runs in the background; the returned migration's row follows it. Until the switch a
// failure restarts the service on its source. The source volumes stay there for
// Config.MigrationRetention after a done move.
//
// A service with volumes is down from the stop until the destination is healthy: volumes are
// node-local, and two writers on one copy are never allowed. Errors: core.ErrNotFound for an
// unknown service, environment or node, core.ErrInvalid for a service without volumes,
// core.ErrConflict when it cannot move now.
func (o *Orchestrator) MigrateService(ctx context.Context, orgID, serviceID, envID, toNode, by string) (*core.ServiceMigration, error) {
	// Serialized with taking nodes offline: both read node states and then act on them.
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != svc.ProjectID {
		return nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	if svc.Deleting || env.Status.RemovesData() {
		return nil, fmt.Errorf("the service or its environment is being removed: %w", core.ErrConflict)
	}
	if len(svc.Volumes) == 0 {
		return nil, fmt.Errorf("the service has no volumes, so a deployment already places it anywhere; change its deployment regions and deploy: %w", core.ErrInvalid)
	}
	if o.volumeMover() == nil {
		return nil, fmt.Errorf("volume transfer is not configured: %w", core.ErrConflict)
	}
	from, err := o.volumeHome(ctx, os, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	if from == "" {
		return nil, fmt.Errorf("the service has no volumes on any node yet; deploy it first: %w", core.ErrConflict)
	}
	if from == toNode {
		return nil, fmt.Errorf("the service's volumes are already on node %s: %w", toNode, core.ErrConflict)
	}
	src, err := o.store.System().Node(ctx, from)
	if err != nil {
		return nil, fmt.Errorf("the node holding the volumes: %w", err)
	}
	if src.OfflineState == core.NodeOfflineMoving {
		return nil, fmt.Errorf("node %s is being taken offline, which already moves this service: %w", nodeName(*src), core.ErrConflict)
	}
	if !o.connected(from) {
		return nil, fmt.Errorf("node %s is unreachable, so the service's writers cannot be stopped and its volumes cannot be read: %w", nodeName(*src), core.ErrConflict)
	}
	if err := o.migrationTargetReady(ctx, svc, envID, toNode); err != nil {
		return nil, err
	}
	if reason, err := o.offlineBlocker(ctx, &offlineJob{org: orgID, env: envID, svc: svc}); err != nil {
		return nil, err
	} else if reason != "" {
		return nil, fmt.Errorf("%s: %w", reason, core.ErrConflict)
	}
	// Nothing runs on the source: asleep, unless a move that never finished had stopped it.
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	dormant := !slices.ContainsFunc(insts, func(i core.Instance) bool { return i.NodeID == from && liveInstance(i.State) })
	if dormant {
		down, err := o.wasStoppedByMove(ctx, os, svc.ID, envID, from)
		if err != nil {
			return nil, err
		}
		dormant = !down
	}
	gen, err := os.VolumeGeneration(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	m := &core.ServiceMigration{
		ID: newID("mig_"), OrgID: orgID, ServiceID: svc.ID, EnvironmentID: envID, FromNodeID: from, ToNodeID: toNode,
		State: core.MigrationMoving, CreatedBy: by, CreatedAt: o.cfg.Now(), Volumes: serviceVolumeNamesGen(orgID, svc, envID, gen), Dormant: dormant,
	}
	if err := os.CreateServiceMigration(ctx, m); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, fmt.Errorf("the service is already being migrated: %w", core.ErrConflict)
		}
		return nil, err
	}
	out := *m
	o.bg.Add(1)
	go o.runMigration(o.runCtx, m)
	return &out, nil
}

func liveInstance(s core.InstanceState) bool {
	return s == core.InstanceStarting || s == core.InstanceHealthy || s == core.InstanceDraining
}

func serviceVolumeNames(orgID string, svc *core.Service, envID string) []string {
	return serviceVolumeNamesGen(orgID, svc, envID, 0)
}

func serviceVolumeNamesGen(orgID string, svc *core.Service, envID string, gen int) []string {
	names := make([]string, 0, len(svc.Volumes))
	for _, v := range svc.OwnVolumes() { // a shared volume is its owner's
		names = append(names, DockerVolumeNameGen(orgID, svc.ID, envID, v.Name, gen))
	}
	return names
}

// volumeHome is the node holding the service's volumes: the recorded pin, else (data from
// before pins were recorded) the newest instance that got a container, as run.volumeNode reads it.
func (o *Orchestrator) volumeHome(ctx context.Context, os store.OrgStore, serviceID, envID string) (string, error) {
	pin, err := os.VolumeNode(ctx, serviceID, envID)
	if err != nil || pin != "" {
		return pin, err
	}
	insts, err := os.ServiceInstances(ctx, serviceID, envID)
	if err != nil {
		return "", err
	}
	var newest time.Time
	for _, i := range insts {
		if i.ContainerID != "" && i.State != core.InstanceFailed && (pin == "" || i.CreatedAt.After(newest)) {
			pin, newest = i.NodeID, i.CreatedAt
		}
	}
	return pin, nil
}

// migrationTargetReady checks the chosen node can take the service now. It runs when the
// migration is requested and again after the service's deployments were stopped, before
// anything is stopped on the source.
func (o *Orchestrator) migrationTargetReady(ctx context.Context, svc *core.Service, envID, toNode string) error {
	n, err := o.store.System().Node(ctx, toNode)
	if err != nil {
		return err
	}
	arch, err := o.movedImageArch(ctx, svc, envID)
	if err != nil {
		return err
	}
	switch {
	case !n.Worker:
		return fmt.Errorf("node %s does not run services (it is not a worker): %w", nodeName(*n), core.ErrConflict)
	case n.Cordoned:
		return fmt.Errorf("node %s is cordoned: %w", nodeName(*n), core.ErrConflict)
	case n.Ephemeral && svc.KeepsData():
		return fmt.Errorf("node %s is a temporary cloud machine, and the service's data would be deleted with it: %w", nodeName(*n), core.ErrConflict)
	case n.Status != core.NodeOnline || n.OfflineState != core.NodeInService || !o.connected(n.ID):
		return fmt.Errorf("node %s is not online and in service: %w", nodeName(*n), core.ErrConflict)
	case len(svc.DeploymentRegions) > 0 && n.Region == "":
		return fmt.Errorf("node %s has no region, and the service is limited to deployment regions; give the node a region or set the service's regions to Auto: %w", nodeName(*n), core.ErrConflict)
	case core.ArchMismatch(arch, n.Arch):
		return fmt.Errorf("node %s is %s, and the service's image is built for %s, so it cannot start there: %w", nodeName(*n), n.Arch, arch, core.ErrConflict)
	}
	// Check direct public port availability and capabilities on toNode when migrating production.
	if svc.Source.Type != core.SourceDatabase {
		env, err := o.store.Org(svc.OrgID).Environment(ctx, envID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if err == nil && env.Kind == core.EnvProduction {
			ports, err := o.store.Org(svc.OrgID).ServicePublicPorts(ctx, svc.ID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
			if dbexternal.HasDirectPorts(ports) {
				if n.Ephemeral {
					return fmt.Errorf("node %s is a temporary cloud machine, and services with direct public ports require a permanent node: %w", nodeName(*n), core.ErrConflict)
				}
				ok, why, err := o.publicPortNodeCanHost(ctx, *n, svc.ID, ports)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("node %s cannot host this service's direct public ports (%s): %w", nodeName(*n), why, core.ErrConflict)
				}
			}
		}
	}
	// The destination's region is added to the service's regions with the switch, so capacity
	// is checked on the node alone. Volumes are node-local: every replica lands there.
	if _, err := o.roomFor(ctx, svc, []string{toNode}); err != nil {
		return fmt.Errorf("node %s cannot take the service's %d replica(s): %v: %w", nodeName(*n), max(svc.Replicas, 1), err, core.ErrConflict)
	}
	return nil
}

// movedImageArch is the architecture of the image a move starts on its destination: the live
// deployment's (keepImage reuses it), "" when unknown or when the destination builds again.
func (o *Orchestrator) movedImageArch(ctx context.Context, svc *core.Service, envID string) (string, error) {
	live, err := o.store.Org(svc.OrgID).LiveDeployment(ctx, svc.ID, envID)
	if errors.Is(err, core.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load the live deployment of %s: %w", svc.ID, err)
	}
	if live == nil || live.Image == "" || strings.HasPrefix(live.Image, o.cfg.LocalImagePrefix) {
		return "", nil
	}
	return live.ImageArch, nil
}

// roomFor picks, among the nodes in only, one that can run every replica of the service at
// once, as the deployment after a move places them (volumes and an external port keep all
// copies on one node). A reserving placer checks the CPU reservations of the whole group and
// releases them again; memory stays advisory, as in a deployment.
func (o *Orchestrator) roomFor(ctx context.Context, svc *core.Service, only []string) (core.Node, error) {
	n := max(svc.Replicas, 1)
	var nodes []core.Node
	var err error
	if p, ok := o.placer.(ReservingPlacer); ok {
		var release func(string, func() error) (bool, error)
		if nodes, release, err = p.ReservePlace(ctx, n, svc.Resources, only, nil, true); err == nil {
			_, _ = release("", nil)
		}
	} else {
		// One placement of the group's memory: the node with room for all of it comes first.
		nodes, err = o.placer.Place(ctx, 1, svc.Resources.MemoryRequest()*n, only)
	}
	if err != nil {
		return core.Node{}, err
	}
	if len(nodes) == 0 {
		return core.Node{}, errors.New("no node can take the service")
	}
	return nodes[0], nil
}

func (o *Orchestrator) runMigration(ctx context.Context, m *core.ServiceMigration) {
	defer o.bg.Done()
	os := o.store.Org(m.OrgID)
	finish := func(state core.MigrationState, reason string) {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
		defer cancel()
		m.State, m.Reason, m.FinishedAt = state, reason, o.cfg.Now()
		// The pin says where the data is, whatever step failed afterwards.
		if pin, err := os.VolumeNode(fctx, m.ServiceID, m.EnvironmentID); err == nil && pin == m.ToNodeID {
			m.Phase = core.MigrationSwitched
		}
		if state == core.MigrationDone {
			m.SourceCleanupAt = m.FinishedAt.Add(o.cfg.MigrationRetention)
		}
		if err := os.UpdateServiceMigration(fctx, m); err != nil {
			o.log.Error("service migration: record the outcome", "migration", m.ID, "state", state, "err", err)
		}
		o.log.Info("service migration finished", "migration", m.ID, "service", m.ServiceID, "from", m.FromNodeID, "to", m.ToNodeID, "state", state, "reason", reason)
	}
	svc, err := os.Service(ctx, m.ServiceID)
	if err != nil {
		finish(core.MigrationFailed, "the service is no longer available")
		return
	}
	insts, err := os.ServiceInstances(ctx, m.ServiceID, m.EnvironmentID)
	if err != nil {
		finish(core.MigrationFailed, "could not load the service's instances")
		return
	}
	j := &offlineJob{org: m.OrgID, env: m.EnvironmentID, svc: svc}
	for _, i := range insts {
		if i.NodeID == m.FromNodeID && liveInstance(i.State) {
			j.insts = append(j.insts, i)
		}
	}
	// Nothing ran when the move was requested (a sleeping preview): the data moves and nothing
	// starts. A service an interrupted move left stopped is started on the destination.
	j.dormant = m.Dormant
	j.down = !m.Dormant && len(j.insts) == 0
	if err := o.clearDestination(ctx, os, m); err != nil {
		finish(core.MigrationFailed, "an earlier copy of the volumes on the destination could not be removed; nothing was stopped")
		return
	}
	reported := false
	var progressAt time.Time
	var prevRegions []string
	regionsChanged := false
	spec := moveSpec{
		cause:       errServiceMigrating,
		volumesOnly: true,
		report: func(status, reason string) {
			reported = true
			if status == OfflineMoved {
				finish(core.MigrationDone, reason)
			} else {
				finish(core.MigrationFailed, reason)
			}
		},
		target: func(ctx context.Context, svc *core.Service, envID string) (string, error) {
			return m.ToNodeID, o.migrationTargetReady(ctx, svc, envID, m.ToNodeID)
		},
		phase: func(ctx context.Context, phase string, volumes []string) error {
			m.Phase, m.Volumes = phase, volumes
			return os.UpdateServiceMigration(ctx, m)
		},
		// Every chunk would be a write: the row follows the copy at ProgressInterval, and the
		// next phase or the outcome writes the final count.
		progress: func(ctx context.Context, n int64) {
			m.CopiedBytes = n
			if time.Since(progressAt) < o.cfg.ProgressInterval {
				return
			}
			progressAt = time.Now()
			if err := os.UpdateServiceMigration(ctx, m); err != nil && ctx.Err() == nil {
				o.log.Warn("service migration: record the copy's progress", "migration", m.ID, "err", err)
			}
		},
		// With the pin: a service limited to regions only deploys on a volume node inside them
		// (volumeRegionErr), so the destination's region joins the list in the same transaction.
		commit: func(ctx context.Context, tx store.Store, target string) error {
			txo := tx.Org(m.OrgID)
			cur, err := txo.Service(ctx, m.ServiceID)
			if err != nil {
				return err
			}
			n, err := tx.System().Node(ctx, target)
			if err != nil {
				return err
			}
			if len(cur.DeploymentRegions) > 0 && !core.InRegions(n.Region, cur.DeploymentRegions) {
				if n.Region == "" {
					return fmt.Errorf("node %s has no region: %w", n.ID, core.ErrConflict)
				}
				prevRegions = slices.Clone(cur.DeploymentRegions)
				cur.DeploymentRegions = append(slices.Clone(cur.DeploymentRegions), n.Region)
				if err := txo.UpdateService(ctx, cur); err != nil {
					return err
				}
				regionsChanged = true
			}
			switched := *m
			switched.Phase = core.MigrationSwitched
			return txo.UpdateServiceMigration(ctx, &switched)
		},
		rollback: func(ctx context.Context, tx store.Store, _ string, committed bool) error {
			if !committed || !regionsChanged {
				return nil
			}
			txo := tx.Org(m.OrgID)
			cur, err := txo.Service(ctx, m.ServiceID)
			if err != nil {
				return err
			}
			cur.DeploymentRegions = prevRegions
			return txo.UpdateService(ctx, cur)
		},
	}
	o.moveStateful(ctx, m.FromNodeID, j, spec)
	if !reported {
		// The panel is stopping. The row stays moving; RecoverServiceMigrations settles it.
		o.log.Warn("service migration interrupted", "migration", m.ID)
	}
}

// clearDestination removes copies of the service's volumes that an earlier migration left on
// the destination: the kept source of a done move away from that node, or what a move to it
// that a panel restart interrupted had copied. The volume pin is elsewhere (the migration
// starts from it), so these are never the service's data, and an import refuses a volume
// that exists. Volumes no migration accounts for are left alone: the copy then fails and the
// service restarts on its source.
func (o *Orchestrator) clearDestination(ctx context.Context, os store.OrgStore, m *core.ServiceMigration) error {
	return o.clearKeptCopies(ctx, os, m.ServiceID, m.EnvironmentID, m.ToNodeID, m.Volumes, m.ID)
}

// clearKeptCopies is clearDestination for any move of the service's volumes to toNode (a
// migration, a node taken offline); except is the migration that is running, if any.
func (o *Orchestrator) clearKeptCopies(ctx context.Context, os store.OrgStore, serviceID, envID, toNode string, names []string, except string) error {
	// The lock the sweep holds while it removes a kept copy: once a copy is marked removed
	// here, the sweep (which reads the row again under the lock) never touches the volumes
	// the move is about to import under the same names.
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	prior, err := os.ServiceMigrations(ctx, serviceID, 100)
	if err != nil {
		return err
	}
	for _, p := range prior {
		if p.ID == except || p.EnvironmentID != envID {
			continue
		}
		// A move that failed after the switch (the destination's start failed, a restart
		// interrupted it) left its source like a done one: the pin is elsewhere, so what its
		// source node holds under these names is a stale copy, and an import refuses it.
		left := p.State == core.MigrationDone || (p.State == core.MigrationFailed && p.Phase == core.MigrationSwitched)
		kept := left && p.FromNodeID == toNode && p.SourceRemovedAt.IsZero()
		partial := p.State == core.MigrationFailed && p.ToNodeID == toNode && p.Phase == core.MigrationCopying
		if !kept && !partial {
			continue
		}
		for _, name := range p.Volumes {
			if !slices.Contains(names, name) {
				continue
			}
			// The agent refuses a volume a container uses.
			if _, err := o.call(ctx, toNode, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: name}}}); err != nil {
				return fmt.Errorf("remove the earlier copy of %s: %w", name, err)
			}
		}
		if kept {
			p.SourceRemovedAt = o.cfg.Now()
			if err := os.UpdateServiceMigration(ctx, &p); err != nil {
				return err
			}
		}
	}
	o.clearStrayCopies(ctx, os, prior, serviceID, envID, toNode, names, except)
	return nil
}

// clearStrayCopies removes what failed copies left on nodes other than this move's
// destination: a take-offline continued after a restart, or a retry, may pick another node,
// and nothing else would ever remove a copy there. Only the newest failed copies count, the
// run of attempts since the data last settled anywhere: every one of them started from the
// node that holds the data now, and its own start removed whatever its destination held
// before, so what is there is that attempt's partial copy and never a kept source. Best
// effort: a node that is away keeps its copy until a move to it clears it.
func (o *Orchestrator) clearStrayCopies(ctx context.Context, os store.OrgStore, prior []core.ServiceMigration, serviceID, envID, toNode string, names []string, except string) {
	pin, err := os.VolumeNode(ctx, serviceID, envID)
	if err != nil || pin == "" {
		return
	}
	cleared := map[string]bool{}
	for _, p := range prior {
		if p.ID == except || p.EnvironmentID != envID || p.State == core.MigrationMoving {
			continue
		}
		if p.State != core.MigrationFailed || p.Phase != core.MigrationCopying || p.FromNodeID != pin {
			break
		}
		if p.ToNodeID == toNode || p.ToNodeID == pin || cleared[p.ToNodeID] || !o.connected(p.ToNodeID) {
			continue
		}
		cleared[p.ToNodeID] = true
		for _, name := range p.Volumes {
			if !slices.Contains(names, name) {
				continue
			}
			if _, err := o.call(ctx, p.ToNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: name}}}); err != nil {
				o.log.Warn("remove a failed copy of a volume", "node", p.ToNodeID, "volume", name, "err", err)
			}
		}
	}
}

// migrating reports whether a migration of the service in the environment is running.
func (o *Orchestrator) migrating(ctx context.Context, orgID, serviceID, envID string) (bool, error) {
	ms, err := o.store.Org(orgID).ServiceMigrations(ctx, serviceID, 20)
	if err != nil {
		return false, err
	}
	for _, m := range ms {
		if m.State == core.MigrationMoving && m.EnvironmentID == envID {
			return true, nil
		}
	}
	return false, nil
}

// RecoverServiceMigrations settles the migrations that were running when the panel stopped.
// The volume pin and the destination's deployment are written in one transaction, so the pin
// says which side holds the data. Still on the source: no destination was ever started, and the
// service is deployed again there (it may have been stopped for the copy). On the destination:
// its queued deployment starts it; the source volumes are kept for the admin to inspect. The
// moves of a node whose interrupted take-offline is being continued are left to it
// (resumeOffline): it moves those services instead of starting them on the node again. Call
// it once at startup, after RecoverNodeOffline.
func (o *Orchestrator) RecoverServiceMigrations(ctx context.Context) error {
	pending, err := o.store.System().PendingServiceMigrations(ctx)
	if err != nil {
		return fmt.Errorf("list service migrations: %w", err)
	}
	for _, m := range pending {
		if m.State != core.MigrationMoving || o.resuming(m.FromNodeID) {
			continue
		}
		if err := o.settleInterrupted(ctx, m, true); err != nil {
			return err
		}
	}
	return nil
}

// settleInterrupted closes the row of a move a panel restart interrupted. restart: a service
// the move had stopped, with its data still on the source, is deployed there again; without
// it the caller moves the service next.
func (o *Orchestrator) settleInterrupted(ctx context.Context, m core.ServiceMigration, restart bool) error {
	err := o.store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(m.OrgID)
		pin, err := os.VolumeNode(ctx, m.ServiceID, m.EnvironmentID)
		if err != nil {
			return err
		}
		m.State, m.FinishedAt = core.MigrationFailed, o.cfg.Now()
		// A move without volumes (a database's external port only) has no pin to read.
		if (len(m.Volumes) > 0 && pin == m.ToNodeID) || (len(m.Volumes) == 0 && m.Phase == core.MigrationSwitched) {
			m.Phase = core.MigrationSwitched
			m.Reason = "interrupted by a panel restart after the volumes switched to the destination; a queued deployment starts the service there, and the source volumes are kept"
			// The destination's deployment was queued with the switch. One that had started
			// is failed by the restart's recovery and starts nothing, so unless one is still
			// queued (or went live since) another is queued here: the data is on the
			// destination and nothing else would ever start the service again.
			if !m.Dormant {
				if err := o.queueUnlessStarting(ctx, os, &m, "to start the service on its destination after an interrupted move"); err != nil {
					return err
				}
			}
			return os.UpdateServiceMigration(ctx, &m)
		}
		// A dormant service ran nothing: the move stopped nothing.
		stopped := !m.Dormant && (m.Phase == core.MigrationStopping || m.Phase == core.MigrationCopying)
		m.Reason = "interrupted by a panel restart before the switch; the data stayed on the source"
		if !restart {
			m.Reason += ", and taking the node offline continues with this service"
			return os.UpdateServiceMigration(ctx, &m)
		}
		if stopped {
			svc, err := os.Service(ctx, m.ServiceID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
			env, eerr := os.Environment(ctx, m.EnvironmentID)
			if eerr != nil && !errors.Is(eerr, core.ErrNotFound) {
				return eerr
			}
			if err == nil && eerr == nil && !svc.Deleting && !svc.Paused && !(svc.Sleeping && env.Kind == core.EnvProduction) && env.Status != core.EnvSleeping && !env.Status.RemovesData() {
				j := &offlineJob{org: m.OrgID, env: m.EnvironmentID, svc: svc}
				if _, err := o.queueOfflineStored(ctx, os, j, "to restart the service on its source after an interrupted migration"); err != nil {
					return err
				}
				m.Reason += ", where the service is deployed again"
			}
		}
		return os.UpdateServiceMigration(ctx, &m)
	})
	if err != nil {
		return fmt.Errorf("recover service migration %s: %w", m.ID, err)
	}
	return nil
}

// queueUnlessStarting queues a deployment of the moved service unless one is waiting to run
// or one went live after the move began. A deleted or paused service or a sleeping or removed
// environment gets none.
func (o *Orchestrator) queueUnlessStarting(ctx context.Context, os store.OrgStore, m *core.ServiceMigration, why string) error {
	svc, err := os.Service(ctx, m.ServiceID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	env, err := os.Environment(ctx, m.EnvironmentID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if svc.Deleting || svc.Paused || (svc.Sleeping && env.Kind == core.EnvProduction) || env.Status == core.EnvSleeping || env.Status.RemovesData() {
		return nil
	}
	ds, err := os.Deployments(ctx, m.ServiceID, m.EnvironmentID, 50)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if d.Status == core.DeployQueued && d.InProgress() || (d.Status == core.DeployLive && d.CreatedAt.After(m.CreatedAt)) {
			return nil
		}
	}
	_, err = o.queueOfflineStored(ctx, os, &offlineJob{org: m.OrgID, env: m.EnvironmentID, svc: svc}, why)
	return err
}

// migrationLoop removes the source volumes of done migrations once their retention has passed.
func (o *Orchestrator) migrationLoop(ctx context.Context) {
	if o.cfg.MigrationSweep < 0 {
		return
	}
	t := time.NewTicker(o.cfg.MigrationSweep)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		o.sweepMigrationSources(ctx)
	}
}

// sweepMigrationSources removes what done migrations left on their source nodes. The names are
// the service's volume names on every node, so a copy is removed only while the volume pin is
// elsewhere: a service that moved back holds its live data under the same names.
func (o *Orchestrator) sweepMigrationSources(ctx context.Context) {
	pending, err := o.store.System().PendingServiceMigrations(ctx)
	if err != nil {
		if ctx.Err() == nil {
			o.log.Warn("service migrations: list the source volumes to remove", "err", err)
		}
		return
	}
	now := o.cfg.Now()
	for _, m := range pending {
		if m.State != core.MigrationDone || m.SourceCleanupAt.IsZero() || now.Before(m.SourceCleanupAt) || ctx.Err() != nil {
			continue
		}
		o.removeMigrationSource(ctx, m, now)
	}
}

// removeMigrationSource holds nodeOps, which a new migration needs to start: a move back to
// the source node must not begin copying under the names being removed here.
func (o *Orchestrator) removeMigrationSource(ctx context.Context, m core.ServiceMigration, now time.Time) {
	o.nodeOps.Lock()
	defer o.nodeOps.Unlock()
	os := o.store.Org(m.OrgID)
	// Read again under the lock: the list this came from may be older than a move that has
	// since replaced this copy and is importing volumes under the same names.
	rows, err := os.ServiceMigrations(ctx, m.ServiceID, 100)
	if err != nil {
		return
	}
	i := slices.IndexFunc(rows, func(r core.ServiceMigration) bool { return r.ID == m.ID })
	if i < 0 || !rows[i].SourceRemovedAt.IsZero() || rows[i].State != core.MigrationDone {
		return
	}
	m = rows[i]
	pin, err := os.VolumeNode(ctx, m.ServiceID, m.EnvironmentID)
	if err != nil {
		return
	}
	if pin == m.FromNodeID {
		// The service lives there again: those volumes are its data now, not a kept copy.
		m.SourceRemovedAt = now
		_ = os.UpdateServiceMigration(ctx, &m)
		return
	}
	if busy, err := o.migrating(ctx, m.OrgID, m.ServiceID, m.EnvironmentID); err != nil || busy || !o.connected(m.FromNodeID) {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, o.cfg.RouteTimeout)
	defer cancel()
	for _, name := range m.Volumes {
		if _, err := o.call(cctx, m.FromNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: name}}}); err != nil {
			o.log.Warn("service migration: remove a source volume", "migration", m.ID, "node", m.FromNodeID, "volume", name, "err", err)
			return
		}
	}
	m.SourceRemovedAt = now
	if err := os.UpdateServiceMigration(ctx, &m); err != nil {
		o.log.Warn("service migration: record the removed source volumes", "migration", m.ID, "err", err)
	}
}
