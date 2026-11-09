package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// upgradeSim models nodes upgraded from 17109e5 (HAProxy envproxies, no agent resolver) to the
// forwarder: every container created before the upgrade is a legacy container, which the
// agents report in their heartbeats (Heartbeat.legacy_resolvers) and in proxy_runtime, and
// which keeps its node's HAProxy envproxy for the environment while it runs.
type upgradeSim struct {
	e  *tenv
	fw *fakeForwarder

	mu   sync.Mutex
	pre  map[string]bool // instances created before the upgrade
	svcs []string
}

func newUpgradeSim(e *tenv, fw *fakeForwarder, svcs ...string) *upgradeSim {
	return &upgradeSim{e: e, fw: fw, pre: map[string]bool{}, svcs: svcs}
}

// upgrade turns every node's forwarder on; what runs now predates the agent resolver.
func (u *upgradeSim) upgrade() {
	u.mu.Lock()
	for _, id := range u.liveIDs() {
		u.pre[id] = true
	}
	u.mu.Unlock()
	u.fw.mu.Lock()
	for _, n := range []string{"node1", "node2", "node3"} {
		u.fw.capable[n] = true
	}
	u.fw.mu.Unlock()
	u.heartbeat()
}

func (u *upgradeSim) liveInsts() []core.Instance {
	var out []core.Instance
	for _, s := range u.svcs {
		is, _ := u.e.st.Org(u.e.org).ServiceInstances(context.Background(), s, u.e.env)
		for _, i := range is {
			if i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining {
				out = append(out, i)
			}
		}
	}
	return out
}

func (u *upgradeSim) liveIDs() []string {
	var out []string
	for _, i := range u.liveInsts() {
		out = append(out, i.ID)
	}
	return out
}

// legacy lists the running pre-upgrade instances (what the agents would report).
func (u *upgradeSim) legacy() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []string
	for _, i := range u.liveInsts() {
		if u.pre[i.ID] {
			out = append(out, i.ID)
		}
	}
	return out
}

// heartbeat reports every node's legacy containers, as the agents' next heartbeat does.
func (u *upgradeSim) heartbeat() {
	byNode := map[string][]string{}
	u.mu.Lock()
	for _, i := range u.liveInsts() {
		if u.pre[i.ID] {
			byNode[i.NodeID] = append(byNode[i.NodeID], i.ID)
		}
	}
	u.mu.Unlock()
	u.fw.mu.Lock()
	defer u.fw.mu.Unlock()
	u.fw.legacy = map[string][]*agentpb.LegacyResolverEnv{}
	for n, ids := range byNode {
		u.fw.legacy[n] = []*agentpb.LegacyResolverEnv{{EnvId: u.e.env, InstanceIds: ids, Containers: int32(len(ids))}}
	}
}

// hook answers proxy_runtime like an upgraded agent, and Redis handovers.
func (u *upgradeSim) hook(redis string) func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	handover := handoverHook(u.e, redis)
	return func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q != nil && q.GetOp() == "proxy_config" && q.GetKind() == "redis" {
			// Redis proxies started by 17109e5 run the older HAProxy template (1h timeouts):
			// a deployment that keeps proxies replaces them, which pulls the image again.
			u.mu.Lock()
			pre := u.pre[q.GetInstanceId()]
			u.mu.Unlock()
			if pre {
				return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
					DatabaseControl: &agentpb.DatabaseControlResult{Position: "# berth-redis-proxy 17109e5"}}}, nil, true
			}
		}
		if q == nil || q.GetOp() != "proxy_runtime" {
			return handover(node, m)
		}
		u.mu.Lock()
		legacy := u.pre[q.GetInstanceId()]
		u.mu.Unlock()
		img := databases.ProxyImage(q.GetKind())
		legacy = legacy && u.fw.SupportsDBForwarder(node)
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Image: img, LegacyResolver: legacy}}}, nil, true
	}
}

