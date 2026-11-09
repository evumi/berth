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
	"github.com/evumi/berth/internal/panel/store"
)

// forwardedRedis runs a two-member Redis on node1 and node2 (us-west) in forwarder mode, its
// proxies retired.
func forwardedRedis(t *testing.T, e *tenv, fw *fakeForwarder) {
	t.Helper()
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "us-west"})
	redisCluster(e, "svc_x", 2)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	fw.set("node1", true)
	fw.set("node2", true)
	e.o.forwarderPass(context.Background())
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies not retired: %+v", live[databases.ProxyMember])
	}
}

func latestDeployment(t *testing.T, e *tenv) core.Deployment {
	t.Helper()
	ds, err := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 1)
	if err != nil || len(ds) == 0 {
		t.Fatalf("deployments %v %v", ds, err)
	}
	return ds[0]
}

// The regions were changed to one that cannot run the members now (saving only warns), then an
// agent rolls back: the redeploy that restores the proxies must not be refused by the region
// move, which nothing asked for. It restarts the members where they are, with their proxies.
func TestRedisForwarderRestoreNotBlockedByRegions(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 2, fw)
	forwardedRedis(t, e, fw)
	setDeployRegions(t, e, "svc_x", 0, "hk") // no worker in hk
	fw.set("node1", false)
	e.agents.setHook(handoverHook(e, "svc_x"))
	e.o.forwarderPass(context.Background())
	d := latestDeployment(t, e)
	if d.Trigger != "config" {
		t.Fatalf("no restore queued: %+v", d)
	}
	if got := e.wait(d.ID, core.DeployLive); got == nil {
		t.Fatalf("restore did not go live:\n%s", e.events(d.ID))
	}
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("proxies not restored: %+v\n%s", live[databases.ProxyMember], e.events(d.ID))
	}
	for _, m := range e.members("svc_x") {
		if m.NodeID != "node1" && m.NodeID != "node2" {
			t.Fatalf("member moved: %+v", m)
		}
	}
	// The next ordinary deployment still applies the regions (and fails, as hk is empty).
	if d2 := e.wait(e.queue("svc_x", nil).ID, core.DeployFailed); !strings.Contains(d2.Error, "deployment regions hk") {
		t.Fatalf("ordinary deployment after the restore: %q", d2.Error)
	}
}

// The last deployment was the owner's and failed: the pass still restores the proxies when an
// agent rolls back (the decision follows what runs, not who queued the last deployment).
func TestRedisForwarderRestoreAfterSomeoneElsesFailedDeployment(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 2, fw)
	forwardedRedis(t, e, fw)
	setDeployRegions(t, e, "svc_x", 0, "hk")
	if d := e.wait(e.queue("svc_x", nil).ID, core.DeployFailed); d == nil {
		t.Fatal("the owner's deployment did not fail")
	}
	fw.set("node1", false)
	e.agents.setHook(handoverHook(e, "svc_x"))
	e.o.forwarderPass(context.Background())
	d := latestDeployment(t, e)
	if d.Trigger != "config" || d.Status.Terminal() {
		t.Fatalf("no restore queued after a failed deployment: %+v", d)
	}
	e.wait(d.ID, core.DeployLive)
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("proxies not restored: %+v", live[databases.ProxyMember])
	}
}

// Restores that keep failing stop after 3 attempts, each after the backoff.
func TestRedisForwarderRestoreAttemptsCapped(t *testing.T) {
	fw := newFakeForwarder()
	e := newTestEnv(t, 2)
	e.stop()
	e.fw = fw
	var offset atomic.Int64
	e.start(func(c *Config) { c.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) } })
	forwardedRedis(t, e, fw)
	fw.set("node1", false)
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			return nil, errors.New("image pull failed"), true
		}
		return nil, nil, false
	})
	ctx := context.Background()
	queued := 0
	for i := 0; i < maxProxyRestores+2; i++ {
		offset.Add(int64(forwarderRestoreBackoff + time.Minute))
		before := latestDeployment(t, e).ID
		e.o.forwarderPass(ctx)
		d := latestDeployment(t, e)
		if d.ID == before {
			continue
		}
		queued++
		e.wait(d.ID, core.DeployFailed)
	}
	if queued != maxProxyRestores {
		t.Fatalf("queued %d restore(s), want %d", queued, maxProxyRestores)
	}
}

