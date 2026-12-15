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

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Deleting services and projects, tearing down preview environments and removing nodes
// (ARCHITECTURE §17). The order is what makes them crash-safe and race-free:
//
//  1. tombstone (services.deleting_at): no deployment is created for it from then on, and a run
//     that re-reads the service refuses to build or start;
//  2. hold the (service) pairs and cancel the running deployments, waiting for their failure
//     handling (a start the agent was still working on is removed by instance id);
//  3. queue the data removals (volumes, networks) durably, before anything is stopped, so a
//     crash later cannot lose them (the reaper removes data only once its target is gone);
//  4. take the instances out of the routes and stop them (a node that cannot be reached gets a
//     durable queue entry instead; its Hello reconciliation also removes unknown containers);
//  5. delete the rows (cascade), release the hold, push routes, run the queue on the
//     connected nodes.
//
// A crash anywhere leaves the tombstone; Run finishes the delete at startup.

// teardownTimeout bounds a delete. It runs detached from the caller's context, so a client
// that goes away does not stop it half way.
const teardownTimeout = 5 * time.Minute

// errServiceDeleting: the service was tombstoned while a deployment ran.
var errServiceDeleting = errors.New("the service is being deleted, so nothing is built or started for it")

// DeleteService implements core.Teardown.
func (o *Orchestrator) DeleteService(ctx context.Context, orgID, serviceID string) (*core.TeardownReport, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()
	os := o.store.Org(orgID)
	var svc *core.Service
	err := o.store.Tx(ctx, func(tx store.Store) error {
		txo := tx.Org(orgID)
		var err error
		svc, err = txo.Service(ctx, serviceID)
		if err != nil {
			return err
		}
		// Its volumes would be removed under the services that mount them (Shared volumes). A
		// follower's delete removes only its own volumes: the agent removes the volumes named for it.
		if !svc.Deleting {
			followers, err := volumeFollowersOf(ctx, txo, svc)
			if err != nil {
				return err
			}
			if len(followers) > 0 {
				names := make([]string, len(followers))
				for i, f := range followers {
					names[i] = f.Name
				}
				return fmt.Errorf("%s shares its volumes with %s; delete them first, or remove the shared volume from them: %w", svc.Name, strings.Join(names, ", "), core.ErrConflict)
			}
		}
		if err := txo.MarkServiceDeleting(ctx, svc.ID); err != nil {
			return fmt.Errorf("mark the service deleted: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rep := &core.TeardownReport{Services: []string{svc.ID}}
	if f := o.hooks.ServiceResourcesDeleting; f != nil {
		removed, err := f(ctx, os, svc)
		rep.UnlinkedVariables = append(rep.UnlinkedVariables, removed...)
		if err != nil {
			return rep, err
		}
	}
	children, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return rep, err
	}
	for _, child := range children {
		if child.OwnerServiceID != svc.ID || child.Platform == core.PlatformD2 {
			continue
		}
		childRep, err := o.DeleteService(ctx, orgID, child.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return rep, err
		}
		if childRep != nil {
			rep.Services = append(rep.Services, childRep.Services...)
			rep.ContainersStopped += childRep.ContainersStopped
			rep.ContainersQueued += childRep.ContainersQueued
			rep.DeploymentsCancelled += childRep.DeploymentsCancelled
			rep.VolumesRemoved = append(rep.VolumesRemoved, childRep.VolumesRemoved...)
			rep.VolumesQueued += childRep.VolumesQueued
			rep.Domains = append(rep.Domains, childRep.Domains...)
			rep.ExternalPorts = append(rep.ExternalPorts, childRep.ExternalPorts...)
			rep.UnlinkedVariables = append(rep.UnlinkedVariables, childRep.UnlinkedVariables...)
			rep.Warnings = append(rep.Warnings, childRep.Warnings...)
		}
	}

	release, n := o.stopRunsN(ctx, svc.ID+"|", errServiceStopped)
	defer release()
	rep.DeploymentsCancelled += n
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return rep, fmt.Errorf("list environments: %w", err)
	}
	volNodes := map[string]bool{}
	nodes, stop, err := o.teardownService(ctx, os, svc, envs, rep, volNodes)
	if err != nil {
		return rep, err
	}
	o.stopTornDown(ctx, os, stop, map[string]int{svc.ID: svc.StopGrace}, rep)
	if err := os.DeleteService(ctx, svc.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
		return rep, fmt.Errorf("delete the service: %w", err)
	}
	o.finishTeardown(ctx, rep, nodes, volNodes, func(c cleanupItem) bool { return c.org == orgID && c.svc == svc.ID })
	if f := o.hooks.ServicesDeleted; f != nil {
		f(ctx, orgID, []string{svc.ID}, "")
	}
	o.log.Info("service deleted", "org", orgID, "service", svc.ID, "stopped", rep.ContainersStopped, "queued", rep.ContainersQueued,
		"volumes_removed", len(rep.VolumesRemoved), "volumes_queued", rep.VolumesQueued)
	return rep, nil
}

// DeleteProject implements core.Teardown: every service in every environment (production and
// previews), then the project rows.
func (o *Orchestrator) DeleteProject(ctx context.Context, orgID, projectID string) (*core.TeardownReport, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()
	os := o.store.Org(orgID)
	p, err := os.Project(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if err := os.MarkProjectDeleting(ctx, p.ID); err != nil {
		return nil, fmt.Errorf("mark the project deleted: %w", err)
	}
	rep := &core.TeardownReport{Services: []string{}}
	svcs, err := os.Services(ctx, p.ID)
	if err != nil {
		return rep, fmt.Errorf("list services: %w", err)
	}
	envs, err := os.Environments(ctx, p.ID)
	if err != nil {
		return rep, fmt.Errorf("list environments: %w", err)
	}
	for _, svc := range svcs {
		release, n := o.stopRunsN(ctx, svc.ID+"|", errServiceStopped)
		defer release()
		rep.DeploymentsCancelled += n
	}
	nodes := map[string]bool{}
	volNodes := map[string]bool{}
	var stop []core.Instance
	grace := map[string]int{}
	for i := range svcs {
		got, insts, err := o.teardownService(ctx, os, &svcs[i], envs, rep, volNodes)
		if err != nil {
			return rep, err
		}
		for n := range got {
			nodes[n] = true
		}
		stop = append(stop, insts...)
		grace[svcs[i].ID] = svcs[i].StopGrace
		rep.Services = append(rep.Services, svcs[i].ID)
	}
	// Environment networks, on every node that ran something of the project (queued before
	// the stops, like the volumes).
	for _, e := range envs {
		for n := range nodes {
			o.queueCleanup(n, cleanupItem{kind: core.RemoveNetworkKind, org: orgID, env: e.ID})
		}
	}
	o.stopTornDown(ctx, os, stop, grace, rep)
	if err := os.DeleteProject(ctx, p.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
		return rep, fmt.Errorf("delete the project: %w", err)
	}
	ids := map[string]bool{}
	svcIDs := make([]string, 0, len(svcs))
	for _, s := range svcs {
		ids[s.ID] = true
		svcIDs = append(svcIDs, s.ID)
	}
	o.finishTeardown(ctx, rep, nodes, volNodes, func(c cleanupItem) bool { return c.org == orgID && ids[c.svc] })
	if f := o.hooks.ServicesDeleted; f != nil {
		f(ctx, orgID, svcIDs, p.ID)
	}
	o.log.Info("project deleted", "org", orgID, "project", p.ID, "services", len(svcs), "stopped", rep.ContainersStopped,
		"queued", rep.ContainersQueued, "volumes_removed", len(rep.VolumesRemoved), "volumes_queued", rep.VolumesQueued)
	return rep, nil
}

// teardownService does steps 2-3 for one service in every environment of its project and takes
// its instances out of the routing (draining, weight 0). The caller holds its runs and stops the
// returned instances (stopTornDown). It returns the nodes that ran something of it; volNodes
// collects every node a volume removal was queued on (finishTeardown flushes them all).
func (o *Orchestrator) teardownService(ctx context.Context, os store.OrgStore, svc *core.Service, envs []core.Environment, rep *core.TeardownReport, volNodes map[string]bool) (map[string]bool, []core.Instance, error) {
	if svc.Kind == core.ServiceKindStatic {
		if err := detachStaticAnalytics(ctx, os, svc.ID, envs); err != nil {
			return nil, nil, err
		}
	}
	if a, err := os.ExternalAccess(ctx, svc.ID); err == nil && a.Enabled && a.Port > 0 {
		rep.ExternalPorts = append(rep.ExternalPorts, a.Port)
	}
	if holds, err := os.ExternalHolds(ctx, svc.ID); err == nil {
		for _, h := range holds {
			if !slices.Contains(rep.ExternalPorts, h.Port) {
				rep.ExternalPorts = append(rep.ExternalPorts, h.Port)
			}
		}
	}
	if ports, err := os.ServicePublicPorts(ctx, svc.ID); err == nil {
		for _, p := range ports {
			if p.HostPort > 0 && !slices.Contains(rep.ExternalPorts, p.HostPort) {
				rep.ExternalPorts = append(rep.ExternalPorts, p.HostPort)
			}
		}
	}
	if holds, err := os.PublicPortHolds(ctx, svc.ID); err == nil {
		for _, h := range holds {
			if h.HostPort > 0 && !slices.Contains(rep.ExternalPorts, h.HostPort) {
				rep.ExternalPorts = append(rep.ExternalPorts, h.HostPort)
			}
		}
	}
	nodes := map[string]bool{}
	var stop []core.Instance
	for _, e := range envs {
		if ds, err := os.Domains(ctx, svc.ID, e.ID); err == nil {
			for _, d := range ds {
				rep.Domains = append(rep.Domains, d.Hostname)
			}
		}
		rep.DeploymentsCancelled += o.cancelQueuedFor(ctx, os, svc.ID, e.ID)
		envNodes, err := o.nodesOf(ctx, os, svc.ID, e.ID)
		if err != nil {
			return nodes, nil, err
		}
		for n := range envNodes {
			nodes[n] = true
		}
		insts, err := os.ServiceInstances(ctx, svc.ID, e.ID)
		if err != nil {
			return nodes, nil, fmt.Errorf("load instances: %w", err)
		}
		for _, i := range insts {
			if err := os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0); err != nil && !errors.Is(err, core.ErrNotFound) {
				return nodes, nil, fmt.Errorf("update instance: %w", err)
			}
			i.State, i.Weight = core.InstanceDraining, 0
			stop = append(stop, i)
		}
	}
	// Volumes: every node that held them, queued before anything stops (crash safety). The
	// reaper removes them once the containers are gone. Pure shared-volume followers have no
	// volumes of their own.
	if svc.HasOwnVolumes() || o.hasPins(ctx, os, svc.ID, envs) {
		for n := range o.volumeNodes(ctx, nodes) {
			o.queueCleanup(n, cleanupItem{kind: core.RemoveVolumesKind, org: os.OrgID(), svc: svc.ID})
			volNodes[n] = true
		}
	}
	if svc.Kind == core.ServiceKindStatic {
		for _, e := range envs {
			o.cleanupStaticBundles(ctx, os, svc.ID, e.ID, rep)
		}
	}
	if f := o.hooks.ServiceDeleting; f != nil {
		vars, err := f(ctx, os, svc)
		if err != nil {
			rep.Warnings = append(rep.Warnings, "linked variables could not all be removed: "+err.Error())
			o.log.Warn("remove the link variables of a deleted database", "service", svc.ID, "err", err)
		}
		rep.UnlinkedVariables = append(rep.UnlinkedVariables, vars...)
	}
	return nodes, stop, nil
}

// stopTornDown pushes routes without the instances (taken out by teardownService), then stops
// them.
func (o *Orchestrator) stopTornDown(ctx context.Context, os store.OrgStore, stop []core.Instance, grace map[string]int, rep *core.TeardownReport) {
	if len(stop) == 0 {
		return
	}
	if err := o.refresh(ctx); err != nil {
		rep.Warnings = append(rep.Warnings, "routes: "+err.Error())
	}
	o.notifyPublicPortsDNS()
	stopped, queued := o.stopAll(ctx, os, stop, grace)
	rep.ContainersStopped += stopped
	rep.ContainersQueued += queued
}

// stopAll stops instances in parallel (a node that cannot be reached must not hold the others
// up) and marks the stopped ones. It returns how many were stopped and how many were queued.
func (o *Orchestrator) stopAll(ctx context.Context, os store.OrgStore, insts []core.Instance, graceOf map[string]int) (stopped, queued int) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, i := range insts {
		o.unkeep(i.ID)
		if i.NodeID != "" && !o.connected(i.NodeID) {
			o.queueInstance(i, core.InstanceStopped) // the node's Hello removes it
			mu.Lock()
			queued++
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func(i core.Instance) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			grace := graceOf[i.ServiceID]
			if grace <= 0 {
				grace = 10
			}
			err := o.removeInstance(i, grace, core.InstanceStopped)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				queued++
				return
			}
			_ = os.UpdateInstanceRouting(ctx, i.ID, core.InstanceDraining, core.InstanceStopped, 0)
			stopped++
		}(i)
	}
	wg.Wait()
	return stopped, queued
}

