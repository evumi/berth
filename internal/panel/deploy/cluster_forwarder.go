package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Forwarder mode (ARCHITECTURE §11 "Agent forwarder"): agents that advertise Hello.db_forwarder
// follow a replicated Redis/Valkey's master themselves (ProxiedService.redis), so its HAProxy
// proxies are only needed by containers that still resolve the slug through Docker aliases
// (created before the agent resolver) and by agents without the forwarder. While neither exists
// in the environment the database runs without proxies; its external TLS port, if any, is served
// by the dataplane of the external-port node (§14), which therefore must have one too.
//
// Deployments decide it in ensureProxies; forwarderPass retires proxies left over once the
// condition holds and, when it stops holding (an agent rolled back), queues one redeploy of the
// database so its proxies come back.

const (
	// forwarderSyncTimeout bounds pushing the routes to the environment's nodes before relying on
	// them.
	forwarderSyncTimeout = 30 * time.Second
	// forwarderRestoreBackoff spaces redeploys the pass queues for one database.
	forwarderRestoreBackoff = 10 * time.Minute
	// maxProxyRestores bounds the restore redeploys the pass queues for one database in a row
	// without its proxies coming back (as maxFailoverReplacements does for failover): each one
	// restarts the members, and one that keeps failing needs the owner (its events say why).
	maxProxyRestores = 3
)

// forwarderSource is what the orchestrator learns about the agents' forwarders. The production
// Router (eastwest.Router) provides it; without one every Redis keeps its HAProxy proxies.
type forwarderSource interface {
	// SupportsDBForwarder: the node's agent forwards and the pushed routes carry probe credentials.
	SupportsDBForwarder(nodeID string) bool
	// LegacyResolvers is the node's latest Heartbeat.legacy_resolvers (known false: not reported yet).
	LegacyResolvers(nodeID string) ([]*agentpb.LegacyResolverEnv, bool)
	// SyncEastWest pushes the nodes' east-west sets now.
	SyncEastWest(ctx context.Context, nodes []string) error
}

// Optional parts of a forwarderSource (eastwest.Router has them).
type (
	// externalTLSSource: the node's dataplane serves external TLS ports.
	externalTLSSource interface {
		SupportsExternalTLS(nodeID string) bool
	}
	// dataplaneHealthSource: the node's dataplane does not answer right now.
	dataplaneHealthSource interface {
		DataplaneDown(nodeID string) bool
	}
)

// supportsExternalTLS reports whether nodeID's dataplane serves external TLS ports.
func (o *Orchestrator) supportsExternalTLS(nodeID string) bool {
	x, ok := o.forwarders().(externalTLSSource)
	return ok && x.SupportsExternalTLS(nodeID)
}

func (o *Orchestrator) forwarders() forwarderSource {
	f, _ := o.router.(forwarderSource)
	return f
}

type fwMode int

const (
	fwOff     fwMode = iota // some node needs the proxies
	fwPending               // not known yet: a node is away or has not reported its containers
	fwOn
)

// forwarderState is the background pass's memory.
type forwarderState struct {
	mu       sync.Mutex
	extOnly  map[string]bool      // proxy instance -> a legacy external-only proxy (fixed per instance)
	restored map[string]time.Time // service|environment -> when a redeploy was queued to restore proxies
	// restoreDep: service|environment -> the deployment queued to restore them (retried when it
	// failed).
	restoreDep map[string]string
	// restoreFails: service|environment -> restore redeploys that ended without the proxies
	// back; reset once they are.
	restoreFails map[string]int
}

// proxyRestore reports whether depID is a redeploy the pass queued to restore proxies: it runs
// in keep mode (cluster.keep), so the deployment regions neither refuse nor move anything and
// the proxies return to the members' nodes. Lost on a panel restart; the deployment then runs
// as an ordinary one and the next pass retries in keep mode if that fails.
func (o *Orchestrator) proxyRestore(depID string) bool {
	o.fw.mu.Lock()
	defer o.fw.mu.Unlock()
	for _, id := range o.fw.restoreDep {
		if id == depID {
			return true
		}
	}
	return false
}