func (u *upgradeSim) deploy(svc string) *core.Deployment {
	u.e.t.Helper()
	u.heartbeat()
	d := u.e.queue(svc, nil)
	u.e.wait(d.ID, core.DeployLive)
	u.e.settle()
	u.heartbeat()
	return d
}

func runsOf(e *tenv, image string) []*agentpb.RunContainer {
	var out []*agentpb.RunContainer
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() == image {
			out = append(out, r)
		}
	}
	return out
}

// The reported production case: Sluice (an app), a replicated PostgreSQL and a replicated Redis
// with external access in one environment, deployed on 17109e5, every node upgraded, then each
// service redeployed once, the Redis before the PostgreSQL. Before the fix the PostgreSQL's
// PgBouncer proxies (kept across deployments while their configuration is current) counted as
// legacy consumers, so the Redis stayed on HAProxy and pulled its image again. Now: no HAProxy
// container is started, the external TLS port moves to the dataplane, the PgBouncer proxies are
// replaced once (paused first, so running queries finish), and no container from before the
// upgrade is left, so every node retires the environment's HAProxy envproxy. A second
// deployment replaces nothing again.
func TestUpgradeFromHAProxyEndsWithoutHAProxy(t *testing.T) {
	fw := newFakeForwarder() // 17109e5 agents: no forwarder
	e, _ := fwEnv(t, 3, fw)
	app := e.service("svc_sluice", func(s *core.Service) { s.Replicas = 3 })
	pgCluster(e, "svc_pg", 3)
	redisCluster(e, "svc_x", 3)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_x", Enabled: true, RequestedPort: 26379, Port: 26379})
	u := newUpgradeSim(e, fw, app.ID, "svc_pg", "svc_x")
	e.agents.setHook(u.hook("svc_x"))
	for _, s := range []string{"svc_pg", "svc_x", app.ID} {
		u.deploy(s)
	}
	if n := len(e.live("svc_x")[databases.ProxyMember]); n != 3 {
		t.Fatalf("before the upgrade: %d Redis proxies", n)
	}

	u.upgrade()
	e.agents.reset()
	u.deploy(app.ID)
	if n := len(u.legacy()); n == 0 {
		t.Fatal("the databases' old containers should still be legacy")
	}
	dr := u.deploy("svc_x")
	if runs := proxyRuns(e); len(runs) != 0 {
		t.Fatalf("HAProxy started %d time(s) after the upgrade:\n%s", len(runs), e.events(dr.ID))
	}
	for _, p := range e.agents.cmds("pull") {
		if p.msg.GetPull().GetImage() == databases.HAProxyImage {
			t.Fatalf("HAProxy pulled on %s:\n%s", p.node, e.events(dr.ID))
		}
	}
	if n := len(e.live("svc_x")[databases.ProxyMember]); n != 0 {
		t.Fatalf("%d Redis proxies left:\n%s", n, e.events(dr.ID))
	}
	evs := e.events(dr.ID)
	if !strings.Contains(evs, "External TLS port 26379 is served by the agent's dataplane") {
		t.Fatalf("external TLS not moved to the dataplane:\n%s", evs)
	}

	oldPoolers := map[string]bool{}
	for _, p := range e.live("svc_pg")[databases.ProxyMember] {
		oldPoolers[p.ContainerID] = true
	}
	dp := u.deploy("svc_pg")
	if n := len(runsOf(e, databases.PgBouncerImage)); n != 3 {
		t.Fatalf("PgBouncer started %d time(s), want 3 (each legacy pooler once):\n%s", n, e.events(dp.ID))
	}
	if !strings.Contains(e.events(dp.ID), "created before the agent resolver") {
		t.Fatalf("the replacement does not say why:\n%s", e.events(dp.ID))
	}
	// Each old pooler is paused before it stops.
	paused := map[string]bool{}
	e.agents.mu.Lock()
	log := slices.Clone(e.agents.log)
	e.agents.mu.Unlock()
	for _, s := range log {
		if q := s.msg.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_pause" && oldPoolers[q.GetContainerId()] {
			paused[q.GetContainerId()] = true
		}
		if st := s.msg.GetStop(); st != nil && oldPoolers[st.GetContainerId()] && !paused[st.GetContainerId()] {
			t.Fatalf("pooler %s stopped without PAUSE", st.GetContainerId())
		}
	}
	if len(paused) != 3 {
		t.Fatalf("paused %d of 3 old poolers", len(paused))
	}
	if left := u.legacy(); len(left) != 0 {
		t.Fatalf("containers from before the upgrade still run (the envproxy stays for them): %v", left)
	}

	// Stable: the next deployments replace no proxy and start no HAProxy.
	e.agents.reset()
	u.deploy("svc_pg")
	u.deploy("svc_x")
	if n := len(runsOf(e, databases.PgBouncerImage)); n != 0 {
		t.Fatalf("PgBouncer replaced again: %d", n)
	}
	if n := len(proxyRuns(e)); n != 0 {
		t.Fatalf("HAProxy started again: %d", n)
	}

}

