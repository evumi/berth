package deploy

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

// A container Docker restarted onto another port (created by an agent without fixed ports)
// moves its instance: the start event's address is stored and routes follow it. Only the
// instance's own container on its own node may move it.
func TestStartEventFollowsRestartedContainer(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_rs", nil)
	d := e.queue("svc_rs", nil)
	e.wait(d.ID, core.DeployLive)
	inst := e.instances(d.ID)[0]
	before := inst.BackendAddr

	refused := []struct {
		name string
		node string
		ev   *agentpb.ContainerEvent
	}{
		{"other node", "node9", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start", BackendAddr: "127.0.0.1:40001"}},
		{"other container", "node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: "ctr-stray", Action: "start", BackendAddr: "127.0.0.1:40002"}},
		{"no address", "node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"}},
		{"not a start", "node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop", BackendAddr: "127.0.0.1:40003"}},
		{"unknown instance", "node1", &agentpb.ContainerEvent{InstanceId: "ins_none", ContainerId: inst.ContainerID, Action: "start", BackendAddr: "127.0.0.1:40004"}},
	}
	for _, c := range refused {
		e.agents.reset()
		e.o.OnEvent(c.node, c.ev)
		if got := e.instances(d.ID)[0].BackendAddr; got != before {
			t.Fatalf("%s: address moved to %s", c.name, got)
		}
		if n := len(e.agents.cmds("routes")); n != 0 {
			t.Fatalf("%s: %d route pushes", c.name, n)
		}
	}

	// The same address again (a fixed port) changes nothing.
	e.agents.reset()
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start", BackendAddr: before})
	if n := len(e.agents.cmds("routes")); n != 0 {
		t.Fatalf("unchanged address: %d route pushes", n)
	}

	e.agents.reset()
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start", BackendAddr: "127.0.0.1:40000"})
	got := e.instances(d.ID)[0]
	if got.BackendAddr != "127.0.0.1:40000" || got.State != core.InstanceHealthy || got.Weight != inst.Weight {
		t.Fatalf("after restart: %+v", got)
	}
	routes := e.agents.cmds("routes")
	if len(routes) == 0 {
		t.Fatal("routes were not pushed")
	}
	y := string(routes[len(routes)-1].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(y, "127.0.0.1:40000") || strings.Contains(y, before) {
		t.Fatalf("routes still point at %s:\n%s", before, y)
	}
}

// A Hello that lists another container of the instance (a stray one) does not move it either.
func TestHelloIgnoresStrayContainerAddr(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_hs", nil)
	d := e.queue("svc_hs", nil)
	e.wait(d.ID, core.DeployLive)
	inst := e.instances(d.ID)[0]
	n, _ := e.st.System().Node(t.Context(), "node1")
	e.o.OnHello(t.Context(), *n, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
		{InstanceId: inst.ID, ContainerId: "ctr-stray", State: "running", BackendAddr: "127.0.0.1:40005"},
	}})
	if got := e.instances(d.ID)[0].BackendAddr; got != inst.BackendAddr {
		t.Fatalf("address moved to %s", got)
	}
}

