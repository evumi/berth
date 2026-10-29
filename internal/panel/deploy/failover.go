package deploy

// P1 multi-node failover: a node that stays offline longer than Config.OfflineGrace gets its
// services redeployed to the nodes that are still up. Traefik's health checks already drop the
// dead backends in the meantime; the redeploy restores the replica count.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// NodeDisconnected starts the failover timer for a node. Wire it as agentsrv.Hooks.OnDisconnect.
func (o *Orchestrator) NodeDisconnected(nodeID string) {
	if o.cfg.OfflineGrace < 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if t := o.offline[nodeID]; t != nil {
		t.Stop()
	}
	o.offline[nodeID] = time.AfterFunc(o.cfg.OfflineGrace, func() { o.failover(nodeID) })
}

// cancelFailover stops a pending failover (the node came back, or is being removed).
func (o *Orchestrator) cancelFailover(nodeID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if t := o.offline[nodeID]; t != nil {
		t.Stop()
		delete(o.offline, nodeID)
	}
}

func (o *Orchestrator) failover(nodeID string) {
	o.mu.Lock()
	delete(o.offline, nodeID)
	ctx := o.runCtx
	o.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	n, err := o.store.System().Node(ctx, nodeID)
	if err != nil || n.Status == core.NodeOnline {
		return
	}
	// With no other worker the redeploys would only wait in the queue and then rerun on this
	// node once it is back; leave the services alone instead.
	if _, err := o.placer.BuildNode(ctx, scheduler.BuildOpts{NeedWorker: true}); errors.Is(err, scheduler.ErrNoNode) {
		o.log.Warn("node offline but no other worker is online; not moving its services", "node", nodeID)
		return
	}
	o.log.Warn("node offline past the grace period; moving its services", "node", nodeID, "grace", o.cfg.OfflineGrace)
	o.moveOff(ctx, nodeID, "which has been offline for more than "+o.cfg.OfflineGrace.String())
}

// keepImage makes a move redeploy run the version that is live now instead of rebuilding from
// the branch head, when that image can run anywhere (pulled from a registry). Images that exist
// only in one node's Docker store (P0 local builds) are rebuilt, from the live commit (not the
// branch head) so the move does not change the version.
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