// cancelQueuedFor cancels the queued deployments of a service in an environment.
func (o *Orchestrator) cancelQueuedFor(ctx context.Context, os store.OrgStore, svcID, envID string) int {
	ds, err := os.Deployments(ctx, svcID, envID, 100)
	if err != nil {
		return 0
	}
	n := 0
	for _, d := range ds {
		if d.Status != core.DeployQueued {
			continue
		}
		if os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", o.cfg.Now()) == nil {
			o.hub.publish(os.OrgID(), d.ID, core.DeployUpdate{Status: core.DeployCancelled})
			n++
		}
	}
	return n
}

// nodesOf are the nodes (still registered) that ran something of the service in the
// environment: its volume pin, its live instances, and the instances of its recent deployments.
func (o *Orchestrator) nodesOf(ctx context.Context, os store.OrgStore, svcID, envID string) (map[string]bool, error) {
	cand := map[string]bool{}
	if pin, err := os.VolumeNode(ctx, svcID, envID); err == nil && pin != "" {
		cand[pin] = true
	}
	live, err := os.ServiceInstances(ctx, svcID, envID)
	if err != nil {
		return nil, fmt.Errorf("load instances: %w", err)
	}
	for _, i := range live {
		cand[i.NodeID] = true
	}
	ds, err := os.Deployments(ctx, svcID, envID, 100)
	if err != nil {
		return nil, fmt.Errorf("load deployments: %w", err)
	}
	for _, d := range ds {
		insts, err := os.Instances(ctx, d.ID)
		if err != nil {
			return nil, fmt.Errorf("load instances: %w", err)
		}
		for _, i := range insts {
			// A failed instance counts too: the agent creates the named volumes before the
			// container, so a start that failed (the panel never learned a container id) can
			// still have left them on that node.
			cand[i.NodeID] = true
		}
	}
	out := map[string]bool{}
	for n := range cand {
		if n == "" {
			continue
		}
		if _, err := o.store.System().Node(ctx, n); err == nil {
			out[n] = true // a removed node took what it ran with it
		}
	}
	return out, nil
}