// usesForwarder: databases whose clients the agents' forwarders can carry.
func usesForwarder(svc *core.Service) bool {
	return databases.Replicated(svc) && svc.Source.DatabaseKind == "redis"
}

// forwarderMode decides whether the replicated Redis svc can run in envID without HAProxy
// proxies: every node that runs an instance of the environment (and every node in also: the
// database's member nodes) is connected with Hello.db_forwarder, and no node reports a container
// of the environment created before the agent resolver other than the database's own instances.
// It returns those nodes, and why not.
func (o *Orchestrator) forwarderMode(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, also []string) (fwMode, string, []string) {
	f := o.forwarders()
	if f == nil || !usesForwarder(svc) {
		return fwOff, "", nil
	}
	nodes := map[string]bool{}
	for _, n := range also {
		if n != "" {
			nodes[n] = true
		}
	}
	own := map[string]bool{}
	add := func(insts []core.Instance, mine bool) {
		for _, i := range insts {
			if mine {
				own[i.ID] = true
			}
			if i.State != core.InstanceStopped && i.State != core.InstanceFailed && i.NodeID != "" {
				nodes[i.NodeID] = true
			}
		}
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return fwPending, "the database's instances could not be loaded", nil
	}
	add(insts, true)
	services, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return fwPending, "the environment's services could not be loaded", nil
	}
	for _, sv := range services {
		if sv.ID == svc.ID {
			continue
		}
		insts, err := os.ServiceInstances(ctx, sv.ID, envID)
		if err != nil {
			return fwPending, "the environment's instances could not be loaded", nil
		}
		add(insts, false)
	}
	// The external TLS port moves into the dataplane of its node; an agent whose forwarder
	// cannot serve it keeps the database on HAProxy proxies (one of them publishes it).
	extNode, extAny := "", false
	if env, err := os.Environment(ctx, envID); err == nil && env.Kind == core.EnvProduction {
		if a, err := os.ExternalAccess(ctx, svc.ID); err == nil && a.Enabled {
			// Not placed yet: the port lands on one of the database's nodes, so all must serve it.
			extNode, extAny = a.NodeID, a.NodeID == ""
			if a.NodeID != "" {
				nodes[a.NodeID] = true
			}
		}
	}
	dp, _ := f.(dataplaneHealthSource)
	list := slices.Sorted(maps.Keys(nodes))
	pending := ""
	for _, n := range list {
		if !o.connected(n) {
			pending = "node " + n + " is not connected"
			continue
		}
		if !f.SupportsDBForwarder(n) {
			return fwOff, fmt.Sprintf("the agent on node %s does not forward databases itself", n), list
		}
		if (n == extNode || extAny) && !o.supportsExternalTLS(n) {
			return fwOff, fmt.Sprintf("the agent on node %s cannot serve the database's external TLS port itself (upgrade it)", n), list
		}
		if dp != nil && dp.DataplaneDown(n) {
			// Nothing moves onto a dataplane that does not answer; nothing moves off it either.
			pending = "the dataplane on node " + n + " is not answering"
			continue
		}
		legacy, known := f.LegacyResolvers(n)
		if !known {
			pending = "node " + n + " has not reported its containers yet"
			continue
		}
		for _, l := range legacy {
			if !strings.EqualFold(l.GetEnvId(), envID) {
				continue
			}
			foreign := int(l.GetContainers()) > len(l.GetInstanceIds())
			for _, id := range l.GetInstanceIds() {
				if !foreign && !own[id] {
					// A member this deployment just replaced is no longer running in the store,
					// while the heartbeat (up to an interval old) still lists its container.
					i, err := os.Instance(ctx, id)
					foreign = err != nil || i.ServiceID != svc.ID || i.EnvironmentID != envID
				}
			}
			if foreign {
				return fwOff, fmt.Sprintf("node %s runs %d container(s) of this environment that still reach it through the HAProxy proxies; redeploy them to move them to the agent resolver", n, l.GetContainers()), list
			}
		}
	}
	if pending != "" {
		return fwPending, pending, list
	}
	return fwOn, "", list
}

