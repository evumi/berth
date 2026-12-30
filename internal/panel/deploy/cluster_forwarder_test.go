package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeForwarder stands in for eastwest.Router's forwarder information.
type fakeForwarder struct {
	mu      sync.Mutex
	capable map[string]bool
	noTLS   map[string]bool // forwarder nodes whose dataplane cannot serve external TLS ports
	down    map[string]bool // dataplane not answering
	legacy  map[string][]*agentpb.LegacyResolverEnv
	unknown map[string]bool // nodes that have not reported a heartbeat yet
	readCap map[string]bool // nodes whose agent serves proxy_read (Hello.db_read_routes)
	noWrite map[string]bool // nodes whose agent has no proxy_route (Hello.db_write_route)
	// unknownFor: nodes whose heartbeat arrives after that many more looks
	unknownFor map[string]int
	syncs      [][]string
}

func newFakeForwarder(nodes ...string) *fakeForwarder {
	f := &fakeForwarder{capable: map[string]bool{}, noTLS: map[string]bool{}, down: map[string]bool{}, legacy: map[string][]*agentpb.LegacyResolverEnv{}, unknown: map[string]bool{}}
	for _, n := range nodes {
		f.capable[n] = true
	}
	return f
}

func (f *fakeForwarder) SupportsExternalTLS(n string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capable[n] && !f.noTLS[n]
}

func (f *fakeForwarder) DataplaneDown(n string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down[n]
}

func (f *fakeForwarder) synced(n string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := 0
	for _, s := range f.syncs {
		if slices.Contains(s, n) {
			c++
		}
	}
	return c
}

func (f *fakeForwarder) SupportsDBReadRoutes(n string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readCap[n]
}

func (f *fakeForwarder) SupportsDBWriteRoute(n string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.noWrite[n]
}

func (f *fakeForwarder) SupportsDBForwarder(n string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capable[n]
}

func (f *fakeForwarder) DBForwarderState(n string) (bool, bool, bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// The orchestrator's own connected check (fakeAgents) decides whether the node is away.
	return true, f.capable[n], f.capable[n] && !f.noTLS[n], ""
}

func (f *fakeForwarder) LegacyResolvers(n string) ([]*agentpb.LegacyResolverEnv, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unknownFor[n] > 0 {
		f.unknownFor[n]--
		return nil, false
	}
	return f.legacy[n], !f.unknown[n]
}

func (f *fakeForwarder) SyncEastWest(_ context.Context, nodes []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncs = append(f.syncs, slices.Clone(nodes))
	return nil
}

func (f *fakeForwarder) set(n string, capable bool) {
	f.mu.Lock()
	f.capable[n] = capable
	f.mu.Unlock()
}

type fwRouter struct {
	*routing.Refresher
	*fakeForwarder
}

type backendPushes struct {
	mu   sync.Mutex
	svcs []string
}

func (b *backendPushes) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.svcs)
}

func fwEnv(t *testing.T, nodes int, fw *fakeForwarder) (*tenv, *backendPushes) {
	e := newTestEnv(t, nodes)
	e.stop()
	e.fw = fw
	bp := &backendPushes{}
	e.hooks.DatabaseBackendsChanged = func(_ string, svc core.Service, _ core.Environment) {
		bp.mu.Lock()
		bp.svcs = append(bp.svcs, svc.ID)
		bp.mu.Unlock()
	}
	e.start()
	return e, bp
}

func waitCount(t *testing.T, what string, f func() int, want int) {
	t.Helper()
	for i := 0; i < 500 && f() < want; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if got := f(); got != want {
		t.Fatalf("%s: %d, want %d", what, got, want)
	}
}

func proxyRuns(e *tenv) []*agentpb.RunContainer {
	var out []*agentpb.RunContainer
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() == databases.HAProxyImage {
			out = append(out, r)
		}
	}
	return out
}

func probeUsers(e *tenv) int {
	n := 0
	for _, s := range e.agents.cmds("dbcontrol") {
		if s.msg.GetDatabaseControl().GetOp() == "probe_user" {
			n++
		}
	}
	return n
}

// Every node forwards and nothing depends on the proxies: none is started, every running
// member gets the probe user, and the routes are pushed before the deployment relies on them.
func TestRedisForwarderModeStartsNoProxies(t *testing.T) {
	fw := newFakeForwarder("node1", "node2", "node3")
	e, _ := fwEnv(t, 3, fw)
	redisCluster(e, "svc_x", 3)
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	if runs := proxyRuns(e); len(runs) != 0 {
		t.Fatalf("proxies started: %d", len(runs))
	}
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 || len(live[0])+len(live[1])+len(live[2]) != 3 {
		t.Fatalf("live %+v", live)
	}
	if n := probeUsers(e); n != 3 {
		t.Fatalf("probe_user on %d members, want 3", n)
	}
	fw.mu.Lock()
	syncs := len(fw.syncs)
	fw.mu.Unlock()
	if syncs == 0 {
		t.Fatal("east-west routes not pushed before relying on them")
	}
}