// The other order (PostgreSQL first) ends the same, and a node that rolls back (--forwarder
// off) reports nothing as legacy: no pooler is replaced for it.
func TestUpgradePoolerReplacementStopsOnRollback(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 3, fw)
	pgCluster(e, "svc_pg", 3)
	u := newUpgradeSim(e, fw, "svc_pg")
	e.agents.setHook(u.hook(""))
	u.deploy("svc_pg")
	u.upgrade()
	for _, n := range []string{"node1", "node2", "node3"} {
		fw.set(n, false) // rolled back before the next deployment
	}
	e.agents.reset()
	u.deploy("svc_pg")
	if n := len(runsOf(e, databases.PgBouncerImage)); n != 0 {
		t.Fatalf("poolers replaced on rolled-back nodes: %d", n)
	}
	for _, n := range []string{"node1", "node2", "node3"} {
		fw.set(n, true)
	}
	u.deploy("svc_pg")
	if n := len(runsOf(e, databases.PgBouncerImage)); n != 3 {
		t.Fatalf("poolers not replaced once forwarding: %d", n)
	}
}

// A deployment that finds the decision pending (a node that has just reconnected has not sent
// its first heartbeat) waits for it instead of falling back to HAProxy at once.
func TestRedisForwarderPendingWaitsForHeartbeat(t *testing.T) {
	fw := newFakeForwarder("node1", "node2", "node3")
	e, _ := fwEnv(t, 3, fw)
	redisCluster(e, "svc_x", 3)
	fw.mu.Lock()
	fw.unknownFor = map[string]int{"node2": 3} // the heartbeat arrives on the third look
	fw.mu.Unlock()
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	evs := e.events(d.ID)
	if n := len(proxyRuns(e)); n != 0 || !strings.Contains(evs, "Waiting up to 25 s") {
		t.Fatalf("HAProxy started %d time(s) while the decision was pending:\n%s", n, evs)
	}
}

// After the image cannot be pulled on one node, the proxy already running there keeps serving
// (its configuration is older) and the deployment goes live; the event names the node and why
// HAProxy is used at all.
func TestRedisProxyPullFailureKeepsRunningProxy(t *testing.T) {
	fw := newFakeForwarder() // no forwarder: HAProxy proxies
	e, _ := fwEnv(t, 3, fw)
	redisCluster(e, "svc_x", 3)
	e.agents.setHook(handoverHook(e, "svc_x"))
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	before := e.live("svc_x")[databases.ProxyMember]
	var onNode2 string
	for _, p := range before {
		if p.NodeID == "node2" {
			onNode2 = p.ID
		}
	}
	handover := handoverHook(e, "svc_x")
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
				DatabaseControl: &agentpb.DatabaseControlResult{Position: "# berth-redis-proxy 000000000000"}}}, nil, true
		}
		if p := m.GetPull(); p != nil && p.GetImage() == databases.HAProxyImage && node == "node2" {
			return nil, errors.New(`failed to fetch anonymous token: Get "https://auth.docker.io/token": dial tcp [2606:4700:4403::ac40:904e]:443: connect: network is unreachable`), true
		}
		return handover(node, m)
	})
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	evs := e.events(d2.ID)
	if !strings.Contains(evs, "Warning: the database proxy on node node2 could not be replaced") || !strings.Contains(evs, "network is unreachable") {
		t.Fatalf("events:\n%s", evs)
	}
	// Nothing announces a replacement that does not happen.
	if strings.Contains(evs, "The database proxy on node node2 is replaced") {
		t.Fatalf("the kept proxy was announced as replaced:\n%s", evs)
	}
	if !strings.Contains(evs, "keeps its HAProxy proxies ("+databases.HAProxyImage+") instead of the agents' forwarders: the agent on node node1 does not forward databases itself") {
		t.Fatalf("no reason for HAProxy:\n%s", evs)
	}
	live := e.live("svc_x")[databases.ProxyMember]
	if len(live) != 3 || !slices.ContainsFunc(live, func(i core.Instance) bool { return i.ID == onNode2 }) {
		t.Fatalf("proxies %+v (the one on node2 must be kept)", live)
	}
}