// useForwarder decides a Redis deployment's mode and, for forwarder mode, prepares it: every
// running member gets the probe user and every node of the environment the redis route. Any
// failure keeps the proxies.
func (c *cluster) useForwarder(ctx context.Context) bool {
	r := c.r
	if c.kind != "redis" || r.o.forwarders() == nil {
		return false
	}
	var also []string
	for _, m := range c.members {
		also = append(also, m.NodeID)
	}
	mode, why, nodes := r.o.forwarderMode(ctx, r.os, r.svc, r.env.ID, also)
	if mode != fwOn {
		if len(c.proxies) == 0 && why != "" {
			r.event(ctx, "", "The database is reached through HAProxy proxies: "+why+".")
		}
		return false
	}
	if err := r.o.prepareForwarder(ctx, r.svc, c.runningMembers(), nodes); err != nil {
		r.event(ctx, "", "Warning: the agents' forwarders could not be prepared, so the database keeps its HAProxy proxies: "+r.red.String(humanize(err)))
		return false
	}
	return true
}

func (c *cluster) runningMembers() []*core.Instance {
	var out []*core.Instance
	for _, o := range c.ordinals() {
		if i := c.inst[o]; i != nil {
			out = append(out, i)
		}
	}
	return out
}

// prepareForwarder creates the probe user on running Redis members that may predate it (Valkey
// members get it from the capabilities reconcile) and pushes the routes to nodes.
func (o *Orchestrator) prepareForwarder(ctx context.Context, svc *core.Service, members []*core.Instance, nodes []string) error {
	if svc.Platform != core.PlatformValkey {
		for _, i := range members {
			if i.ContainerID == "" {
				continue
			}
			if _, err := o.memberControl(ctx, "redis", i, "probe_user", "", nil); err != nil {
				return fmt.Errorf("the probe user on member %d: %w", i.Member, err)
			}
		}
	}
	sctx, cancel := context.WithTimeout(ctx, forwarderSyncTimeout)
	defer cancel()
	if err := o.forwarders().SyncEastWest(sctx, nodes); err != nil {
		return fmt.Errorf("the east-west routes: %w", err)
	}
	return nil
}

// forwarderNote replaces the switchover note while the agents follow the primary.
const forwarderNote = "Redis pauses writes until the target has caught up; the agents' forwarders follow the new primary and close the old primary's connections, and a write still waiting when the switch happens is answered READONLY (it was not executed)."

// forwarderLoop runs forwarderPass every ForwarderInterval.
func (o *Orchestrator) forwarderLoop(ctx context.Context) {
	if o.cfg.ForwarderInterval < 0 || o.forwarders() == nil {
		return
	}
	t := time.NewTicker(o.cfg.ForwarderInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		o.forwarderPass(ctx)
	}
}

// forwarderPass reconciles every replicated Redis with its mode outside deployments.
func (o *Orchestrator) forwarderPass(ctx context.Context) {
	if o.forwarders() == nil {
		return
	}
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Warn("redis forwarder pass: load instances", "err", err)
		return
	}
	o.fw.mu.Lock()
	for id := range o.fw.extOnly {
		if !slices.ContainsFunc(live, func(i core.Instance) bool { return i.ID == id }) {
			delete(o.fw.extOnly, id)
		}
	}
	o.fw.mu.Unlock()
	for _, k := range replicatedClusters(ctx, o, live, "redis", func(core.Instance) bool { return true }) {
		ms, err := k.os.DBMembers(ctx, k.svc.ID, k.env)
		if err != nil || len(ms) == 0 {
			continue
		}
		var also []string
		for _, m := range ms {
			also = append(also, m.NodeID)
		}
		mode, why, nodes := o.forwarderMode(ctx, k.os, k.svc, k.env, also)
		switch mode {
		case fwOn:
			if err := o.retireForwardedProxies(ctx, k, nodes); err != nil {
				o.log.Warn("redis forwarder pass: proxies not retired", "service", k.svc.ID, "environment", k.env, "err", err)
			}
		case fwOff:
			o.restoreProxies(ctx, k, why)
		}
	}
}

