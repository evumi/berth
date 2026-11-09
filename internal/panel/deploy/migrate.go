package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Backend migration: containers created before their node joined the mesh were published on
// 127.0.0.1 and keep that address until they are recreated (agents do not re-publish a running
// container). Such an instance is reachable from its own node only, so every other ingress
// node leaves it out of its routes (routing.ReachableFrom). The migrate-backend action queues a
// deployment with Trigger core.TriggerMigrate that reuses the live image and recreates only
// the instances that need it, on their own nodes, which now publish on the mesh address.

// NeedsMigration reports whether an instance is published on loopback while its node has a
// mesh (non-loopback) backend address, so recreating it would give it a reachable address. An
// instance on a node that itself publishes on loopback (a single-node panel, or --backend-ip
// not set) gains nothing from a restart and is not a migration target.
func NeedsMigration(i core.Instance, node *core.Node) bool {
	if node == nil || i.BackendAddr == "" || !core.LoopbackBackend(i.BackendAddr) {
		return false
	}
	return node.BackendIP != "" && !core.LoopbackBackend(node.BackendIP)
}

// MigrateMode is how the action recreates a service's instances: core.MigrateRolling for a
// service that may run more than one copy (replica by replica, the others keep serving),
// core.MigrateRestart for a stateful service (volumes without overlap, a database): its copy is
// stopped and started once, which needs an explicit confirmation. A clustered database counts
// as stateful too: it goes through its own member-by-member procedure (clusterDeploy), which
// replaces every member.
func MigrateMode(svc *core.Service) string {
	s := *svc
	s.Defaults()
	if databases.Replicated(&s) || s.Stateful || s.Strategy == core.StrategyRecreate {
		return core.MigrateRestart
	}
	return core.MigrateRolling
}

// MigrationPlan is what the action would do for one service in one environment.
type MigrationPlan struct {
	Mode string // core.MigrateRolling or core.MigrateRestart
	// Instances are the routed instances that need migration. The others are never touched.
	Instances []core.Instance
	// Total is the number of routed instances, migrated or not.
	Total int
}

// PlanMigration lists the routed instances of the service in the environment that need
// migration (NeedsMigration against the current node rows).
func PlanMigration(ctx context.Context, sys store.SystemStore, os store.OrgStore, svc *core.Service, envID string) (MigrationPlan, error) {
	plan := MigrationPlan{Mode: MigrateMode(svc)}
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return plan, err
	}
	nodes := map[string]*core.Node{}
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		plan.Total++
		n, ok := nodes[i.NodeID]
		if !ok {
			n, err = sys.Node(ctx, i.NodeID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return plan, err
			}
			nodes[i.NodeID] = n
		}
		if NeedsMigration(i, n) {
			plan.Instances = append(plan.Instances, i)
		}
	}
	return plan, nil
}

