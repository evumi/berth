package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// Turning external access off queues a redeploy. If that redeploy fails before the old
// container is stopped (here: the image pull), the old container still publishes the port, so
// the port stays reserved on its node ("closing") and no other database is given it.
func TestDisableThenFailedRedeployKeepsPortReserved(t *testing.T) {
	e := newTestEnv(t, 1)
	dbService(e, "svc_pg")
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432, RequestedPort: 25432})
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	old := externalRun(e) // the database proxy publishes the port
	if len(old.msg.GetRun().GetExternalPorts()) != 1 {
		t.Fatal("setup: no external port")
	}
	oldCtr := "ctr-" + old.msg.GetRun().GetInstanceId()
	holds, err := e.st.Org(e.org).ExternalHolds(context.Background(), "svc_pg")
	if err != nil || len(holds) != 1 || holds[0].Port != 25432 || holds[0].NodeID != old.node || holds[0].ContainerPort != 6432 {
		t.Fatalf("hold recorded before the start: %+v %v", holds, err)
	}

	a := e.external("svc_pg")
	a.Enabled = false
	e.setExternal(a)
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if _, ok := m.Cmd.(*agentpb.PanelMessage_Pull); ok {
			return nil, errors.New("toomanyrequests: pull rate limit"), true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_pg", func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d2.ID, core.DeployFailed)

	for _, s := range e.agents.cmds("stop") {
		if s.msg.GetStop().GetContainerId() == oldCtr {
			t.Fatal("setup: the old container was stopped")
		}
	}
	e.agents.mu.Lock()
	running := e.agents.running[oldCtr]
	e.agents.mu.Unlock()
	if !running {
		t.Fatal("setup: the old container is not running")
	}
	used, err := e.st.System().ExternalPortsInUse(context.Background(), old.node, "svc_other")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(used, 25432) {
		t.Fatalf("the running container's port is not reserved on its node: %v", used)
	}
	dbService(e, "svc_pg2")
	b := &store.ExternalAccess{ServiceID: "svc_pg2", Enabled: true, RequestedPort: 25432, NodeID: old.node}
	if err := dbexternal.Assign(context.Background(), e.st, e.org, b, dbexternal.Policy{}); !errors.Is(err, dbexternal.ErrPortTaken) {
		t.Fatalf("another database got the port the old container still publishes: %v", err)
	}

	// A deployment without the port replaces the container: the port is free again.
	e.agents.setHook(nil)
	d3 := e.queue("svc_pg", func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d3.ID, core.DeployLive)
	if hs, _ := e.st.Org(e.org).ExternalHolds(context.Background(), "svc_pg"); len(hs) != 0 {
		t.Fatalf("holds after the replacement: %+v", hs)
	}
	if err := dbexternal.Assign(context.Background(), e.st, e.org, b, dbexternal.Policy{}); err != nil {
		t.Fatalf("port not released after the replacement: %v", err)
	}
}

// An external access pinned to a node that was removed is not a placement constraint: the
// database is placed normally (with an event saying so) and the port reserved there.
func TestExternalPinToRemovedNodeIgnored(t *testing.T) {
	e := newTestEnv(t, 1)
	dbService(e, "svc_pg")
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432, NodeID: "node_gone"})
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	if a := e.external("svc_pg"); a.NodeID != "node1" || a.Port != 25432 {
		t.Fatalf("reservation after placement %+v", a)
	}
	evs, err := e.st.Org(e.org).DeployEvents(context.Background(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		if strings.Contains(ev.Message, "node_gone, which no longer exists") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no warning event: %+v", evs)
	}
}
