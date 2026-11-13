package deploy

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/eastwest"
)

// chainRegistry behaves like agentsrv.Registry for the orchestrator: the connection comes from
// fakeAgents (offline), and the capabilities of a node that is not connected are the zero value,
// as Registry.Capabilities returns them. That zero value is what read as "this agent does not
// forward" in the 2026-11-13 incident.
type chainRegistry struct {
	*fakeAgents
	nodes []string

	cmu     sync.Mutex
	capable map[string]bool
	// afterState runs after DBForwarderState answered for a node: a disconnect or reconnect
	// landing between the orchestrator's reads.
	afterState func(node string)
}

func newChainRegistry(a *fakeAgents, nodes ...string) *chainRegistry {
	return &chainRegistry{fakeAgents: a, nodes: nodes, capable: map[string]bool{}}
}

func (r *chainRegistry) setCapable(n string, v bool) {
	r.cmu.Lock()
	r.capable[n] = v
	r.cmu.Unlock()
}

func (r *chainRegistry) setOnline(n string, v bool) {
	r.fakeAgents.mu.Lock()
	r.fakeAgents.offline[n] = !v
	r.fakeAgents.mu.Unlock()
}

func (r *chainRegistry) ConnectedNodes() []string {
	var out []string
	for _, n := range r.nodes {
		if r.Connected(n) {
			out = append(out, n)
		}
	}
	return out
}

func (r *chainRegistry) caps(n string) bool {
	r.cmu.Lock()
	defer r.cmu.Unlock()
	return r.Connected(n) && r.capable[n]
}

func (r *chainRegistry) SupportsDBForwarder(n string) bool            { return r.caps(n) }
func (r *chainRegistry) SupportsDBForwarderExternalTLS(n string) bool { return r.caps(n) }
func (r *chainRegistry) DBForwarderOffReason(string) string           { return "" }
func (r *chainRegistry) LegacyResolvers(n string) ([]*agentpb.LegacyResolverEnv, bool) {
	return nil, r.Connected(n)
}

// DBForwarderState answers under both locks, as Registry does under its one: connection and
// capabilities come from the same instant.
func (r *chainRegistry) DBForwarderState(n string) (connected, forwarder, externalTLS bool, offReason string) {
	r.fakeAgents.mu.Lock()
	r.cmu.Lock()
	connected = !r.fakeAgents.offline[n]
	forwarder = connected && r.capable[n]
	after := r.afterState
	r.cmu.Unlock()
	r.fakeAgents.mu.Unlock()
	if after != nil {
		after(n)
	}
	return connected, forwarder, forwarder, ""
}

// AgentsChain wraps the registry stand-in in the agent wrappers exactly as cmd/berth-panel does
// for deploy.Deps.Agents. The deploy_test package supplies it: the cron layer imports deploy.
type AgentsChain func(reg eastwest.AgentsInner, ew *eastwest.Manager) Agents

// productionChain installs chain and eastwest.Router (deploy.Deps.Router in production) over reg.
func productionChain(reg *chainRegistry, chain AgentsChain) func(e *tenv, a Agents, r Router) (Agents, Router) {
	return func(e *tenv, _ Agents, r Router) (Agents, Router) {
		ew := eastwest.New(e.st, reg, reg, eastwest.Config{Secrets: e.secrets})
		return chain(reg, ew), eastwest.Router{Inner: r.(eastwest.RouterInner), EW: ew}
	}
}

// chainBase starts a two-node env whose orchestrator gets chain over a registry stand-in.
func chainBase(t *testing.T, chain AgentsChain, opts ...envOpt) (*tenv, *chainRegistry) {
	t.Helper()
	e := newTestEnv(t, 2)
	e.stop()
	reg := newChainRegistry(e.agents, "node1", "node2")
	e.wrap = productionChain(reg, chain)
	e.start(opts...)
	return e, reg
}

// chainEnv runs a two-member Redis on node1 and node2 behind the production wrapper chain, in
// forwarder mode with its proxies retired.
func chainEnv(t *testing.T, chain AgentsChain) (*tenv, *chainRegistry) {
	t.Helper()
	e, reg := chainBase(t, chain)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "us-west"})
	redisCluster(e, "svc_x", 2)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	reg.setCapable("node1", true)
	reg.setCapable("node2", true)
	e.o.forwarderPass(context.Background())
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies not retired: %+v", live[databases.ProxyMember])
	}
	e.agents.reset()
	return e, reg
}

func deploymentCount(t *testing.T, e *tenv) int {
	t.Helper()
	ds, err := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 50)
	if err != nil {
		t.Fatal(err)
	}
	return len(ds)
}