// migrate is the run of a core.TriggerMigrate deployment (execute hands over once the image
// and variables are resolved, before anything is placed): recreate the instances that need a
// mesh address, nothing else. A single-copy stateful service goes through recreate (its one
// copy is the target, and two copies never share its volumes). Everything else is replaced
// one instance at a time, blue-green style: the new copy starts on the same node, passes its
// health check and enters the routes before the old copy leaves them, so the other replicas
// keep serving throughout and a failure leaves the old copy routed.
func (r *run) migrate(ctx context.Context) error {
	all, err := r.os.ServiceInstances(ctx, r.svc.ID, r.env.ID)
	if err != nil {
		return fmt.Errorf("could not load running instances: %w", err)
	}
	for _, i := range all {
		switch {
		case i.DeploymentID == r.dep.ID:
		case i.State == core.InstanceHealthy:
			r.old = append(r.old, i)
		default:
			r.leftovers = append(r.leftovers, i)
		}
	}
	snap := make([]oldRouting, len(r.old))
	for i, x := range r.old {
		snap[i] = oldRouting{ID: x.ID, Weight: x.Weight, State: x.State}
	}
	_ = r.o.journal.update(r.dep.ID, func(e *journalEntry) { e.Old = snap })

	nodes := map[string]*core.Node{}
	var targets []*core.Instance
	keep := map[string]bool{}
	for _, i := range r.oldPtrs(r.old) {
		n, ok := nodes[i.NodeID]
		if !ok {
			if n, err = r.o.store.System().Node(ctx, i.NodeID); err != nil && !errors.Is(err, core.ErrNotFound) {
				return fmt.Errorf("could not load node %s: %w", i.NodeID, err)
			}
			nodes[i.NodeID] = n
		}
		switch {
		case i.Weight <= 0:
			// Healthy but out of the routes (kept after an unconfirmed switch): nothing serves
			// through it, so there is nothing to migrate.
		case NeedsMigration(*i, n):
			targets = append(targets, i)
		default:
			keep[i.DeploymentID] = true // untouched and still routed: its deployment stays live
		}
	}
	if len(targets) == 0 {
		return errors.New("nothing to migrate: every instance of this service already publishes on its node's mesh address")
	}
	if !databases.Replicated(r.svc) && MigrateMode(r.svc) != core.MigrateRestart {
		// In place, one at a time: an instance outside the regions cannot be migrated here.
		if err := r.migrateRegionCheck(ctx, targets, nodes); err != nil {
			return err
		}
	}
	if databases.Replicated(r.svc) {
		if err := r.to(ctx, core.DeployStarting, fmt.Sprintf("Migrating the members of %s to their nodes' mesh addresses through the database's own member replacement.", r.image)); err != nil {
			return err
		}
		return r.clusterDeploy(ctx)
	}
	if MigrateMode(r.svc) == core.MigrateRestart {
		if err := r.to(ctx, core.DeployStarting, fmt.Sprintf("Migrating %s to its node's mesh address. This stateful service runs one copy, so it is stopped and started once (recreate strategy).", r.image)); err != nil {
			return err
		}
		return r.recreate(ctx)
	}
	if err := r.to(ctx, core.DeployStarting, fmt.Sprintf("Migrating %d of %d instance(s) of %s to their nodes' mesh addresses, one at a time. The other instances keep serving.", len(targets), len(r.old), r.image)); err != nil {
		return err
	}
	env := r.env_()
	var deferred []*core.Instance
	for idx, old := range targets {
		if err := r.checkEnv(ctx); err != nil {
			return err
		}
		node := nodes[old.NodeID]
		if err := r.prepare(ctx, *node); err != nil {
			return err
		}
		if err := r.reserveOn(ctx, node.ID); err != nil {
			return fmt.Errorf("node %s cannot run a second copy of instance %s while the old one keeps serving: %w", nodeName(*node), old.ID, err)
		}
		inst, err := r.startOne(ctx, *node, env)
		if err == nil {
			err = r.health(ctx, inst)
		}
		if err != nil {
			if idx > 0 {
				return fmt.Errorf("migration stopped at instance %d of %d (the ones before it serve on their new addresses, instance %s keeps serving on its old one): %w", idx+1, len(targets), old.ID, err)
			}
			return err
		}
		if idx == 0 {
			if err := r.to(ctx, core.DeployHealthy, "The first migrated instance passed its health check."); err != nil {
				return err
			}
			if err := r.beginSwitch(ctx); err != nil {
				return err
			}
		}
		r.journalServing([]*core.Instance{inst})
		if err := r.applyRoutes(ctx, []weightChange{{inst, old.Weight, core.InstanceHealthy}, {old, 0, core.InstanceDraining}}); err != nil {
			return fmt.Errorf("migration stopped at instance %d of %d: %w", idx+1, len(targets), err)
		}
		r.mu.Lock()
		r.serving[inst.ID] = true
		r.mu.Unlock()
		r.event(ctx, "", fmt.Sprintf("Instance %s on node %s now serves on %s; the previous instance %s (%s) left the routes.", inst.ID, nodeName(*node), inst.BackendAddr, old.ID, old.BackendAddr))
		if idx == len(targets)-1 {
			deferred = append(deferred, old)
			break
		}
		r.event(ctx, "", fmt.Sprintf("Draining the previous instance for %ds.", r.svc.DrainSecs))
		if err := r.o.cfg.Sleep(ctx, time.Duration(r.svc.DrainSecs)*time.Second); err != nil {
			return err
		}
		if r.confirmedNow(ctx) {
			_ = r.stopOld([]*core.Instance{old}) // one that cannot be stopped stays draining for the sweep
		} else {
			deferred = append(deferred, old)
			r.event(ctx, "", "Warning: not every connected ingress node has confirmed the routes yet, so the previous instance keeps running until they do. Continuing with the next instance.")
		}
	}
	if err := r.to(ctx, core.DeployLive, fmt.Sprintf("Migration is live: %d instance(s) now publish on their nodes' mesh addresses.", len(targets))); err != nil {
		return err
	}
	r.mu.Lock()
	all2 := append(append([]*core.Instance(nil), r.deferred...), deferred...)
	r.mu.Unlock()
	r.drainAsync(all2)
	r.supersedeExcept(ctx, keep)
	return nil
}

// reserveOn holds the capacity of one more copy on a node (a reserving placer), or just checks
// the node can take it. Nothing is replaced: the old copy keeps serving until the new one is
// routed.
func (r *run) reserveOn(ctx context.Context, nodeID string) error {
	if p, ok := r.o.placer.(ReservingPlacer); ok {
		_, consume, err := p.ReservePlace(ctx, 1, r.svc.Resources, []string{nodeID}, nil, false)
		if err != nil {
			return err
		}
		r.mu.Lock()
		r.reservations = append(r.reservations, consume)
		r.mu.Unlock()
		return nil
	}
	_, err := r.o.placer.Place(ctx, 1, r.svc.Resources.MemoryMB, []string{nodeID})
	return err
}