// A cluster that ran with proxies moves to forwarder mode at its next deployment: the proxies
// are drained and stopped, and the events say clients reconnect once through the forwarder.
func TestRedisForwarderModeRetiresProxiesAtDeploy(t *testing.T) {
	fw := newFakeForwarder()
	e, bp := fwEnv(t, 3, fw)
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("legacy mode: proxies %+v", live[databases.ProxyMember])
	}
	for _, n := range []string{"node1", "node2", "node3"} {
		fw.set(n, true)
	}
	e.agents.reset()
	e.agents.setHook(handoverHook(e, "svc_x"))
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies kept: %+v", live[databases.ProxyMember])
	}
	if len(proxyRuns(e)) != 0 {
		t.Fatal("a proxy was started in forwarder mode")
	}
	evs := e.events(d2.ID)
	if strings.Count(evs, "reconnect once through the agent forwarder") != 3 || !strings.Contains(evs, "forwarders follow the new primary") {
		t.Fatalf("events:\n%s", evs)
	}
	waitCount(t, "gateway pushes before the proxies stop", bp.count, 1)
}

// A container of the environment that still resolves through HAProxy aliases (an application
// deployed before the agent resolver) keeps the proxies; so does a node without the forwarder.
func TestRedisForwarderModeNeedsEveryNodeAndNoLegacyConsumer(t *testing.T) {
	t.Run("legacy consumer", func(t *testing.T) {
		fw := newFakeForwarder("node1", "node2", "node3")
		e, _ := fwEnv(t, 3, fw)
		app := e.service("svc_app", nil)
		da := e.queue(app.ID, nil)
		e.wait(da.ID, core.DeployLive)
		appInst := e.instances(da.ID)[0]
		fw.mu.Lock()
		fw.legacy[appInst.NodeID] = []*agentpb.LegacyResolverEnv{{EnvId: strings.ToUpper(e.env), InstanceIds: []string{appInst.ID}, Containers: 1}}
		fw.mu.Unlock()
		redisCluster(e, "svc_x", 3)
		d := e.queue("svc_x", nil)
		e.wait(d.ID, core.DeployLive)
		if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
			t.Fatalf("proxies %+v", live[databases.ProxyMember])
		}
		if evs := e.events(d.ID); !strings.Contains(evs, "still reach the database through the HAProxy proxies: service \"app\"") {
			t.Fatalf("events:\n%s", evs)
		}
		if probeUsers(e) != 0 {
			t.Fatal("probe users created without forwarder mode")
		}
	})
	t.Run("own legacy members only", func(t *testing.T) {
		fw := newFakeForwarder()
		e, _ := fwEnv(t, 3, fw)
		redisCluster(e, "svc_x", 3)
		d1 := e.queue("svc_x", nil)
		e.wait(d1.ID, core.DeployLive)
		// The database's own old members and proxies do not count (for replaced replicas still in
		// a lagging report, see "replaced members still reported").
		fw.mu.Lock()
		for m, is := range e.live("svc_x") {
			if m != databases.ProxyMember && m != e.primaryOf("svc_x") {
				continue
			}
			for _, i := range is {
				fw.legacy[i.NodeID] = append(fw.legacy[i.NodeID], &agentpb.LegacyResolverEnv{EnvId: e.env, InstanceIds: []string{i.ID}, Containers: 1})
			}
		}
		for _, n := range []string{"node1", "node2", "node3"} {
			fw.capable[n] = true
		}
		fw.mu.Unlock()
		e.agents.setHook(handoverHook(e, "svc_x"))
		d2 := e.queue("svc_x", nil)
		e.wait(d2.ID, core.DeployLive)
		if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
			t.Fatalf("proxies %d\n%s", len(live[databases.ProxyMember]), e.events(d2.ID))
		}
	})
	t.Run("replaced members still reported", func(t *testing.T) {
		// The heartbeat lags: every old member (replaced replicas included, already stopped in
		// the store when the deployment decides) is still listed as a legacy container.
		fw := newFakeForwarder()
		e, _ := fwEnv(t, 3, fw)
		redisCluster(e, "svc_x", 3)
		d1 := e.queue("svc_x", nil)
		e.wait(d1.ID, core.DeployLive)
		fw.mu.Lock()
		for _, is := range e.live("svc_x") {
			for _, i := range is {
				fw.legacy[i.NodeID] = append(fw.legacy[i.NodeID], &agentpb.LegacyResolverEnv{EnvId: e.env, InstanceIds: []string{i.ID}, Containers: 1})
			}
		}
		for _, n := range []string{"node1", "node2", "node3"} {
			fw.capable[n] = true
		}
		fw.mu.Unlock()
		e.agents.setHook(handoverHook(e, "svc_x"))
		d2 := e.queue("svc_x", nil)
		e.wait(d2.ID, core.DeployLive)
		if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
			t.Fatalf("proxies %d\n%s", len(live[databases.ProxyMember]), e.events(d2.ID))
		}
	})
	t.Run("mixed nodes", func(t *testing.T) {
		fw := newFakeForwarder("node1", "node2")
		e, _ := fwEnv(t, 3, fw)
		redisCluster(e, "svc_x", 3)
		d := e.queue("svc_x", nil)
		e.wait(d.ID, core.DeployLive)
		if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
			t.Fatalf("proxies %+v", live[databases.ProxyMember])
		}
		for _, r := range proxyRuns(e) {
			if !slices.Contains(r.GetNetworkAliases(), "x") {
				t.Fatalf("legacy proxy aliases %v", r.GetNetworkAliases())
			}
		}
	})
	t.Run("not reported yet", func(t *testing.T) {
		fw := newFakeForwarder("node1", "node2", "node3")
		fw.unknown["node2"] = true
		e, _ := fwEnv(t, 3, fw)
		redisCluster(e, "svc_x", 3)
		d := e.queue("svc_x", nil)
		e.wait(d.ID, core.DeployLive)
		if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
			t.Fatalf("proxies %+v", live[databases.ProxyMember])
		}
	})
}