// In forwarder mode the agents probe only the members the gateways, KV and queue entries list.
// A switchover to a member this deployment added (moving into the regions) must re-push those
// lists first: otherwise, once the listed members are demoted and removed, they find no master
// until the deployment's end or the next resync.
func TestRedisForwarderSwitchoverRepushesMembersFirst(t *testing.T) {
	fw := newFakeForwarder("node1", "node2")
	e := newTestEnv(t, 2)
	e.stop()
	e.fw = fw
	var mu sync.Mutex
	var order []string
	note := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}
	e.hooks.DatabaseBackendsChanged = func(string, core.Service, core.Environment) { note("push") }
	e.start()
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	redisCluster(e, "svc_r", 1)
	setDeployRegions(t, e, "svc_r", 0, "hk")
	e.wait(e.queue("svc_r", nil).ID, core.DeployLive)
	e.settle()
	hand := handoverHook(e, "svc_r")
	mu.Lock()
	order = nil
	mu.Unlock()
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "handover" {
			note("handover")
		}
		if m.GetStop() != nil && n == "node2" {
			note("stop node2")
		}
		return hand(n, m)
	})
	setDeployRegions(t, e, "svc_r", 0, "us-west")
	d := e.queue("svc_r", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	var got []string
	for i := 0; i < 200; i++ { // the push after the evacuation is asynchronous
		mu.Lock()
		got = slices.Clone(order)
		mu.Unlock()
		if s := slices.Index(got, "stop node2"); s >= 0 && slices.Contains(got[s:], "push") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	h := slices.Index(got, "handover")
	if h < 0 {
		t.Fatalf("no switchover: %v\n%s", got, e.events(d.ID))
	}
	if !slices.Contains(got[:h], "push") {
		t.Fatalf("member lists not re-pushed before the switchover: %v", got)
	}
	s := slices.Index(got, "stop node2")
	if s < 0 || !slices.Contains(got[s:], "push") {
		t.Fatalf("member lists not re-pushed after the outside member was removed: %v", got)
	}
}

// A deployment that moves the external port from a proxy into the dataplane pushes the member
// lists before that proxy stops, and its switchover does not push (and wait) again: clients of
// the stopped proxy reconnect right then, and a wait would land them on the old primary, to be
// closed a second time by the switchover (TestAgentNetUpgrade step 4).
func TestRedisForwarderPublishedProxyRetiredWithoutSecondPush(t *testing.T) {
	// One node, as on a single-node install: the published proxy is the only one.
	fw := newFakeForwarder("node1")
	e := newTestEnv(t, 1)
	e.stop()
	e.fw = fw
	var mu sync.Mutex
	var order []string
	note := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}
	e.hooks.DatabaseBackendsChanged = func(string, core.Service, core.Environment) { note("push") }
	e.start()
	redisCluster(e, "svc_x", 2)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_x", Enabled: true, RequestedPort: 26379, Port: 26379})
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	a := e.external("svc_x")
	// The external-port node's dataplane cannot serve the port: proxies, one publishing it.
	fw.mu.Lock()
	fw.noTLS[a.NodeID] = true
	fw.mu.Unlock()
	e.agents.setHook(handoverHook(e, "svc_x"))
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	proxies := map[string]bool{}
	for _, p := range e.live("svc_x")[databases.ProxyMember] {
		proxies[p.ContainerID] = true
	}
	if len(proxies) != 1 {
		t.Fatalf("proxies %v", proxies)
	}
	// Now it can: the next deployment retires the proxies and switches the primary over.
	fw.mu.Lock()
	delete(fw.noTLS, a.NodeID)
	fw.mu.Unlock()
	mu.Lock()
	order = nil
	mu.Unlock()
	hand := handoverHook(e, "svc_x")
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "handover" {
			note("handover")
		}
		if s := m.GetStop(); s != nil && proxies[s.GetContainerId()] {
			note("stop proxy")
		}
		return hand(n, m)
	})
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	// Another proxy would be retired the ordinary way (its own push, then its stop); after the
	// last stop the switchover follows at once.
	s, h := slices.Index(got, "stop proxy"), slices.Index(got, "handover")
	last := -1
	for i, g := range got {
		if g == "stop proxy" {
			last = i
		}
	}
	if s < 0 || h < 0 {
		t.Fatalf("no proxy stop or no switchover: %v\n%s", got, e.events(d.ID))
	}
	if !slices.Contains(got[:s], "push") {
		t.Fatalf("member lists not pushed before the proxy stopped: %v", got)
	}
	if last < h && slices.Contains(got[last:h], "push") {
		t.Fatalf("a push (and wait) between the last proxy stop and the switchover: %v", got)
	}
}