// volumeNodes are the nodes a service's volume removal is queued on: those the panel's records
// name (nodesOf) and every other registered node. The records are not enough: deployments beyond
// the history window, or a volume created on a node no row points at, leave volumes nobody
// knows about. Asking a node that has none is a prefix lookup that finds nothing; a node that is
// offline keeps the durable queue entry and gets it on its Hello. The agent removes only
// volumes named for exactly this org and service.
func (o *Orchestrator) volumeNodes(ctx context.Context, recorded map[string]bool) map[string]bool {
	out := map[string]bool{}
	for n := range recorded {
		out[n] = true
	}
	all, err := o.store.System().ListNodes(ctx)
	if err != nil {
		o.log.Warn("list nodes for a volume removal; only the recorded nodes are asked", "err", err)
		return out
	}
	for _, n := range all {
		out[n.ID] = true
	}
	return out
}

// flushInBackground runs the queue of each connected node in all that is not in skip, without
// waiting: those nodes only hold durable removals that most likely find nothing.
func (o *Orchestrator) flushInBackground(all, skip map[string]bool) {
	for n := range all {
		if skip[n] || !o.connected(n) {
			continue
		}
		o.bg.Go(func() { o.flushCleanup(n) })
	}
}

func (o *Orchestrator) hasPins(ctx context.Context, os store.OrgStore, svcID string, envs []core.Environment) bool {
	for _, e := range envs {
		if pin, err := os.VolumeNode(ctx, svcID, e.ID); err == nil && pin != "" {
			return true
		}
	}
	return false
}

