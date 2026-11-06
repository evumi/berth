package deploy

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func (e *tenv) addNode(id, backendIP string) {
	e.t.Helper()
	if err := e.st.System().UpsertNode(context.Background(), &core.Node{ID: id, Status: core.NodeOnline, Worker: true, MemoryMB: 8000, BackendIP: backendIP}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) setReplicas(svc *core.Service, n int) {
	e.t.Helper()
	svc.Replicas = n
	if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
		e.t.Fatal(err)
	}
}

// stallReplicas makes every non-primary member report a replica that never connects.
func stallReplicas(e *tenv) {
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		dc := m.GetDatabaseControl()
		if dc.GetOp() != "status" {
			return nil, nil, false
		}
		e.agents.mu.Lock()
		primary := e.agents.primaries[dc.GetContainerId()]
		e.agents.mu.Unlock()
		if primary {
			return nil, nil, false
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Position: "0"}}}, nil, true
	})
}

// A primary started before its node joined the mesh publishes on loopback, which members on
// other nodes cannot dial. Scaling up restarts it on the mesh address first, then adds them.
func TestClusterScaleUpRepublishesLoopbackPrimary(t *testing.T) {
	e := newTestEnv(t, 1)
	svc := redisCluster(e, "svc_kv", 1)
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	e.settle()
	joinMesh(e)
	e.addNode("node2", "100.64.0.2")
	e.addNode("node3", "100.64.0.3")
	e.setReplicas(svc, 3)
	d := e.queue("svc_kv", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if ms := e.members("svc_kv"); len(ms) != 3 {
		t.Fatalf("members: %+v", ms)
	}
	nodes := map[string]bool{}
	for ord, is := range e.live("svc_kv") {
		if ord == databases.ProxyMember {
			continue
		}
		for _, i := range is {
			if core.LoopbackBackend(i.BackendAddr) {
				t.Fatalf("member %d still on %s", ord, i.BackendAddr)
			}
			nodes[i.NodeID] = true
		}
	}
	if len(nodes) != 3 {
		t.Fatalf("members on nodes %v, want one per node", nodes)
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "starting the members on other nodes") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// With no mesh address on the primary's node, a member elsewhere could never connect: the
// deployment says so at once instead of waiting for the copy.
func TestClusterScaleUpFailsWhenPrimaryUnreachable(t *testing.T) {
	e := newTestEnv(t, 1)
	svc := redisCluster(e, "svc_kv", 1)
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	e.settle()
	e.addNode("node2", "100.64.0.2")
	e.setReplicas(svc, 2)
	d := e.wait(e.queue("svc_kv", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "give that node a mesh address") {
		t.Fatalf("error %q", d.Error)
	}
}

// A copying member whose state never moves fails after memberStallTimeout, not memberSyncTimeout.
func TestClusterStalledMemberFails(t *testing.T) {
	e := newTestEnv(t, 2, fakeClock())
	svc := redisCluster(e, "svc_kv", 1)
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	e.settle()
	stallReplicas(e)
	e.setReplicas(svc, 2)
	start := e.o.cfg.Now()
	d := e.wait(e.queue("svc_kv", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "no replication progress") {
		t.Fatalf("error %q", d.Error)
	}
	if took := e.o.cfg.Now().Sub(start); took > memberStallTimeout+time.Minute {
		t.Fatalf("waited %s", took)
	}
}

// Cancelling while a member copies ends the run, so the next deployment is not left queued.
func TestClusterCancelDuringSyncFreesQueue(t *testing.T) {
	e := newTestEnv(t, 2)
	svc := redisCluster(e, "svc_kv", 1)
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	e.settle()
	stallReplicas(e)
	e.setReplicas(svc, 2)
	d := e.queue("svc_kv", nil)
	waitEvent(t, e, d.ID, "Adding database member 1")
	st := e.dep(d.ID).Status
	if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d.ID, st, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.Kick()
	waitEvent(t, e, d.ID, "Deployment cancelled")
	e.agents.setHook(handoverHook(e, "svc_kv"))
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	if ms := e.members("svc_kv"); len(ms) != 2 {
		t.Fatalf("members: %+v", ms)
	}
}

// The case behind a hung redeploy: members already on two nodes, all started before the nodes
// joined the mesh. The replica elsewhere waits while the primary restarts in place on the mesh
// address (no replica is on the new version to switch to), then it is replaced.
func TestClusterRedeployRepublishesLoopbackPrimary(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	redisCluster(e, "svc_kv", 2)
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	e.settle()
	on := map[string]bool{}
	for _, m := range e.members("svc_kv") {
		on[m.NodeID] = true
	}
	if len(on) != 2 {
		t.Fatalf("precondition: members %+v", e.members("svc_kv"))
	}
	// As if the primary had started before its node joined the mesh.
	p := e.live("svc_kv")[e.primaryOf("svc_kv")][0]
	_, port, _ := strings.Cut(p.BackendAddr, ":")
	if err := e.st.Org(e.org).UpdateInstanceAddr(ctx, p.ID, p.ContainerID, "127.0.0.1:"+port); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_kv", func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d.ID, core.DeployLive)
	e.settle()
	for ord, is := range e.live("svc_kv") {
		for _, i := range is {
			if ord != databases.ProxyMember && core.LoopbackBackend(i.BackendAddr) {
				t.Fatalf("member %d still on %s", ord, i.BackendAddr)
			}
		}
	}
	ev := e.events(d.ID)
	for _, want := range []string{"primary restarts in place", "starting the members on other nodes"} {
		if !strings.Contains(ev, want) {
			t.Fatalf("no %q in timeline:\n%s", want, ev)
		}
	}
}

// A proxy on another node than a loopback-published primary cannot resolve it, so a replacement
// started there before the primary is republished fails its health check ("no server
// available"). Outdated proxies on such nodes are replaced only after the primary moves.
func TestClusterRedeployDefersRemoteProxies(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	redisCluster(e, "svc_kv", 2)
	e.wait(e.queue("svc_kv", nil).ID, core.DeployLive)
	e.settle()
	pi := e.live("svc_kv")[e.primaryOf("svc_kv")][0]
	_, port, _ := strings.Cut(pi.BackendAddr, ":")
	if err := e.st.Org(e.org).UpdateInstanceAddr(ctx, pi.ID, pi.ContainerID, "127.0.0.1:"+port); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	handover := handoverHook(e, "svc_kv")
	var mu sync.Mutex
	early, remote := false, 0
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: "# berth-redis-proxy 000000000000"}}}, nil, true
		}
		if run := m.GetRun(); run != nil && run.GetImage() == databases.HAProxyImage && node != pi.NodeID {
			mu.Lock()
			remote++
			for _, i := range e.live("svc_kv")[e.primaryOf("svc_kv")] {
				if core.LoopbackBackend(i.BackendAddr) {
					early = true
				}
			}
			mu.Unlock()
		}
		return handover(node, m)
	})
	d := e.queue("svc_kv", func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d.ID, core.DeployLive)
	e.settle()
	mu.Lock()
	defer mu.Unlock()
	if early || remote != 1 {
		t.Fatalf("remote proxy started %d time(s), before the primary moved: %t\n%s", remote, early, e.events(d.ID))
	}
	proxies := e.live("svc_kv")[databases.ProxyMember]
	if len(proxies) != 2 {
		t.Fatalf("proxies %+v", proxies)
	}
	for _, p := range proxies {
		if p.DeploymentID != d.ID {
			t.Fatalf("proxy %s on node %s is from %s", p.ID, p.NodeID, p.DeploymentID)
		}
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "starting the members on other nodes") {
		t.Fatalf("timeline:\n%s", ev)
	}
}
