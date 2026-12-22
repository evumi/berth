package deploy

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func dbService(e *tenv, id string) *core.Service {
	return e.service(id, func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 5432, false, true
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17.11-alpine"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql/data"}}
	})
}

func (e *tenv) setExternal(a *store.ExternalAccess) {
	e.t.Helper()
	if err := e.st.Org(e.org).SetExternalAccess(context.Background(), a); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) external(svcID string) *store.ExternalAccess {
	e.t.Helper()
	a, err := e.st.Org(e.org).ExternalAccess(context.Background(), svcID)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

// externalRun is the last RunContainer that published external ports.
func externalRun(e *tenv) sent {
	e.t.Helper()
	runs := e.agents.cmds("run")
	for _, run := range slices.Backward(runs) {
		if len(run.msg.GetRun().GetExternalPorts()) > 0 {
			return run
		}
	}
	e.t.Fatal("no RunContainer published external ports")
	return sent{}
}

func lastRun(e *tenv) *agentpb.RunContainer {
	runs := e.agents.cmds("run")
	if len(runs) == 0 {
		e.t.Fatal("no RunContainer sent")
	}
	return runs[len(runs)-1].msg.GetRun()
}

// RunContainer carries external ports only for an enabled database in production; the port is
// reserved on the node the database lands on.
func TestExternalPortsOnlyForEnabledDatabases(t *testing.T) {
	e := newTestEnv(t, 2)
	for _, id := range []string{"node1", "node2"} {
		n, err := e.st.System().Node(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		n.ExternalAllowlist = true
		if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	dbService(e, "svc_pg")
	e.service("svc_web", nil)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432, RequestedPort: 25432, AllowCIDRs: []string{"203.0.113.0/24"}})
	// A row on a non-database service (the API refuses it) is ignored.
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_web", Enabled: true, Port: 25433, RequestedPort: 25433})

	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	run := lastRun(e)
	ext := run.GetExternalPorts()
	if len(ext) != 1 || ext[0].GetContainerPort() != 6432 || ext[0].GetHostPort() != 25432 || strings.Join(ext[0].GetAllowCidrs(), ",") != "203.0.113.0/24" {
		t.Fatalf("external ports %v", ext)
	}
	if run.GetContainerPort() != 5432 {
		t.Fatal("the backend publish must stay")
	}
	node := e.agents.cmds("run")[0].node
	if a := e.external("svc_pg"); a.NodeID != node || a.Port != 25432 {
		t.Fatalf("reservation %+v, node %s", a, node)
	}
	if !strings.Contains(e.events(d.ID), "External port 25432 reserved on node") {
		t.Fatal(e.events(d.ID))
	}

	e.agents.reset()
	w := e.queue("svc_web", nil)
	e.wait(w.ID, core.DeployLive)
	if len(lastRun(e).GetExternalPorts()) != 0 {
		t.Fatal("a non-database got external ports")
	}

	// Disabled: recreated without them.
	a := e.external("svc_pg")
	a.Enabled = false
	e.setExternal(a)
	e.agents.reset()
	d2 := e.queue("svc_pg", func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d2.ID, core.DeployLive)
	if len(lastRun(e).GetExternalPorts()) != 0 {
		t.Fatal("disabled access still published")
	}

	// A preview environment never gets them.
	a.Enabled = true
	e.setExternal(a)
	prev := &core.Environment{ID: "env_prev", ProjectID: e.proj, Kind: core.EnvPreview, Name: "pr-1", Status: core.EnvActive}
	if err := e.st.Org(e.org).CreateEnvironment(context.Background(), prev); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	p := e.queue("svc_pg", func(d *core.Deployment) { d.EnvironmentID = prev.ID })
	e.wait(p.ID, core.DeployLive)
	if len(lastRun(e).GetExternalPorts()) != 0 {
		t.Fatal("a preview got external ports")
	}
}

// An enabled database stays on the node that holds its port (and its data volume).
func TestExternalPinsTheNode(t *testing.T) {
	e := newTestEnv(t, 3)
	dbService(e, "svc_pg")
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432, NodeID: "node3"})
	for range 2 {
		e.agents.reset()
		d := e.queue("svc_pg", nil)
		e.wait(d.ID, core.DeployLive)
		if n := e.agents.cmds("run")[0].node; n != "node3" {
			t.Fatalf("placed on %s", n)
		}
	}
	// The node is gone for good: the deployment fails and says why, instead of moving the database.
	if err := e.st.System().SetNodeStatus(context.Background(), "node3", core.NodeOffline, e.o.cfg.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_pg", nil)
	got := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "keeps this database on node node3") {
		t.Fatalf("error %q", got.Error)
	}
}