// External access in forwarder mode: no proxy at all. The deployment reserves the port, issues
// the certificate and pushes the external-port node's set (whose dataplane serves the port).
// An agent whose dataplane cannot serve it keeps the database on proxies, one publishing the
// port; once it can, the background pass retires them all, that one included, and moves the
// port to the dataplane. A dataplane that does not answer holds everything where it is.
func TestRedisForwarderModeExternalViaDataplane(t *testing.T) {
	fw := newFakeForwarder("node1", "node2")
	e, _ := fwEnv(t, 2, fw)
	redisCluster(e, "svc_x", 2)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_x", Enabled: true, RequestedPort: 26379, Port: 26379})
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	if runs := proxyRuns(e); len(runs) != 0 {
		t.Fatalf("proxies started: %d", len(runs))
	}
	a := e.external("svc_x")
	if a.NodeID == "" || a.Port != 26379 || a.TLSCertPEM == "" || len(a.TLSKeySealed) <= 12 || !a.TLS {
		t.Fatalf("external access not prepared: node %q port %d cert %v", a.NodeID, a.Port, a.TLSCertPEM != "")
	}
	if fw.synced(a.NodeID) == 0 {
		t.Fatal("the external-port node's set was not pushed")
	}
	if evs := e.events(d1.ID); !strings.Contains(evs, "External TLS port 26379 is served by the agent's dataplane") {
		t.Fatalf("events:\n%s", evs)
	}
	if holds, _ := e.st.Org(e.org).ExternalHolds(context.Background(), "svc_x"); len(holds) != 0 {
		t.Fatalf("holds %+v", holds)
	}

	// The external-port node's dataplane cannot serve it: proxies, one with the port.
	fw.mu.Lock()
	fw.noTLS[a.NodeID] = true
	fw.mu.Unlock()
	e.agents.reset()
	e.agents.setHook(handoverHook(e, "svc_x"))
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	runs := proxyRuns(e)
	published := 0
	for _, r := range runs {
		if !slices.Contains(r.GetNetworkAliases(), "x") {
			t.Fatalf("proxy aliases %v", r.GetNetworkAliases())
		}
		if len(r.GetExternalPorts()) > 0 {
			published++
		}
	}
	if len(runs) != 2 || published != 1 {
		t.Fatalf("proxies %d, publishing %d", len(runs), published)
	}
	if evs := e.events(d2.ID); !strings.Contains(evs, "cannot serve the database's external TLS port itself") {
		t.Fatalf("events:\n%s", evs)
	}
	e.settle()
	ctx := context.Background()

	// The dataplane can now, but does not answer: the pass waits.
	fw.mu.Lock()
	delete(fw.noTLS, a.NodeID)
	fw.down[a.NodeID] = true
	fw.mu.Unlock()
	e.o.forwarderPass(ctx)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("proxies retired while a dataplane is down: %+v", live[databases.ProxyMember])
	}
	// Back: every proxy goes, the one publishing the port included, and the port moves.
	fw.mu.Lock()
	delete(fw.down, a.NodeID)
	fw.mu.Unlock()
	before := fw.synced(a.NodeID)
	e.o.forwarderPass(ctx)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies not retired: %+v", live[databases.ProxyMember])
	}
	if holds, _ := e.st.Org(e.org).ExternalHolds(ctx, "svc_x"); len(holds) != 0 {
		t.Fatalf("holds %+v", holds)
	}
	if fw.synced(a.NodeID) <= before {
		t.Fatal("the external-port node was not synced after its proxy stopped")
	}
}