// healthyProxies are the routed proxies of k.
func healthyProxies(ctx context.Context, k redisTarget) ([]core.Instance, []core.Instance, error) {
	insts, err := k.os.ServiceInstances(ctx, k.svc.ID, k.env)
	if err != nil {
		return nil, nil, err
	}
	var proxies, members []core.Instance
	for _, i := range insts {
		if i.State != core.InstanceHealthy {
			continue
		}
		if i.Member == databases.ProxyMember {
			proxies = append(proxies, i)
		} else {
			members = append(members, i)
		}
	}
	return proxies, members, nil
}

// retireForwardedProxies drains and stops the proxies of k that forwarder mode no longer needs,
// the one publishing the external port included: the dataplane of its node serves that port once
// the proxy has stopped (forwarderMode checked it can). It holds the deployment slot, like a
// failover.
func (o *Orchestrator) retireForwardedProxies(ctx context.Context, k redisTarget, nodes []string) error {
	proxies, _, err := healthyProxies(ctx, k)
	if err != nil || len(proxies) == 0 {
		return err
	}
	ctx, release, _ := o.claimRecovery(ctx, k.any)
	if release == nil {
		return nil // a deployment runs; it decides itself
	}
	defer release()
	// Reload under the slot: a deployment may have finished meanwhile.
	proxies, members, err := healthyProxies(ctx, k)
	if err != nil {
		return err
	}
	holds, err := k.os.ExternalHolds(ctx, k.svc.ID)
	if err != nil {
		return err
	}
	retire := proxies
	var extNodes []string
	for _, p := range proxies {
		if slices.ContainsFunc(holds, func(h store.ExternalHold) bool { return h.InstanceID == p.ID }) {
			extNodes = append(extNodes, p.NodeID)
		}
	}
	if len(retire) == 0 {
		return nil
	}
	var running []*core.Instance
	for i := range members {
		running = append(running, &members[i])
	}
	if err := o.prepareForwarder(ctx, k.svc, running, nodes); err != nil {
		return err
	}
	for i := range retire {
		if err := k.os.UpdateInstanceRouting(ctx, retire[i].ID, core.InstanceHealthy, core.InstanceDraining, 0); err != nil {
			if errors.Is(err, core.ErrConflict) {
				retire[i].ID = "" // changed meanwhile: someone else handles it
				continue
			}
			return err
		}
		retire[i].State, retire[i].Weight = core.InstanceDraining, 0
	}
	if err := o.refresh(ctx); err != nil {
		o.log.Warn("redis forwarder pass: routes after draining proxies", "service", k.svc.ID, "err", err)
	}
	o.backendsChangedWait(ctx, k.os, k.svc, k.env, time.Duration(k.svc.DrainSecs)*time.Second)
	n := 0
	for _, p := range retire {
		if p.ID == "" {
			continue
		}
		o.stopInstance(context.WithoutCancel(ctx), k.os, p, k.svc.StopGrace, core.InstanceStopped)
		n++
	}
	if len(extNodes) > 0 {
		// The port is free: the node's dataplane opens it now rather than at the next sync.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forwarderSyncTimeout)
		if err := o.forwarders().SyncEastWest(sctx, extNodes); err != nil {
			o.log.Warn("redis forwarder: the external TLS port did not move to the dataplane yet; the next sync retries", "service", k.svc.ID, "err", err)
		}
		cancel()
	}
	o.log.Info("redis forwarder: retired database proxies; clients reconnect once through the agent forwarder",
		"service", k.svc.ID, "environment", k.env, "proxies", n)
	return nil
}

