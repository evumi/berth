package deploy

import (
	"cmp"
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
	// DBForwarderState reads the node's connection with its forwarder capabilities
	// (SupportsDBForwarder, SupportsExternalTLS and the agent's reason when it does not
	// forward) in one step. A node that is not connected has unknown capabilities, never
	// "no forwarder".
	DBForwarderState(nodeID string) (connected, forwarder, externalTLS bool, offReason string)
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
// of the environment created before the agent resolver that may dial the database by its name.
// The database's own instances never count, and neither do the members and proxies of the
// environment's other managed databases: a database container never connects to another
// database, and a PgBouncer or ProxySQL proxy is kept across deployments while its configuration
// is current, so it would otherwise hold every replicated Redis next to it on HAProxy for good
// (and two replicated Redis would hold each other there). It returns those nodes, and why not:
// the node, the containers or the agent's own reason, so the deploy event says what to do.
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
	byID := map[string]core.Instance{}
	add := func(insts []core.Instance, mine bool) {
		for _, i := range insts {
			byID[i.ID] = i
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
	svcByID := map[string]*core.Service{}
	for i := range services {
		sv := &services[i]
		svcByID[sv.ID] = sv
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
		name := o.nodeLabel(ctx, n)
		st := o.forwarderState(n)
		if !st.connected {
			// Away: its capabilities are unknown, not "no forwarder".
			pending = "node " + name + " is not connected"
			continue
		}
		if !st.forwarder {
			why := fmt.Sprintf("the agent on node %s does not forward databases itself", name)
			if st.offReason != "" {
				why += " (" + st.offReason + ")"
			} else {
				why += " (it is older than v0.1.13, or it was started with --forwarder off; upgrade it or check its log for \"agent forwarder off\")"
			}
			return fwOff, why, list
		}
		if (n == extNode || extAny) && !st.externalTLS {
			return fwOff, fmt.Sprintf("the agent on node %s cannot serve the database's external TLS port itself (upgrade it)", name), list
		}
		if dp != nil && dp.DataplaneDown(n) {
			// Nothing moves onto a dataplane that does not answer; nothing moves off it either.
			pending = "the dataplane on node " + name + " is not answering"
			continue
		}
		legacy, known := f.LegacyResolvers(n)
		if !known {
			pending = "node " + name + " has not reported its containers yet"
			continue
		}
		for _, l := range legacy {
			if !strings.EqualFold(l.GetEnvId(), envID) {
				continue
			}
			if who := o.legacyConsumers(ctx, os, svc, envID, l, own, byID, svcByID); len(who) > 0 {
				return fwOff, fmt.Sprintf("node %s runs container(s) of this environment created before the agent resolver, which still reach the database through the HAProxy proxies: %s; redeploy (or restart the job of) each of them to move it to the agent resolver", name, strings.Join(who, ", ")), list
			}
		}
	}
	if pending != "" {
		return fwPending, pending, list
	}
	return fwOn, "", list
}

// legacyConsumers names the containers of a node's legacy report that may dial svc by its name:
// not svc's own instances (a member this deployment just replaced is no longer running in the
// store, while the heartbeat, up to an interval old, still lists its container), not another
// managed database's members or proxies, and jobs (berth.job without an instance).
func (o *Orchestrator) legacyConsumers(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, l *agentpb.LegacyResolverEnv, own map[string]bool, byID map[string]core.Instance, svcs map[string]*core.Service) []string {
	var who []string
	counts := map[string]int{}
	var order []string
	note := func(k string) {
		if counts[k] == 0 {
			order = append(order, k)
		}
		counts[k]++
	}
	for _, id := range l.GetInstanceIds() {
		if own[id] {
			continue
		}
		i, ok := byID[id]
		if !ok {
			got, err := os.Instance(ctx, id)
			if err != nil {
				note("a container of instance " + id + " that the panel does not know (remove it on the node)")
				continue
			}
			i = *got
		}
		if i.ServiceID == svc.ID && i.EnvironmentID == envID {
			continue
		}
		sv := svcs[i.ServiceID]
		if sv == nil {
			if got, err := os.Service(ctx, i.ServiceID); err == nil {
				sv = got
			}
		}
		if sv != nil && databases.IsDatabase(sv) {
			continue // another database's member or proxy: it never dials this one
		}
		label := fmt.Sprintf("service %q", i.ServiceID)
		if sv != nil {
			label = fmt.Sprintf("service %q", cmp.Or(sv.Name, sv.Slug, sv.ID))
		}
		note(label)
	}
	for _, job := range l.GetJobIds() {
		note("job run " + job)
	}
	// Agents before LegacyResolverEnv.job_ids list no job ids: the rest are jobs.
	if n := int(l.GetContainers()) - len(l.GetInstanceIds()) - len(l.GetJobIds()); n > 0 {
		who = append(who, fmt.Sprintf("%d job container(s)", n))
	}
	for _, k := range order {
		if counts[k] > 1 {
			who = append(who, fmt.Sprintf("%s (%d instances)", k, counts[k]))
		} else {
			who = append(who, k)
		}
	}
	return who
}

// nodeLabel names a node for events: its name and id.
func (o *Orchestrator) nodeLabel(ctx context.Context, id string) string {
	if n, err := o.store.System().Node(ctx, id); err == nil && n != nil {
		return nodeName(*n)
	}
	return id
}

// nodeForwarder is one node's forwarder capabilities as seen by one read of its connection.
type nodeForwarder struct {
	connected, forwarder, externalTLS bool
	offReason                         string
}

// forwarderState snapshots the node's forwarder capabilities. A node that drops during or right
// after the read is away (pending), never an agent without a forwarder: that verdict restores the
// HAProxy proxies with a redeploy that restarts members (2026-11-13).
func (o *Orchestrator) forwarderState(nodeID string) nodeForwarder {
	c, fw, xt, why := o.forwarders().DBForwarderState(nodeID)
	if !c || !o.connected(nodeID) {
		return nodeForwarder{}
	}
	return nodeForwarder{connected: true, forwarder: fw, externalTLS: xt, offReason: why}
}

// forwarderPendingWait bounds how long a deployment waits for a pending forwarder decision (a
// node that just (re)connected sends its containers with its first heartbeat, 10 s later; a
// dataplane restarting) before it falls back to the HAProxy proxies.
const (
	forwarderPendingWait = 25 * time.Second
	forwarderPendingPoll = 2 * time.Second
)

// useForwarder decides a Redis deployment's mode and, for forwarder mode, prepares it: every
// running member gets the probe user and every node of the environment the redis route. Any
// failure keeps the proxies. Whenever the proxies stay, the deployment says why (node, the
// containers or the agent's reason), so an owner can act on it.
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
	if mode == fwPending {
		r.event(ctx, "", "Waiting up to 25 s to decide whether the agents' forwarders carry the database: "+why+".")
		for waited := time.Duration(0); mode == fwPending && waited < forwarderPendingWait; waited += forwarderPendingPoll {
			if err := r.o.cfg.Sleep(ctx, forwarderPendingPoll); err != nil {
				break
			}
			mode, why, nodes = r.o.forwarderMode(ctx, r.os, r.svc, r.env.ID, also)
		}
	}
	if mode != fwOn {
		if why == "" {
			return false
		}
		what := "starts HAProxy proxies (" + databases.HAProxyImage + ")"
		if len(c.proxies) > 0 {
			what = "keeps its HAProxy proxies (" + databases.HAProxyImage + ")"
		}
		if mode == fwPending {
			why = "the decision is still pending: " + why
		}
		r.event(ctx, "", "The database "+what+" instead of the agents' forwarders: "+why+". (ARCHITECTURE §11 \"Agent forwarder\"; DEPLOYMENT troubleshooting \"Deployment still uses HAProxy after an upgrade\".)")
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
	o.migratePlatformResolvers(ctx, live)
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