// RunProductionChainTests runs the connection-state regressions of the 2026-11-13 incident
// through chain (deploy_test passes the production wrappers).
func RunProductionChainTests(t *testing.T, chain AgentsChain) {
	t.Run("PassesConnected", func(t *testing.T) { testProductionChainPassesConnected(t, chain) })
	t.Run("DisconnectKeepsForwarderPending", func(t *testing.T) { testProductionChainDisconnectKeepsForwarderPending(t, chain) })
	t.Run("ExplicitNoForwarderRestores", func(t *testing.T) { testProductionChainExplicitNoForwarderRestores(t, chain) })
	t.Run("InterleavedFlapsQueueNothing", func(t *testing.T) { testProductionChainInterleavedFlapsQueueNothing(t, chain) })
	t.Run("StaleCapabilitiesAfterDropArePending", func(t *testing.T) { testProductionChainStaleCapabilitiesPending(t, chain) })
	t.Run("FailoverAfterGrace", func(t *testing.T) { testProductionChainFailoverAfterGrace(t, chain) })
	t.Run("NoFailoverWhileConnected", func(t *testing.T) { testProductionChainNoFailoverWhileConnected(t, chain) })
}

// Every layer of the production chain passes Connected through. Before, config.Agents,
// capabilities.Agents and objectstorage.Agents dropped it and the orchestrator took every node
// for connected.
func testProductionChainPassesConnected(t *testing.T, chain AgentsChain) {
	e, reg := chainEnv(t, chain)
	if !e.o.connected("node2") {
		t.Fatal("node2 connected but reported away")
	}
	reg.setOnline("node2", false)
	if e.o.connected("node2") {
		t.Fatal("node2 away but reported connected through the wrapper chain")
	}
	reg.setOnline("node2", true)
	if !e.o.connected("node2") {
		t.Fatal("node2 reconnected but reported away")
	}
}

// A forwarding node drops: the decision stays pending and no redeploy is queued to restore the
// proxies (the 04:40, 04:50 and 05:21 redeploys). When it reconnects the database stays in
// forwarder mode without any deployment.
func testProductionChainDisconnectKeepsForwarderPending(t *testing.T, chain AgentsChain) {
	e, reg := chainEnv(t, chain)
	ctx := context.Background()
	before := deploymentCount(t, e)

	reg.setOnline("node2", false)
	mode, why, _ := e.o.forwarderMode(ctx, e.st.Org(e.org), e.svc(t, "svc_x"), e.env, []string{"node1", "node2"})
	if mode != fwPending || !strings.Contains(why, "node2 is not connected") {
		t.Fatalf("mode %v (%q), want pending", mode, why)
	}
	for range 3 {
		e.o.forwarderPass(ctx)
	}
	if n := deploymentCount(t, e); n != before {
		t.Fatalf("a deployment was queued while node2 was away: %d -> %d", before, n)
	}

	reg.setOnline("node2", true)
	e.o.forwarderPass(ctx)
	if mode, why, _ := e.o.forwarderMode(ctx, e.st.Org(e.org), e.svc(t, "svc_x"), e.env, []string{"node1", "node2"}); mode != fwOn {
		t.Fatalf("after reconnect: mode %v (%q), want on", mode, why)
	}
	if n := deploymentCount(t, e); n != before {
		t.Fatalf("a deployment was queued after node2 reconnected: %d -> %d", before, n)
	}
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies came back: %+v", live[databases.ProxyMember])
	}
	if s := e.agents.cmds("stop"); len(s) != 0 {
		t.Fatalf("containers stopped: %+v", s)
	}
}

// A connected agent that says it does not forward still gets its proxies back (the
// compatibility path for agents older than v0.1.13 or started with --forwarder off).
func testProductionChainExplicitNoForwarderRestores(t *testing.T, chain AgentsChain) {
	e, reg := chainEnv(t, chain)
	ctx := context.Background()
	before := deploymentCount(t, e)
	reg.setCapable("node2", false)
	e.o.forwarderPass(ctx)
	ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5)
	if len(ds) != before+1 || ds[0].Trigger != "config" {
		t.Fatalf("no restore queued: %+v", ds)
	}
	e.agents.setHook(handoverHook(e, "svc_x"))
	e.wait(ds[0].ID, core.DeployLive)
	if evs := e.events(ds[0].ID); !strings.Contains(evs, "the agent on node node2 does not forward databases itself (it is older than v0.1.13") {
		t.Fatalf("events:\n%s", evs)
	}
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("proxies not restored: %+v", live[databases.ProxyMember])
	}
}