// A port taken on the placed node: auto picks another one, a custom port fails the deployment.
func TestExternalPortTakenAtPlacement(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	// Another org's database already holds 25432 on node1.
	if err := e.st.System().CreateOrg(ctx, &core.Org{ID: "org2"}, "usr2", nil); err != nil {
		t.Fatal(err)
	}
	other := &core.Service{ID: "svc_other", ProjectID: "prj2", Slug: "other", Source: core.Source{Type: core.SourceDatabase}}
	if err := e.st.Org("org2").CreateService(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Org("org2").SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: "svc_other", Enabled: true, Port: 25432, NodeID: "node1"}); err != nil {
		t.Fatal(err)
	}
	dbService(e, "svc_auto")
	dbService(e, "svc_custom")
	// Not placed yet, so the rows could be stored (the API would have refused the custom one).
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_auto", Enabled: true, Port: 25432})
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_custom", Enabled: true, RequestedPort: 25432})

	d := e.queue("svc_auto", nil)
	e.wait(d.ID, core.DeployLive)
	a := e.external("svc_auto")
	if a.Port == 25432 || a.Port < 20000 || a.Port > 29999 || a.NodeID != "node1" {
		t.Fatalf("auto repick %+v", a)
	}
	if got := lastRun(e).GetExternalPorts()[0].GetHostPort(); int(got) != a.Port {
		t.Fatalf("published %d, reserved %d", got, a.Port)
	}
	if !strings.Contains(e.events(d.ID), "was taken on node") {
		t.Fatal(e.events(d.ID))
	}

	c := e.queue("svc_custom", nil)
	got := e.wait(c.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "xternal port 25432 is already used by another database") || strings.Contains(got.Error, "org2") {
		t.Fatalf("error %q", got.Error)
	}
}

// An agent that ignores external_ports (older than the feature) fails the start.
func TestExternalNeedsAnAgentThatPublishes(t *testing.T) {
	e := newTestEnv(t, 1)
	dbService(e, "svc_pg")
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if r := m.GetRun(); r != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_Run{Run: &agentpb.RunContainerResult{
				ContainerId: "ctr-" + r.InstanceId, BackendAddr: "127.0.0.1:32999"}}}, nil, true
		}
		return nil, nil, false
	})
	d := e.queue("svc_pg", nil)
	got := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "did not publish external port 25432") {
		t.Fatalf("error %q", got.Error)
	}
}

func TestSetExternalAllowlistCommand(t *testing.T) {
	e := newTestEnv(t, 2)
	dbService(e, "svc_pg")
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432, NodeID: "node2"})
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	inst := e.instances(d.ID)[0]
	e.agents.reset()
	if err := e.o.SetExternalAllowlist(context.Background(), e.org, inst.ID, 25432, 5432, []string{"198.51.100.0/24"}, false); err != nil {
		t.Fatal(err)
	}
	var got *agentpb.SetExternalAllowlist
	var node string
	for _, s := range e.agents.log {
		if x := s.msg.GetExternalAllowlist(); x != nil {
			got, node = x, s.node
		}
	}
	if got == nil || node != "node2" || got.GetContainerId() != inst.ContainerID || got.GetInstanceId() != inst.ID ||
		got.GetExternalPorts()[0].GetHostPort() != 25432 || got.GetExternalPorts()[0].GetAllowCidrs()[0] != "198.51.100.0/24" {
		t.Fatalf("command %v to %s", got, node)
	}
	// Closed: the flag for current agents, sources no client has for older ones.
	e.agents.reset()
	if err := e.o.SetExternalAllowlist(context.Background(), e.org, inst.ID, 25432, 5432, []string{"198.51.100.0/24"}, true); err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, s := range e.agents.log {
		if x := s.msg.GetExternalAllowlist(); x != nil {
			got = x
		}
	}
	if got == nil || !got.GetExternalPorts()[0].GetClosed() || strings.Join(got.GetExternalPorts()[0].GetAllowCidrs(), ",") != "0.0.0.0/32,::/128" {
		t.Fatalf("closed command %v", got)
	}
	// Another org's instance id is not found.
	if err := e.o.SetExternalAllowlist(context.Background(), "org_other", inst.ID, 25432, 5432, nil, false); err == nil {
		t.Fatal("cross-org instance accepted")
	}
}
