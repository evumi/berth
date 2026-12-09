package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// HoldQuiesce pauses deployments for one service environment, drains routes, and stops all
// running containers so a consistent ("quiesce") volume backup can stream untouched data.
// The returned resume function is idempotent: it releases the deployment hold and queues a
// restart using the previous live image when the service had running instances.
func (o *Orchestrator) HoldQuiesce(ctx context.Context, orgID, serviceID, envID, reason string) (func(context.Context) error, error) {
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc.Deleting {
		return nil, fmt.Errorf("service %s is being deleted: %w", svc.ID, core.ErrNotFound)
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != svc.ProjectID {
		return nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	if reason == "" {
		reason = "quiescing service for volume backup"
	}

	var releaseOnce sync.Once
	releaseHold := o.stopRuns(ctx, serviceID+"|"+envID, errors.New(reason))
	release := func() { releaseOnce.Do(releaseHold) }

	o.cancelQueuedFor(ctx, os, serviceID, envID)

	// Reload service after cancelling any in-flight deployment.
	svc, err = os.Service(ctx, serviceID)
	if err != nil || svc.Deleting {
		release()
		return nil, fmt.Errorf("service %s is no longer available: %w", serviceID, core.ErrNotFound)
	}
	// The services that mount its volumes write to them too.
	resumeFollowers, err := o.holdFollowers(ctx, os, svc, envID, reason, false)
	if err != nil {
		release()
		return nil, err
	}

	hadLive, stoppedAny, err := o.stopServiceInstances(ctx, os, svc, envID, false)
	if err != nil {
		resumeFollowers(ctx)
		release()
		if stoppedAny && !svc.Paused && env.Status == core.EnvActive {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
			_, _ = o.queueOffline(rctx, &offlineJob{org: orgID, env: envID, svc: svc}, "to restart the service after quiesce failed")
			cancel()
		}
		return nil, err
	}

	var resumeOnce sync.Once
	var resumeErr error
	resume := func(rctx context.Context) error {
		resumeOnce.Do(func() {
			defer resumeFollowers(rctx) // after the owner's restart is queued
			defer release()
			if !hadLive {
				return
			}
			cctx, cancel := context.WithTimeout(context.WithoutCancel(rctx), o.cfg.RouteTimeout)
			defer cancel()
			fresh, ferr := os.Service(cctx, serviceID)
			if ferr != nil || fresh.Deleting || fresh.Paused {
				return
			}
			fenv, eerr := os.Environment(cctx, envID)
			if eerr != nil || fenv.Status != core.EnvActive {
				return
			}
			if _, qerr := o.queueOffline(cctx, &offlineJob{org: orgID, env: envID, svc: fresh}, "to restart the service after a quiesced volume backup"); qerr != nil {
				resumeErr = qerr
			}
		})
		return resumeErr
	}
	return resume, nil
}

// SwapVolumeGeneration atomically switches a service environment to a newly restored volume
// generation (Blue-Green Volume Swap) and restarts the service against it. Previous generation
// volumes are preserved on disk for manual rollback. If the new generation fails to become
// healthy, the generation (and volume node pin, when moved) is rolled back automatically.
//
// When targetNodeID differs from the previous volume pin (cross-node disaster recovery), any
// instances still recorded on an unreachable old node are drained, detached from the active
// deployment guard, and queued for container removal if that node ever reconnects.
func (o *Orchestrator) SwapVolumeGeneration(ctx context.Context, orgID, serviceID, envID string, newGen int, targetNodeID, by string) error {
	if newGen <= 0 {
		return fmt.Errorf("new volume generation must be positive: %w", core.ErrInvalid)
	}
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if svc.Deleting {
		return fmt.Errorf("service %s is being deleted: %w", svc.ID, core.ErrNotFound)
	}
	if len(svc.Volumes) == 0 {
		return fmt.Errorf("service %s has no volumes: %w", svc.ID, core.ErrInvalid)
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if env.ProjectID != svc.ProjectID {
		return fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}

	var targetNode *core.Node
	if targetNodeID != "" {
		n, err := o.store.System().Node(ctx, targetNodeID)
		if err != nil {
			return fmt.Errorf("target node %s: %w", targetNodeID, err)
		}
		if !n.Worker || n.Cordoned || n.Status != core.NodeOnline || n.OfflineState != core.NodeInService || !o.connected(n.ID) {
			return fmt.Errorf("target node %s is not an online, schedulable worker: %w", nodeName(*n), core.ErrConflict)
		}
		if len(svc.DeploymentRegions) > 0 && !core.InRegions(n.Region, svc.DeploymentRegions) && n.Region == "" {
			return fmt.Errorf("target node %s has no region, and the service is restricted to deployment regions: %w", n.ID, core.ErrConflict)
		}
		targetNode = n
	}

	var releaseOnce sync.Once
	releaseHold := o.stopRuns(ctx, serviceID+"|"+envID, errors.New("switching service to restored volume generation"))
	release := func() { releaseOnce.Do(releaseHold) }
	defer release()

	o.cancelQueuedFor(ctx, os, serviceID, envID)

	svc, err = os.Service(ctx, serviceID)
	if err != nil || svc.Deleting {
		return fmt.Errorf("service %s is no longer available: %w", serviceID, core.ErrNotFound)
	}
	// The services that mount its volumes stop with it and start again once the generation (and
	// node) is settled, so they mount the one the owner ends up on, never the replaced copy.
	resumeFollowers, err := o.holdFollowers(ctx, os, svc, env.ID, "switching the owner of its shared volume to a restored volume generation", targetNodeID != "")
	if err != nil {
		return err
	}
	defer resumeFollowers(context.WithoutCancel(ctx))
	prevGen, err := os.VolumeGeneration(ctx, svc.ID, env.ID)
	if err != nil {
		return fmt.Errorf("load volume generation: %w", err)
	}
	prevPin, err := os.VolumeNode(ctx, svc.ID, env.ID)
	if err != nil {
		return fmt.Errorf("load volume node: %w", err)
	}
	crossNode := targetNodeID != "" && targetNodeID != prevPin
	cleanupNode := targetNodeID
	if cleanupNode == "" {
		cleanupNode = prevPin
	}
	removeFailedGen := func(rctx context.Context) {
		if cleanupNode == "" || !o.connected(cleanupNode) {
			return
		}
		for _, v := range svc.OwnVolumes() {
			name := DockerVolumeNameGen(orgID, svc.ID, env.ID, v.Name, newGen)
			if _, cerr := o.call(rctx, cleanupNode, &agentpb.PanelMessage{
				Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: name}},
			}); cerr != nil {
				o.log.Warn("remove failed restored volume generation", "node", cleanupNode, "volume", name, "err", cerr)
			}
		}
	}

	hadLive, stoppedAny, err := o.stopServiceInstances(ctx, os, svc, env.ID, crossNode)
	if err != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
		removeFailedGen(rctx)
		if stoppedAny && !svc.Paused && env.Status == core.EnvActive && (prevPin == "" || o.connected(prevPin)) {
			release()
			_, _ = o.queueOffline(rctx, &offlineJob{org: orgID, env: env.ID, svc: svc}, "to restart the service after volume swap failed before switching")
		}
		cancel()
		return err
	}

	// Start the service on the new generation when it was running or has a known live deployment
	// (e.g. disaster recovery after the previous node died and instances were gone).
	shouldStart := false
	if !svc.Paused && env.Status == core.EnvActive {
		if hadLive {
			shouldStart = true
		} else if live, lerr := os.LiveDeployment(ctx, svc.ID, env.ID); lerr == nil && live != nil && live.Image != "" {
			shouldStart = true
		} else if svc.Source.Type == core.SourceImage && svc.Source.Image != "" {
			shouldStart = true
		}
	}

	var depID string
	var prevRegions []string
	regionsChanged := false
	if err := o.store.Tx(ctx, func(tx store.Store) error {
		txo := tx.Org(orgID)
		if err := txo.SetVolumeGeneration(ctx, svc.ID, env.ID, newGen); err != nil {
			return err
		}
		if targetNodeID != "" && targetNodeID != prevPin {
			if err := txo.SetVolumeNode(ctx, svc.ID, env.ID, targetNodeID); err != nil {
				return err
			}
			if targetNode != nil && len(svc.DeploymentRegions) > 0 && !core.InRegions(targetNode.Region, svc.DeploymentRegions) {
				if targetNode.Region == "" {
					return fmt.Errorf("target node %s has no region, and the service is restricted to deployment regions: %w", targetNode.ID, core.ErrConflict)
				}
				cur, err := txo.Service(ctx, svc.ID)
				if err != nil {
					return err
				}
				prevRegions = slices.Clone(cur.DeploymentRegions)
				cur.DeploymentRegions = append(slices.Clone(cur.DeploymentRegions), targetNode.Region)
				if err := txo.UpdateService(ctx, cur); err != nil {
					return err
				}
				regionsChanged = true
			}
		}
		if shouldStart {
			d := &core.Deployment{
				ID: newID("dep_"), OrgID: orgID, ProjectID: svc.ProjectID, ServiceID: svc.ID,
				EnvironmentID: env.ID, Status: core.DeployQueued, Trigger: "config",
				CreatedBy: by, CreatedAt: o.cfg.Now(),
			}
			o.keepImage(ctx, txo, d)
			if err := txo.CreateDeployment(ctx, d); err != nil {
				return fmt.Errorf("queue deployment for volume generation %d: %w", newGen, err)
			}
			o.event(ctx, txo, d.ID, core.DeployQueued, fmt.Sprintf("Queued after restoring volume generation %d.", newGen))
			depID = d.ID
		}
		return nil
	}); err != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RouteTimeout)
		removeFailedGen(rctx)
		if stoppedAny && !svc.Paused && env.Status == core.EnvActive && (prevPin == "" || o.connected(prevPin)) {
			release()
			_, _ = o.queueOffline(rctx, &offlineJob{org: orgID, env: env.ID, svc: svc}, "to restart the service after volume generation switch failed")
		}
		cancel()
		return fmt.Errorf("switch volume generation: %w", err)
	}

	release()
	if depID == "" {
		return nil
	}
	o.Kick()

	live, msg, err := o.awaitDeployment(ctx, orgID, depID)
	if err == nil && live {
		return nil
	}
	reason := msg
	if reason == "" && err != nil {
		reason = err.Error()
	}
	if reason == "" {
		reason = "deployment did not become healthy"
	}

	// Roll back to previous generation when the new generation failed to come up.
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RunTimeout)
	defer rcancel()
	var rbOnce sync.Once
	rbReleaseHold := o.stopRuns(rctx, serviceID+"|"+envID, errors.New("rolling back failed volume restore"))
	rbRelease := func() { rbOnce.Do(rbReleaseHold) }
	defer rbRelease()
	o.cancelQueuedFor(rctx, os, serviceID, envID)
	_, _, _ = o.stopServiceInstances(rctx, os, svc, env.ID, true)
	removeFailedGen(rctx)

	rbErr := o.store.Tx(rctx, func(tx store.Store) error {
		txo := tx.Org(orgID)
		if err := txo.SetVolumeGeneration(rctx, svc.ID, env.ID, prevGen); err != nil {
			return err
		}
		if crossNode {
			if err := txo.SetVolumeNode(rctx, svc.ID, env.ID, prevPin); err != nil {
				return err
			}
		}
		if regionsChanged {
			cur, err := txo.Service(rctx, svc.ID)
			if err != nil {
				return err
			}
			cur.DeploymentRegions = prevRegions
			if err := txo.UpdateService(rctx, cur); err != nil {
				return err
			}
		}
		if hadLive && !svc.Paused && env.Status == core.EnvActive && (prevPin == "" || o.connected(prevPin)) {
			d := &core.Deployment{
				ID: newID("dep_"), OrgID: orgID, ProjectID: svc.ProjectID, ServiceID: svc.ID,
				EnvironmentID: env.ID, Status: core.DeployQueued, Trigger: "config",
				CreatedBy: by, CreatedAt: o.cfg.Now(),
			}
			o.keepImage(rctx, txo, d)
			if err := txo.CreateDeployment(rctx, d); err != nil {
				return err
			}
			o.event(rctx, txo, d.ID, core.DeployQueued, fmt.Sprintf("Rolled back to volume generation %d after generation %d failed to start.", prevGen, newGen))
		}
		return nil
	})
	rbRelease()
	o.Kick()
	if rbErr != nil {
		return fmt.Errorf("restored volume generation %d failed (%s), and rollback failed: %w", newGen, reason, rbErr)
	}
	return fmt.Errorf("restored volume generation %d failed (%s); rolled back to generation %d", newGen, reason, prevGen)
}