// finishTeardown pushes routes without the deleted hostnames and runs the queue of every
// connected node that ran something of the deleted data (recorded), so volumes go now when
// they can. The other nodes in queued only got a durable removal (the agent removes nothing
// when it has no such volume): their queues are flushed in the background, so a slow node
// that never ran the service cannot hold the request, and they are not part of the report.
// mine selects the report's own data removals among what stays queued.
func (o *Orchestrator) finishTeardown(ctx context.Context, rep *core.TeardownReport, recorded, queued map[string]bool, mine func(cleanupItem) bool) {
	if err := o.refresh(ctx); err != nil {
		rep.Warnings = append(rep.Warnings, "routes: "+err.Error())
	}
	o.notifyPublicPortsDNS()
	list := make([]string, 0, len(recorded))
	for n := range recorded {
		list = append(list, n)
	}
	sort.Strings(list)
	for _, n := range list {
		if o.connected(n) {
			rep.VolumesRemoved = append(rep.VolumesRemoved, o.flushCleanup(n)...)
		}
	}
	o.flushInBackground(queued, recorded)
	o.mu.Lock()
	for _, n := range list {
		for _, c := range o.cleanup[n] {
			if c.kind == core.RemoveVolumesKind && mine(c) {
				rep.VolumesQueued++
			}
		}
	}
	o.mu.Unlock()
	if rep.ContainersQueued > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d container(s) are on nodes that could not be reached; they are removed when the nodes reconnect", rep.ContainersQueued))
	}
	if rep.VolumesQueued > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("the volumes on %d node(s) are removed once their containers are gone (when the nodes reconnect)", rep.VolumesQueued))
	}
	sort.Strings(rep.VolumesRemoved)
}

