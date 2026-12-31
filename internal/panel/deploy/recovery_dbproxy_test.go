package deploy

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// A node reboot leaves a one-member Postgres and its pgbouncer proxy exited, both still healthy
// in the store. Nothing else starts them again, so both are recoverable: the member on its own
// node with its own volume, the proxy (which mounts none) without blocking it.
func TestRecoveryOneMemberDatabaseAfterReboot(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 1)
	pgCluster(e, "svc_db1", 1)
	e.wait(e.queue("svc_db1", nil).ID, core.DeployLive)
	// A redeploy keeps the proxy, which then carries the first deployment.
	e.wait(e.queue("svc_db1", nil).ID, core.DeployLive)
	e.settle()
	live := e.live("svc_db1")
	if len(live[0]) != 1 || len(live[databases.ProxyMember]) != 1 {
		t.Fatalf("live instances: %v", live)
	}
	member, proxy := live[0][0], live[databases.ProxyMember][0]
	if proxy.DeploymentID == member.DeploymentID {
		t.Fatal("the redeploy replaced the proxy; this test needs one kept from the first deployment")
	}
	for _, inst := range []core.Instance{member, proxy} {
		if got, why := e.o.recoverable(ctx, inst, inst.ContainerID); got == nil {
			t.Fatalf("%s (member %d) not recoverable: %s", inst.ID, inst.Member, why)
		}
	}

	// The reconnect Hello reports both exited: both are started, one after the other.
	ra := &recoverAgent{outcome: "started"}
	e.agents.setHook(ra.hook)
	n, _ := e.st.System().Node(ctx, "node1")
	e.o.OnHello(ctx, *n, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
		{InstanceId: member.ID, ContainerId: member.ContainerID, State: "exited", BackendAddr: member.BackendAddr},
		{InstanceId: proxy.ID, ContainerId: proxy.ContainerID, State: "exited", BackendAddr: proxy.BackendAddr},
	}})
	waitRecovers(t, e, ra, 2)
}

// Postgres members keep their roles (nothing promotes behind a deployment), so each is restarted
// in place, its own volume blocking nobody else; Redis members, which the panel promotes when a
// node goes away, are left to a redeploy.
func TestRecoveryOfReplicatedDatabaseMembers(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_db2", 2)
	e.wait(e.queue("svc_db2", nil).ID, core.DeployLive)
	e.settle()
	for m, is := range e.live("svc_db2") {
		if got, why := e.o.recoverable(context.Background(), is[0], is[0].ContainerID); got == nil {
			t.Fatalf("postgres member %d not recoverable: %s", m, why)
		}
	}
	r := newTestEnv(t, 2)
	redisCluster(r, "svc_rd", 2)
	r.wait(r.queue("svc_rd", nil).ID, core.DeployLive)
	r.settle()
	for m, is := range r.live("svc_rd") {
		got, _ := r.o.recoverable(context.Background(), is[0], is[0].ContainerID)
		if (got != nil) != (m == databases.ProxyMember) {
			t.Fatalf("redis member %d recoverable = %v", m, got != nil)
		}
	}
}

// A reboot of a node with members of a multi-member Redis (the panel promotes its replicas): the reconnect Hello starts the
// node's proxy in place and queues one redeploy of the cluster (its own recovery) for the
// member, never starting a member in place.
func TestHelloQueuesRedeployForReplicatedDatabase(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 2)
	redisCluster(e, "svc_db3", 2)
	e.wait(e.queue("svc_db3", nil).ID, core.DeployLive)
	e.settle()
	ra := &recoverAgent{outcome: "started"}
	e.agents.setHook(ra.hook)
	e.o.mu.Lock()
	e.o.held["svc_db3|"]++ // keep the queued redeploy from running in this test
	e.o.mu.Unlock()
	var exited []*agentpb.RunningContainer
	proxies := map[string]bool{}
	live := e.live("svc_db3")
	node := live[1][0].NodeID // the rebooted node: the one with member 1
	for m, is := range live {
		if m != 1 && m != databases.ProxyMember {
			continue
		}
		for _, i := range is {
			if i.NodeID == node {
				exited = append(exited, &agentpb.RunningContainer{InstanceId: i.ID, ContainerId: i.ContainerID, State: "exited", BackendAddr: i.BackendAddr})
				proxies[i.ID] = m == databases.ProxyMember
			}
		}
	}
	if len(exited) == 0 {
		t.Fatal("no member to stop")
	}
	n, _ := e.st.System().Node(ctx, node)
	hello := &agentpb.Hello{NodeId: node, Containers: exited}
	e.o.OnHello(ctx, *n, hello)
	e.o.OnHello(ctx, *n, hello) // a second reconnect queues nothing more
	e.o.bg.Wait()
	ds, err := e.st.Org(e.org).Deployments(ctx, "svc_db3", e.env, 20)
	if err != nil {
		t.Fatal(err)
	}
	queued := 0
	for _, d := range ds {
		if d.Status == core.DeployQueued && d.Trigger == "config" {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("queued %d redeploys, want 1", queued)
	}
	ra.mu.Lock()
	defer ra.mu.Unlock()
	if len(ra.sent) == 0 {
		t.Fatal("the proxy was not started in place")
	}
	for _, rc := range ra.sent {
		if !proxies[rc.GetInstanceId()] {
			t.Fatalf("member %s was started in place", rc.GetInstanceId())
		}
	}
}

// The health check takes a restarted proxy out of the routes for a while. A panel restart or a
// Hello at that moment must not take it for a leftover of the deployment that created it.
func TestSweepKeepsAWithdrawnProxy(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status core.DeployStatus // of the deployment that created the proxy
		second bool              // another proxy serves on the node
		state  core.InstanceState
		want   core.InstanceState
	}{
		{"kept across a deployment", core.DeploySuperseded, false, core.InstanceHealthy, core.InstanceHealthy},
		{"left serving by a failed deployment", core.DeployFailed, false, core.InstanceHealthy, core.InstanceHealthy},
		{"next to the proxy that serves", core.DeploySuperseded, true, core.InstanceHealthy, core.InstanceStopped},
		{"draining", core.DeploySuperseded, false, core.InstanceDraining, core.InstanceStopped},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			e := newTestEnv(t, 1)
			pgCluster(e, "svc_db1", 1)
			e.wait(e.queue("svc_db1", nil).ID, core.DeployLive)
			e.wait(e.queue("svc_db1", nil).ID, core.DeployLive)
			e.settle()
			os := e.st.Org(e.org)
			proxy := e.live("svc_db1")[databases.ProxyMember][0]
			if err := os.UpdateDeploymentStatus(ctx, proxy.DeploymentID, core.DeploySuperseded, tt.status, "", e.o.cfg.Now()); err != nil && tt.status != core.DeploySuperseded {
				t.Fatal(err)
			}
			if tt.second {
				other := proxy
				other.ID, other.ContainerID = "ins_other", "ctr-other"
				if err := os.CreateInstance(ctx, &other); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.UpdateInstanceRouting(ctx, proxy.ID, core.InstanceHealthy, tt.state, 0); err != nil {
				t.Fatal(err)
			}
			e.o.mu.Lock()
			clear(e.o.inflight) // the restarted panel does not know what earlier deployments started
			e.o.mu.Unlock()
			for _, node := range []string{"", "node1"} { // a panel start, a Hello
				e.o.sweepLeftovers(ctx, node)
			}
			if got, err := os.Instance(ctx, proxy.ID); err != nil || got.State != tt.want {
				t.Fatalf("proxy = %+v, %v; want %s", got, err, tt.want)
			}
		})
	}
}