// The background pass retires proxies once forwarder mode holds (no deployment needed) and,
// when it stops holding, queues one redeploy that brings them back.
func TestRedisForwarderPassRetiresAndRestores(t *testing.T) {
	fw := newFakeForwarder()
	e, bp := fwEnv(t, 3, fw)
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	ctx := context.Background()

	// Not yet: nothing changes.
	e.o.forwarderPass(ctx)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies %+v", live[databases.ProxyMember])
	}
	for _, n := range []string{"node1", "node2", "node3"} {
		fw.set(n, true)
	}
	e.agents.reset()
	e.o.forwarderPass(ctx)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies not retired: %+v", live[databases.ProxyMember])
	}
	if probeUsers(e) != 3 || len(e.agents.cmds("stop")) != 3 {
		t.Fatalf("probe users %d, stops %d", probeUsers(e), len(e.agents.cmds("stop")))
	}
	waitCount(t, "gateway pushes", bp.count, 1)
	if ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5); ds[0].ID != d1.ID {
		t.Fatal("retiring proxies queued a deployment")
	}

	// Rollback: a node stops forwarding. One redeploy is queued, and only one.
	fw.set("node3", false)
	e.o.forwarderPass(ctx)
	e.o.forwarderPass(ctx)
	ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5)
	if len(ds) != 2 || ds[0].Trigger != "config" {
		t.Fatalf("deployments %+v", ds)
	}
	e.agents.setHook(handoverHook(e, "svc_x"))
	e.wait(ds[0].ID, core.DeployLive)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies not restored: %+v", live[databases.ProxyMember])
	}
	if evs := e.events(ds[0].ID); !strings.Contains(evs, "Queued to start the database proxies again: the agent on node node3 does not forward databases itself (") {
		t.Fatalf("events:\n%s", evs)
	}
	e.settle()
	// Proxies are back: the pass leaves the database alone.
	e.o.forwarderPass(ctx)
	if ds2, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5); len(ds2) != 2 {
		t.Fatalf("deployments %+v", ds2)
	}
}

// A redeploy the pass queued to bring proxies back that fails is retried after the backoff:
// legacy consumers must not stay without proxies for good.
func TestRedisForwarderRestoreRetriedAfterFailure(t *testing.T) {
	fw := newFakeForwarder("node1", "node2", "node3")
	e := newTestEnv(t, 3)
	e.stop()
	e.fw = fw
	var offset atomic.Int64
	e.start(func(c *Config) { c.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) } })
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	ctx := context.Background()
	fw.set("node3", false) // a node rolled back: the proxies must come back
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			return nil, errors.New("image pull failed"), true
		}
		return nil, nil, false
	})
	e.o.forwarderPass(ctx)
	ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5)
	if len(ds) != 2 {
		t.Fatalf("deployments %+v", ds)
	}
	e.wait(ds[0].ID, core.DeployFailed)
	e.o.forwarderPass(ctx) // within the backoff: nothing
	if ds2, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5); len(ds2) != 2 {
		t.Fatalf("retried within the backoff: %+v", ds2)
	}
	offset.Store(int64(forwarderRestoreBackoff + time.Minute))
	e.agents.setHook(handoverHook(e, "svc_x"))
	e.o.forwarderPass(ctx)
	ds3, _ := e.st.Org(e.org).Deployments(ctx, "svc_x", e.env, 5)
	if len(ds3) != 3 || ds3[0].Trigger != "config" {
		t.Fatalf("the failed restore was not retried: %+v", ds3)
	}
	e.wait(ds3[0].ID, core.DeployLive)
}

// Retiring proxies waits for the consumers' re-push before stopping them: a gateway still
// pointing at a stopped proxy would fail its clients.
func TestRedisForwarderRetireWaitsForRepush(t *testing.T) {
	fw := newFakeForwarder()
	e := newTestEnv(t, 3)
	e.stop()
	e.fw = fw
	var pushed atomic.Bool
	e.hooks.DatabaseBackendsChanged = func(string, core.Service, core.Environment) {
		time.Sleep(150 * time.Millisecond)
		pushed.Store(true)
	}
	e.start()
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	for _, n := range []string{"node1", "node2", "node3"} {
		fw.set(n, true)
	}
	var early atomic.Int32
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetStop() != nil && !pushed.Load() {
			early.Add(1)
		}
		return nil, nil, false
	})
	e.o.forwarderPass(context.Background())
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies not retired: %+v", live[databases.ProxyMember])
	}
	if n := early.Load(); n != 0 {
		t.Fatalf("%d proxies stopped before the consumers were re-pushed", n)
	}
}