// TeardownEnvironment removes what a closed preview environment runs and stores: its
// containers (StopEnvironment), its volumes and its network on every node. The caller has set
// (or sets right after) the environment's status to deleted; data removals wait for that, so
// a preview reopened meanwhile keeps its data. Sleeping previews use StopEnvironment only.
//
// setDeleted, when not nil, is called once the data removals are queued (durably) and before
// anything stops: the preview manager sets the status there, so a crash at any point leaves
// either a live preview or a closed one whose removals are queued.
func (o *Orchestrator) TeardownEnvironment(ctx context.Context, orgID, envID string, setDeleted func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()
	os := o.store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if env.CapabilityScope {
		return core.ErrConflict
	}
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return fmt.Errorf("list services: %w", err)
	}
	// A database that previews now share (ARCHITECTURE "Shared preview databases") keeps the
	// data its pull request copy had before the switch: it is never removed automatically, so
	// switching back, or a manual export, still finds it.
	keep := map[string]bool{}
	for i := range svcs {
		if svcs[i].Platform == core.PlatformD2 {
			keep[svcs[i].ID] = true
			continue
		}
		_, shared, err := databases.SharedPreview(ctx, os, &svcs[i])
		if err != nil {
			return err
		}
		keep[svcs[i].ID] = shared
	}
	nodes := map[string]bool{}
	volNodes := map[string]bool{}
	for _, svc := range svcs {
		got, err := o.nodesOf(ctx, os, svc.ID, env.ID)
		if err != nil {
			return err
		}
		pin, _ := os.VolumeNode(ctx, svc.ID, env.ID)
		for n := range got {
			nodes[n] = true
		}
		if !keep[svc.ID] && (svc.HasOwnVolumes() || pin != "") {
			for n := range o.volumeNodes(ctx, got) {
				volNodes[n] = true
				if err := o.queueCleanup(n, cleanupItem{kind: core.RemoveVolumesKind, org: orgID, svc: svc.ID, env: env.ID}); err != nil {
					return fmt.Errorf("persist preview volume cleanup: %w", err)
				}
			}
		}
	}
	for n := range nodes {
		if err := o.queueCleanup(n, cleanupItem{kind: core.RemoveNetworkKind, org: orgID, env: env.ID}); err != nil {
			return fmt.Errorf("persist preview network cleanup: %w", err)
		}
	}
	if setDeleted != nil {
		if err := setDeleted(ctx); err != nil {
			return err // still alive (e.g. reopened meanwhile): the queued removals wait, then lapse
		}
	}
	stopErr := o.StopEnvironment(ctx, orgID, envID)
	for _, svc := range svcs {
		if svc.Kind == core.ServiceKindStatic {
			o.cleanupStaticBundles(ctx, os, svc.ID, env.ID, nil)
		}
		if keep[svc.ID] {
			continue
		}
		// The pin goes with the volumes: a reopened preview starts on new ones, anywhere.
		if err := os.SetVolumeNode(ctx, svc.ID, env.ID, ""); err != nil && !errors.Is(err, core.ErrNotFound) {
			o.log.Warn("release the volume pin of a closed preview", "environment", env.ID, "err", err)
		}
	}
	for n := range nodes {
		if o.connected(n) {
			o.flushCleanup(n)
		}
	}
	o.flushInBackground(volNodes, nodes)
	return stopErr
}

