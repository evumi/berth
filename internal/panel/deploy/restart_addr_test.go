package deploy

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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