// Disconnects and reconnects that land between the orchestrator's reads of the connection and
// the capabilities, across many passes, never queue a redeploy or stop a Redis member.
func testProductionChainInterleavedFlapsQueueNothing(t *testing.T, chain AgentsChain) {
	e, reg := chainEnv(t, chain)
	ctx := context.Background()
	before := deploymentCount(t, e)
	flips := []func(string){
		// Drops right after the snapshot said connected and forwarding.
		func(n string) {
			if n == "node2" {
				reg.setOnline("node2", false)
			}
		},
		// Comes back right after the snapshot said away.
		func(n string) {
			if n == "node2" {
				reg.setOnline("node2", true)
			}
		},
		nil,
	}
	for i := range 30 {
		reg.cmu.Lock()
		reg.afterState = flips[i%len(flips)]
		reg.cmu.Unlock()
		if i%4 == 0 {
			reg.setOnline("node2", i%8 == 0)
		}
		e.o.forwarderPass(ctx)
	}
	reg.cmu.Lock()
	reg.afterState = nil
	reg.cmu.Unlock()
	reg.setOnline("node2", true)
	e.o.forwarderPass(ctx)
	if n := deploymentCount(t, e); n != before {
		ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5)
		t.Fatalf("flapping queued deployments: %d -> %d: %+v\n%s", before, n, ds, e.events(ds[0].ID))
	}
	for _, s := range slices.Concat(e.agents.cmds("stop"), e.agents.cmds("remove")) {
		t.Fatalf("container command during flapping: %+v", s)
	}
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies came back: %+v", live[databases.ProxyMember])
	}
}

// The registry answered connected without a forwarder, and the node dropped right after (the
// answer came from a connection that is gone): pending, never "no forwarder".
func testProductionChainStaleCapabilitiesPending(t *testing.T, chain AgentsChain) {
	e, reg := chainEnv(t, chain)
	e.stop() // nothing else reads the router while it is swapped
	ctx := context.Background()
	e.o.router = staleForwarder{Router: e.o.router, reg: reg}
	mode, why, _ := e.o.forwarderMode(ctx, e.st.Org(e.org), e.svc(t, "svc_x"), e.env, []string{"node1", "node2"})
	if mode != fwPending {
		t.Fatalf("mode %v (%q), want pending", mode, why)
	}
}

// staleForwarder answers node2 as connected without a forwarder and drops it as it answers.
type staleForwarder struct {
	Router
	reg *chainRegistry
}

func (f staleForwarder) DBForwarderState(n string) (bool, bool, bool, string) {
	if n != "node2" {
		return f.Router.(forwarderSource).DBForwarderState(n)
	}
	f.reg.setOnline("node2", false)
	return true, false, false, ""
}
func (f staleForwarder) SupportsDBForwarder(n string) bool {
	return f.Router.(forwarderSource).SupportsDBForwarder(n)
}
func (f staleForwarder) LegacyResolvers(n string) ([]*agentpb.LegacyResolverEnv, bool) {
	return f.Router.(forwarderSource).LegacyResolvers(n)
}
func (f staleForwarder) SyncEastWest(ctx context.Context, nodes []string) error {
	return f.Router.(forwarderSource).SyncEastWest(ctx, nodes)
}

// webOn deploys a one-replica web service and returns the node it runs on.
func webOn(t *testing.T, e *tenv) (string, *core.Deployment) {
	t.Helper()
	s := e.service("svc_web", nil)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	return e.instances(d.ID)[0].NodeID, d
}

func webDeployments(e *tenv) int {
	ds, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_web", e.env, 20)
	return len(ds)
}

// A node that stays away past the offline grace is failed over. With Connected lost in the
// wrappers, offlineNode took it for connected and failover never ran in production.
func testProductionChainFailoverAfterGrace(t *testing.T, chain AgentsChain) {
	e, reg := chainBase(t, chain, func(c *Config) { c.OfflineGrace = 20 * time.Millisecond })
	node, d := webOn(t, e)
	if err := e.st.System().SetNodeStatus(context.Background(), node, core.NodeOffline, d.CreatedAt.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	reg.setOnline(node, false)
	e.o.NodeDisconnected(node)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if webDeployments(e) > 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a node away past the offline grace was not failed over")
}

// The store still says offline (agentsrv's status write lags a reconnect), but the registry has
// a live stream: the grace ends without a failover.
func testProductionChainNoFailoverWhileConnected(t *testing.T, chain AgentsChain) {
	e, _ := chainBase(t, chain, func(c *Config) { c.OfflineGrace = 20 * time.Millisecond })
	node, d := webOn(t, e)
	if err := e.st.System().SetNodeStatus(context.Background(), node, core.NodeOffline, d.CreatedAt.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	e.o.NodeDisconnected(node)
	time.Sleep(300 * time.Millisecond)
	if n := webDeployments(e); n != 1 {
		t.Fatalf("a connected node was failed over: %d deployments", n)
	}
}

func (e *tenv) svc(t *testing.T, id string) *core.Service {
	t.Helper()
	s, err := e.st.Org(e.org).Service(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