// NodeRemoved takes a removed node out of everything: its containers are stopped while it is
// still connected (it leaves the platform; data volumes stay on the machine), every instance
// row on it becomes stopped (so nothing waits for it: routes, a stateful service's single-copy
// guard, external port holds), its cleanup queue is dropped, and the services that ran there
// are redeployed elsewhere. Wire it as agentsrv.Hooks.OnNodeRemoved (it runs before the agent
// is disconnected and the row deleted).
func (o *Orchestrator) NodeRemoved(ctx context.Context, nodeID string) {
	o.cancelFailover(nodeID)
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Error("node removal: load instances", "node", nodeID, "err", err)
		return
	}
	var on []core.Instance
	for _, i := range live {
		if i.NodeID == nodeID {
			on = append(on, i)
		}
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	for _, i := range on {
		os := o.store.Org(i.OrgID)
		_ = os.UpdateInstanceRouting(sctx, i.ID, "", core.InstanceDraining, 0)
	}
	if len(on) > 0 {
		if err := o.refresh(sctx); err != nil {
			o.log.Warn("node removal: routes", "node", nodeID, "err", err)
		}
	}
	if o.connected(nodeID) {
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for _, i := range on {
			o.unkeep(i.ID)
			wg.Add(1)
			go func(i core.Instance) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				_ = o.removeInstance(i, 10, core.InstanceStopped)
			}(i)
		}
		wg.Wait()
	}
	for _, i := range on {
		o.unkeep(i.ID)
		// Stopped whether or not the node answered: it is gone, nothing waits for it.
		_ = o.store.Org(i.OrgID).UpdateInstanceRouting(sctx, i.ID, "", core.InstanceStopped, 0)
	}
	o.dropNode(nodeID)
	if len(on) > 0 {
		if err := o.refresh(sctx); err != nil {
			o.log.Warn("node removal: routes", "node", nodeID, "err", err)
		}
	}
	o.queueMoves(ctx, on, nodeID, "which is being removed")
}