// With no proxy at all left to serve, a failed pull still fails the deployment.
func TestRedisProxyPullFailureEverywhereFails(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 2, fw)
	redisCluster(e, "svc_x", 2)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if p := m.GetPull(); p != nil && p.GetImage() == databases.HAProxyImage {
			return nil, errors.New("network is unreachable"), true
		}
		return nil, nil, false
	})
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployFailed)
}

// Proxy containers get their kind's measured limits and a small reservation (placement and the
// capacity view derive the reservation from the kind: databases.ProxyAllocation).
func TestProxyContainerLimits(t *testing.T) {
	for _, tc := range []struct {
		kind              string
		cpu, req, mem, mr int
	}{
		{"postgres", 1000, 50, 128, 32},
		{"mysql", 1000, 150, 384, 64},
		{"redis", 1000, 50, 256, 48},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			e := newTestEnv(t, 2)
			switch tc.kind {
			case "postgres":
				pgCluster(e, "svc_x", 2)
			case "mysql":
				mysqlCluster(e, "svc_x", 2)
			default:
				redisCluster(e, "svc_x", 2)
				e.agents.setHook(handoverHook(e, "svc_x"))
			}
			d := e.queue("svc_x", nil)
			e.wait(d.ID, core.DeployLive)
			runs := runsOf(e, databases.ProxyImage(tc.kind))
			if len(runs) == 0 {
				t.Fatal("no proxy started")
			}
			for _, r := range runs {
				if int(r.GetCpuMilli()) != tc.cpu || int(r.GetCpuRequestMilli()) != tc.req || int(r.GetMemoryMb()) != tc.mem {
					t.Fatalf("limits cpu %d req %d mem %d", r.GetCpuMilli(), r.GetCpuRequestMilli(), r.GetMemoryMb())
				}
			}
			svc, err := e.st.Org(e.org).Service(context.Background(), "svc_x")
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range e.live("svc_x")[databases.ProxyMember] {
				r, ok := databases.ProxyAllocation(p, svc)
				if !ok || r.MemoryRequest() != tc.mr || r.CPURequest() != tc.req || r.MemoryMB != tc.mem {
					t.Fatalf("allocation %+v (recorded %+v)", r, p.Resources)
				}
			}
		})
	}
}

// The event names what keeps HAProxy: a job container from before the agent resolver, and an
// agent's own reason for not forwarding.
func TestRedisForwarderEventNamesTheCause(t *testing.T) {
	fw := newFakeForwarder("node1", "node2")
	e, _ := fwEnv(t, 2, fw)
	redisCluster(e, "svc_x", 2)
	e.agents.setHook(handoverHook(e, "svc_x"))
	fw.mu.Lock()
	fw.legacy["node2"] = []*agentpb.LegacyResolverEnv{{EnvId: e.env, JobIds: []string{"run_cron1"}, Containers: 1}}
	fw.mu.Unlock()
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	if evs := e.events(d.ID); !strings.Contains(evs, "node node2 runs container(s) of this environment created before the agent resolver") || !strings.Contains(evs, "job run run_cron1") {
		t.Fatalf("events:\n%s", evs)
	}
}