// stopServiceInstances drains routes and stops every non-terminal instance of svc in envID.
// When allowDeadNodes is true (cross-node DR), instances on unreachable nodes are marked stopped
// and queued for deferred removal without blocking the service's single-copy guard.
func (o *Orchestrator) stopServiceInstances(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, allowDeadNodes bool) (hadLive, stoppedAny bool, retErr error) {
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return false, false, fmt.Errorf("load instances: %w", err)
	}
	var stop []core.Instance
	for _, i := range insts {
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			stop = append(stop, i)
		}
	}
	if len(stop) == 0 {
		if !allowDeadNodes && len(svc.Volumes) > 0 && len(o.pendingCleanup(svc.ID, envID)) > 0 {
			return false, false, errors.New("a previous container still awaits confirmed cleanup")
		}
		return false, false, nil
	}
	hadLive = true

	confirmed := map[string]bool{}
	grace := svc.StopGrace
	if grace <= 0 {
		grace = 10
	}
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

	gone := func(i core.Instance) bool {
		cur, err := os.ServiceInstances(ctx, svc.ID, envID)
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
			return hadLive, stoppedAny, fmt.Errorf("drain instance %s: %w", i.ID, err)
		}
		o.unkeep(i.ID)
	}
	if err := o.refresh(ctx); err != nil {
		if !allowDeadNodes {
			return hadLive, stoppedAny, fmt.Errorf("route withdrawal was not confirmed: %w", err)
		}
		o.log.Warn("volume swap: route refresh warning during cross-node recovery", "service", svc.ID, "err", err)
	}

	for _, i := range stop {
		if retired[i.ID] {
			continue
		}
		if allowDeadNodes && !o.connected(i.NodeID) {
			// Node is unreachable during cross-node recovery: queue deferred container cleanup
			// without owner fencing so the replacement on the healthy target node can start.
			if i.ContainerID != "" {
				_ = o.queueCleanup(i.NodeID, cleanupItem{container: i.ContainerID, org: i.OrgID, instance: i.ID})
			}
			confirmed[i.ID] = true
			stoppedAny = true
			if err := os.UpdateInstanceRouting(ctx, i.ID, core.InstanceDraining, core.InstanceStopped, 0); err != nil && !(errors.Is(err, core.ErrConflict) && gone(i)) {
				return hadLive, stoppedAny, err
			}
			continue
		}
		cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: i.ContainerID, GraceSeconds: int32(grace)}}}
		if i.ContainerID == "" {
			cmd = &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{InstanceId: i.ID}}}
		}
		if _, err := o.call(ctx, i.NodeID, cmd); err != nil {
			return hadLive, stoppedAny, fmt.Errorf("stop container on node %s: %w", i.NodeID, err)
		}
		confirmed[i.ID] = true
		stoppedAny = true
		if err := os.UpdateInstanceRouting(ctx, i.ID, core.InstanceDraining, core.InstanceStopped, 0); err != nil && !(errors.Is(err, core.ErrConflict) && gone(i)) {
			return hadLive, stoppedAny, err
		}
		o.dequeueItem(i.NodeID, cleanupItem{container: i.ContainerID, instance: i.ID})
	}
	if !allowDeadNodes && len(svc.Volumes) > 0 && len(o.pendingCleanup(svc.ID, envID)) > 0 {
		return hadLive, stoppedAny, errors.New("a previous writer still awaits confirmed cleanup")
	}
	return hadLive, stoppedAny, nil
}
