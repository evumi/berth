package deploy

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Containers that went down with their container engine. Docker stops every container when it
// stops, and those it finds running after it was killed; the on-failure policy brings none of
// them back. The agent stays connected to the panel meanwhile, so no Hello tells. It reports
// them with ContainerEvent.missed once the engine is back, and the panel starts them at once. It
// says separately which containers an operator stopped (stopped_outside).

// recoveryCause is why an instance is started again; only a crash counts against the budget.
type recoveryCause int

const (
	causeCrash recoveryCause = iota
	causeCleanExit
	causeEngine
)

// memberBatchDelay collects the members of the databases that a node reports one by one.
const memberBatchDelay = 2 * time.Second

const stoppedOutsideReason = "Stopped outside Berth (docker stop or podman stop). It is not started again automatically; redeploy the service to start it."

// noteStoppedOutside keeps an instance down that an operator stopped, and says so once.
func (o *Orchestrator) noteStoppedOutside(ctx context.Context, i core.Instance, containerID string) {
	o.stoppedOutside(i.NodeID, i.ID, containerID)
	if i.HealthReason == stoppedOutsideReason {
		return // recorded before: the panel restarted, or the agent reported it again
	}
	os := o.store.Org(i.OrgID)
	o.setHealthReason(ctx, os, &i, stoppedOutsideReason)
	o.event(ctx, os, i.DeploymentID, "", fmt.Sprintf(
		"Instance %s was stopped outside Berth (docker stop or podman stop). It is not started again automatically; redeploy the service to start it.", i.ID))
}

// recoverAfterEngine starts an instance again that the agent found exited. Everything that
// decides whether it should run is checked by the attempt itself (recoverableRun).
func (o *Orchestrator) recoverAfterEngine(ctx context.Context, i core.Instance, ev *agentpb.ContainerEvent) {
	if i.State != core.InstanceHealthy {
		return // a deployment, drain or stop of the instance is under way and settles it
	}
	o.log.Info("instance found stopped after its container engine came back", "node", i.NodeID, "instance", i.ID, "exit_code", ev.GetExitCode())
	o.pruneStaleRecoveries(ctx, i.ID)
	x := exitedInstance{i, ev.GetContainerId()}
	if !o.replicatedCluster(ctx, i) {
		o.scheduleRecoveryOf(i, i.NodeID, x.container, 0, causeEngine)
		return
	}
	// The proxies must run before the redeploy of the members (recoverExitedMembers), so the
	// node's whole report is handled together.
	o.recoverMu.Lock()
	if o.exitedMembers == nil {
		o.exitedMembers = map[string][]exitedInstance{}
	}
	first := len(o.exitedMembers[i.NodeID]) == 0
	o.exitedMembers[i.NodeID] = append(o.exitedMembers[i.NodeID], x)
	o.recoverMu.Unlock()
	if !first {
		return
	}
	o.bg.Go(func() {
		err := o.cfg.Sleep(o.runCtx, memberBatchDelay)
		o.recoverMu.Lock()
		batch := o.exitedMembers[i.NodeID]
		delete(o.exitedMembers, i.NodeID)
		o.recoverMu.Unlock()
		if err != nil {
			return
		}
		node, err := o.store.System().Node(o.runCtx, i.NodeID)
		if err != nil {
			o.log.Warn("recover database members: load node", "node", i.NodeID, "err", err)
			return
		}
		o.recoverExitedMembers(o.runCtx, *node, batch)
	})
}

// exitedInstance is an instance and its container, which the node reports as exited.
type exitedInstance struct {
	core.Instance
	container string
}

// recoverExitedMembers brings back the parts of databases with automatic failover
// (replicatedCluster) that a node reports as exited. A cluster's proxy holds no data and follows
// the primary: it is started in place, and first, because the redeploy of the members keeps
// proxies and expects them to run.
func (o *Orchestrator) recoverExitedMembers(ctx context.Context, node core.Node, exited []exitedInstance) {
	var members []core.Instance
	for _, x := range exited {
		if o.isStoppedOutside(x.ID, x.container) {
			continue
		}
		if x.Member == databases.ProxyMember {
			o.recoverProxy(ctx, x.Instance, x.container)
		} else {
			members = append(members, x.Instance)
		}
	}
	o.queueClusterRestarts(ctx, node, members)
}

func (o *Orchestrator) isStoppedOutside(instID, containerID string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	return r != nil && r.container == containerID && r.stopped
}

// deploymentPending reports a deployment of the instance's service that may still fail and
// leave the instance serving, so a recovery it blocked has to be tried again.
func (o *Orchestrator) deploymentPending(ctx context.Context, os store.OrgStore, i core.Instance) bool {
	o.mu.Lock()
	busy := o.active[i.ServiceID+"|"+i.EnvironmentID] != nil || o.heldLocked(i.ServiceID, i.EnvironmentID)
	o.mu.Unlock()
	if !busy {
		ds, err := os.Deployments(ctx, i.ServiceID, i.EnvironmentID, 20)
		busy = err == nil && slices.ContainsFunc(ds, func(d core.Deployment) bool { return d.InProgress() })
	}
	if !busy {
		return false
	}
	cur, err := os.Instance(ctx, i.ID)
	return err == nil && cur.State == core.InstanceHealthy
}