// Field report (v0.0.45/48 control-node migration): ingress B held a not-ready route for a
// service whose only replica runs on A while A was away. A reconnected with the same backend
// address, so nothing "changed", and only A was pushed routes: B answered 503 until an operator
// forced a full refresh. The panel here never saw A leave (no failover state), like a panel
// freshly restored on a new machine. For an ingress A and a worker-only A alike, the Hello
// alone must bring B back to the real backend.
func TestHelloWithSameAddressRestoresOtherIngress(t *testing.T) {
	for _, ingressA := range []bool{true, false} {
		t.Run(fmt.Sprintf("A ingress=%v", ingressA), func(t *testing.T) {
			e := newTestEnv(t, 2)
			ctx := t.Context()
			sys := e.st.System()
			// node1 is ingress B and runs nothing; node2 is A and runs the service.
			b := core.Node{ID: "node1", Status: core.NodeOnline, Ingress: true, MemoryMB: 8000, BackendIP: "10.0.0.1"}
			a := core.Node{ID: "node2", Status: core.NodeOnline, Worker: true, Ingress: ingressA, MemoryMB: 8000, BackendIP: "10.0.0.2"}
			for _, n := range []core.Node{b, a} {
				if err := sys.UpsertNode(ctx, &n); err != nil {
					t.Fatal(err)
				}
			}
			e.service("svc_s3", nil)
			d := e.queue("svc_s3", nil)
			e.wait(d.ID, core.DeployLive)
			inst := e.instances(d.ID)[0]
			if inst.NodeID != "node2" || inst.BackendAddr == "" {
				t.Fatalf("instance on %s at %q", inst.NodeID, inst.BackendAddr)
			}
			lastToB := func() string {
				var y string
				for _, s := range e.agents.cmds("routes") {
					if s.node == "node1" {
						y = string(s.msg.GetRoutes().GetTraefikYaml())
					}
				}
				return y
			}

			// A is away past any reconnect window: B is pushed routes without its backend.
			e.agents.mu.Lock()
			e.agents.offline["node2"] = true
			e.agents.mu.Unlock()
			a.Status = core.NodeOffline
			if err := sys.UpsertNode(ctx, &a); err != nil {
				t.Fatal(err)
			}
			if err := e.o.router.RefreshRoutes(ctx); err != nil {
				t.Fatal(err)
			}
			if y := lastToB(); strings.Contains(y, inst.BackendAddr) || !strings.Contains(y, routing.NotReadyRouterPrefix) {
				t.Fatalf("B should route to the not-ready page now:\n%s", y)
			}

			// A reconnects with the same address; nobody refreshes anything by hand.
			e.agents.mu.Lock()
			e.agents.offline["node2"] = false
			e.agents.mu.Unlock()
			a.Status, a.LastSeen = core.NodeOnline, time.Now()
			if err := sys.UpsertNode(ctx, &a); err != nil {
				t.Fatal(err)
			}
			e.o.OnHello(ctx, a, &agentpb.Hello{NodeId: "node2", Containers: []*agentpb.RunningContainer{
				{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "running", BackendAddr: inst.BackendAddr},
			}})
			if y := lastToB(); !strings.Contains(y, inst.BackendAddr) {
				t.Fatalf("B still lacks A's backend after A's Hello:\n%s", y)
			}
		})
	}
}

// An extra port that Docker restarted onto another host port moves with the instance (the
// service address need not change); a port the panel never recorded is not adopted.
func TestStartEventFollowsMovedExtraPort(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_xp", nil)
	d := e.queue("svc_xp", nil)
	e.wait(d.ID, core.DeployLive)
	inst := e.instances(d.ID)[0]
	if err := e.st.Org(inst.OrgID).UpdateInstanceExtraBackends(t.Context(), inst.ID, map[int]string{5001: "127.0.0.1:41001"}); err != nil {
		t.Fatal(err)
	}
	ev := func(extra map[int32]string) {
		e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start",
			BackendAddr: inst.BackendAddr, ExtraBackendAddrs: extra})
	}
	ev(map[int32]string{5001: "127.0.0.1:41001", 6000: "127.0.0.1:41002"})
	if x := e.instances(d.ID)[0].ExtraBackends; len(x) != 1 || x[5001] != "127.0.0.1:41001" {
		t.Fatalf("unrecorded port adopted: %v", x)
	}
	ev(map[int32]string{5001: "127.0.0.1:41003"})
	got := e.instances(d.ID)[0]
	if got.ExtraBackends[5001] != "127.0.0.1:41003" || got.BackendAddr != inst.BackendAddr {
		t.Fatalf("after restart: %+v", got)
	}
}

func TestMovedExtra(t *testing.T) {
	stored := map[int]string{5001: "a:1"}
	if _, ok := movedExtra(stored, nil); ok {
		t.Fatal("nothing reported, moved")
	}
	if _, ok := movedExtra(stored, map[int32]string{5001: "a:1"}); ok {
		t.Fatal("same address, moved")
	}
	if _, ok := movedExtra(nil, map[int32]string{5001: "a:2"}); ok {
		t.Fatal("unrecorded port adopted")
	}
	if x, ok := movedExtra(stored, map[int32]string{5001: "a:2"}); !ok || x[5001] != "a:2" || stored[5001] != "a:1" {
		t.Fatalf("moved %v %v, stored %v", x, ok, stored)
	}
}