// recoverTeardowns finishes deletes a crash interrupted (tombstones), and stops what still runs
// in closed or sleeping previews and of paused services. Run calls it at startup.
func (o *Orchestrator) recoverTeardowns(ctx context.Context) {
	sys := o.store.System()
	if pairs, err := sys.DeletingProjects(ctx); err == nil {
		for _, p := range pairs {
			o.log.Info("finishing an interrupted project delete", "org", p[0], "project", p[1])
			if _, err := o.DeleteProject(ctx, p[0], p[1]); err != nil && !errors.Is(err, core.ErrNotFound) {
				o.log.Warn("finish a project delete", "project", p[1], "err", err)
			}
		}
	} else {
		o.log.Warn("list interrupted project deletes", "err", err)
	}
	if pairs, err := sys.DeletingServices(ctx); err == nil {
		for _, p := range pairs {
			o.log.Info("finishing an interrupted service delete", "org", p[0], "service", p[1])
			if _, err := o.DeleteService(ctx, p[0], p[1]); err != nil && !errors.Is(err, core.ErrNotFound) {
				o.log.Warn("finish a service delete", "service", p[1], "err", err)
			}
		}
	} else {
		o.log.Warn("list interrupted service deletes", "err", err)
	}
	o.sweepTornDown(ctx, "")
}

// sweepTornDown stops live instances (on nodeID, or everywhere for "") of closed or sleeping
// previews that nothing is stopping: what a crash between the status change and the stop
// leaves. A closed preview also gets its data removals queued (again; they are idempotent).
func (o *Orchestrator) sweepTornDown(ctx context.Context, nodeID string) {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return
	}
	type key struct{ org, env string }
	seen := map[key]bool{}
	o.sweepPaused(ctx, live, nodeID)
	o.sweepSleeping(ctx, live, nodeID)
	for _, i := range live {
		k := key{i.OrgID, i.EnvironmentID}
		if nodeID != "" && i.NodeID != nodeID || seen[k] {
			continue
		}
		seen[k] = true
		o.mu.Lock()
		busy := o.held["|"+i.EnvironmentID] > 0 || o.active[i.ServiceID+"|"+i.EnvironmentID] != nil
		o.mu.Unlock()
		if busy {
			continue
		}
		env, err := o.store.Org(i.OrgID).Environment(ctx, i.EnvironmentID)
		if err != nil {
			continue
		}
		switch env.Status {
		case core.EnvDeleted:
			o.log.Info("finishing the teardown of a closed preview", "environment", env.ID)
			if err := o.TeardownEnvironment(ctx, i.OrgID, env.ID, nil); err != nil {
				o.log.Warn("finish a preview teardown", "environment", env.ID, "err", err)
			}
		case core.EnvSleeping:
			o.log.Info("stopping what still runs in a sleeping preview", "environment", env.ID)
			if err := o.StopEnvironment(ctx, i.OrgID, env.ID); err != nil {
				o.log.Warn("stop a sleeping preview", "environment", env.ID, "err", err)
			}
		}
	}
}