// A pooling mode the owner chose is never left behind silently: when the PgBouncer image cannot
// be pulled on a node whose pooler runs another mode, the deployment fails (as when the mode
// cannot be verified) instead of keeping that pooler.
func TestPostgresPoolModeChangeFailsWhenPullFails(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_x", 2)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	os := e.st.Org(e.org)
	svc, err := os.Service(context.Background(), "svc_x")
	if err != nil {
		t.Fatal(err)
	}
	svc.Source.DatabasePoolMode = "session"
	if err := os.UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
				DatabaseControl: &agentpb.DatabaseControlResult{Position: databases.ProxyConfigVersion("postgres")}}}, nil, true
		}
		if p := m.GetPull(); p != nil && p.GetImage() == databases.PgBouncerImage && node == "node2" {
			return nil, errors.New("network is unreachable"), true
		}
		return nil, nil, false
	})
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployFailed)
}

// With session pooling the old poolers are not paused (PAUSE would wait for every client to
// disconnect), and the replacement event does not claim they are.
func TestUpgradeSessionPoolerReplacementNotPaused(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 2, fw)
	pg := pgCluster(e, "svc_pg", 2)
	pg.Source.DatabasePoolMode = "session"
	if err := e.st.Org(e.org).UpdateService(context.Background(), pg); err != nil {
		t.Fatal(err)
	}
	u := newUpgradeSim(e, fw, "svc_pg")
	hook := u.hook("")
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
				DatabaseControl: &agentpb.DatabaseControlResult{Position: databases.ServiceProxyConfigVersion(pg)}}}, nil, true
		}
		return hook(node, m)
	})
	u.deploy("svc_pg")
	u.upgrade()
	e.agents.reset()
	d := u.deploy("svc_pg")
	if n := len(runsOf(e, databases.PgBouncerImage)); n != 2 {
		t.Fatalf("PgBouncer started %d time(s):\n%s", n, e.events(d.ID))
	}
	evs := e.events(d.ID)
	if !strings.Contains(evs, "created before the agent resolver") || strings.Contains(evs, "paused") {
		t.Fatalf("events:\n%s", evs)
	}
	for _, c := range e.controls() {
		if c == "proxy_pause" {
			t.Fatalf("a session pooler was paused: %v", e.controls())
		}
	}
}

// A paused legacy pooler that then cannot be stopped is resumed, so its clients do not hang
// until it finally stops.
func TestUpgradePoolerResumedWhenStopFails(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 2, fw)
	pgCluster(e, "svc_pg", 2)
	u := newUpgradeSim(e, fw, "svc_pg")
	hook := u.hook("")
	e.agents.setHook(hook)
	u.deploy("svc_pg")
	u.upgrade()
	old := map[string]bool{}
	for _, p := range e.live("svc_pg")[databases.ProxyMember] {
		old[p.ContainerID] = true
	}
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if st := m.GetStop(); st != nil && old[st.GetContainerId()] {
			return nil, errors.New("docker: context deadline exceeded"), true
		}
		return hook(node, m)
	})
	d := e.queue("svc_pg", nil)
	// The containers left on the nodes then keep the members from being recreated there.
	e.wait(d.ID, core.DeployFailed)
	paused, resumed := map[string]bool{}, map[string]bool{}
	for _, s := range e.agents.cmds("dbcontrol") {
		q := s.msg.GetDatabaseControl()
		switch {
		case q.GetOp() == "proxy_pause" && old[q.GetContainerId()]:
			paused[q.GetContainerId()] = true
		case q.GetOp() == "proxy_resume" && old[q.GetContainerId()]:
			resumed[q.GetContainerId()] = true
		}
	}
	if len(paused) != 2 || len(resumed) != 2 {
		t.Fatalf("paused %v resumed %v:\n%s", paused, resumed, e.events(d.ID))
	}
}