// restoreProxies queues one redeploy of a Redis that runs without a proxy carrying its slug
// while forwarder mode does not hold (an agent was rolled back), so the deployment starts its
// proxies again. It goes by what runs, not by who queued the last deployment: once no
// deployment is queued or running (whatever the last one ended as), at most once per
// forwarderRestoreBackoff and maxProxyRestores times in a row.
func (o *Orchestrator) restoreProxies(ctx context.Context, k redisTarget, why string) {
	key := k.svc.ID + "|" + k.env
	proxies, _, err := healthyProxies(ctx, k)
	if err != nil {
		return
	}
	for _, p := range proxies {
		if !o.externalOnly(ctx, p) {
			o.fw.mu.Lock()
			delete(o.fw.restoreFails, key) // the slug has a proxy again
			o.fw.mu.Unlock()
			return
		}
	}
	deps, err := k.os.Deployments(ctx, k.svc.ID, k.env, 1)
	if err != nil || len(deps) == 0 {
		return
	}
	if !deps[0].Status.Terminal() {
		return // a deployment is queued or runs: it starts the proxies, or the next pass looks again
	}
	now := o.cfg.Now()
	o.fw.mu.Lock()
	if last, ok := o.fw.restored[key]; ok && now.Sub(last) < forwarderRestoreBackoff {
		o.fw.mu.Unlock()
		return
	}
	if o.fw.restoreDep[key] == deps[0].ID {
		// The redeploy this pass queued ended and the proxies are still missing.
		if o.fw.restoreFails == nil {
			o.fw.restoreFails = map[string]int{}
		}
		o.fw.restoreFails[key]++
		delete(o.fw.restoreDep, key)
		if o.fw.restoreFails[key] == maxProxyRestores {
			o.log.Error("redis forwarder: the database proxies did not come back after repeated redeploys; legacy consumers stay without them until a deployment succeeds",
				"service", k.svc.ID, "environment", k.env, "attempts", maxProxyRestores, "last_deployment", deps[0].ID)
		}
	}
	if o.fw.restoreFails[key] >= maxProxyRestores {
		o.fw.mu.Unlock()
		return
	}
	if o.fw.restored == nil {
		o.fw.restored = map[string]time.Time{}
	}
	o.fw.restored[key] = now
	o.fw.mu.Unlock()
	d, err := o.queueClusterDeploy(ctx, k.os, k.svc, k.env)
	if err != nil {
		o.log.Warn("redis forwarder: could not queue a redeploy to restore the proxies", "service", k.svc.ID, "err", err)
		return
	}
	o.fw.mu.Lock()
	if o.fw.restoreDep == nil {
		o.fw.restoreDep = map[string]string{}
	}
	o.fw.restoreDep[key] = d.ID
	o.fw.mu.Unlock()
	_ = k.os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: now, Status: core.DeployQueued,
		Message: "Queued to start the database proxies again: " + why + ". Members outside the deployment regions restart where they are; a later deployment moves them."})
	o.log.Warn("redis forwarder: queued a redeploy to restore the database proxies", "service", k.svc.ID, "environment", k.env, "deployment", d.ID, "reason", why)
	o.Kick()
}

// externalOnly reports whether a running proxy is an external-only proxy that an earlier panel
// of the forwarder started (its configuration version ends in " external"; it does not carry
// the slug). Unreadable counts as an ordinary proxy and is asked again next time.
func (o *Orchestrator) externalOnly(ctx context.Context, p core.Instance) bool {
	o.fw.mu.Lock()
	v, ok := o.fw.extOnly[p.ID]
	o.fw.mu.Unlock()
	if ok {
		return v
	}
	res, err := o.memberControl(ctx, "redis", &p, "proxy_config", "", nil)
	if err != nil {
		return false
	}
	v = strings.HasSuffix(res.GetPosition(), " external")
	o.fw.mu.Lock()
	if o.fw.extOnly == nil {
		o.fw.extOnly = map[string]bool{}
	}
	o.fw.extOnly[p.ID] = v
	o.fw.mu.Unlock()
	return v
}

// SyncExternalListener pushes the east-west sets of nodes when the dataplane serves (or served)
// the replicated Redis's external TLS port: no live container of it publishes the port and the
// node's dataplane can serve one (api.ExternalListeners). The nodes' sets then carry the saved
// setting; a node that cannot be told is an error (the API falls back to a redeploy).
func (o *Orchestrator) SyncExternalListener(ctx context.Context, orgID, serviceID string, nodes []string) (bool, error) {
	f := o.forwarders()
	if f == nil {
		return false, nil
	}
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil || !usesForwarder(svc) {
		return false, err
	}
	holds, err := os.ExternalHolds(ctx, serviceID)
	if err != nil || len(holds) > 0 {
		return false, err
	}
	var push []string
	for _, n := range nodes {
		if n != "" && !slices.Contains(push, n) && o.supportsExternalTLS(n) {
			push = append(push, n)
		}
	}
	if len(push) == 0 {
		return false, nil
	}
	return true, f.SyncEastWest(ctx, push)
}
