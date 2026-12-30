package deploy

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func helloLost(t *testing.T, e *tenv, inst core.Instance) {
	t.Helper()
	n, err := e.st.System().Node(context.Background(), inst.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	e.o.OnHello(context.Background(), *n, &agentpb.Hello{NodeId: inst.NodeID, Containers: []*agentpb.RunningContainer{
		{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "running", NetworkLost: true}}})
}

// A container running without its network looks fine to the engine: the panel has it
// reconnected, and does not take the restart's own stop event for an operator's.
func TestHelloRepairsLostNetwork(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_lost", func(s *core.Service) { s.StopGrace = 33 })
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		res, err, ok := ra.hook(node, m)
		if ok {
			res.GetRecoverContainer().NetworkRepaired = ra.count() == 1
			res.GetRecoverContainer().State = map[bool]string{true: "running", false: "exited"}[ra.count() == 1]
			e.o.OnEvent(node, &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop"})
		}
		return res, err, ok
	})
	helloLost(t, e, inst)
	waitRecovers(t, e, ra, 1)
	env, _ := e.st.Org(e.org).Environment(context.Background(), e.env)
	svc, _ := e.st.Org(e.org).Service(context.Background(), "svc_lost")
	want := append([]string{svc.Slug}, svc.ServiceHostnames(*env)...)
	if got := ra.sent[0]; !slices.Equal(got.GetNetworkAliases(), want) || got.GetGraceSeconds() != 33 {
		t.Fatalf("sent %v, want aliases %v", got, want)
	}
	ev := e.events(d.ID)
	if !strings.Contains(ev, "was running without a network") || !strings.Contains(ev, "Docker 29.10 fixes it") || strings.Contains(ev, "outside Berth") {
		t.Fatalf("timeline:\n%s", ev)
	}
	// Recovery still works afterwards.
	die(e, "node1", inst, 1)
	waitRecovers(t, e, ra, 2)
	if ev := e.events(d.ID); strings.Count(ev, "was running without a network") != 1 {
		t.Fatalf("a later crash is reported as a lost network:\n%s", ev)
	}
}

// A repair skipped because a deployment held the service is made by the health loop later, also
// for a service without a probe.
func TestLostNetworkRepairAfterDeployment(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, _, inst := liveOne(t, e, "svc_lostd", nil)
	ctx := context.Background()
	dep := &core.Deployment{ID: "dep_busy", ProjectID: e.proj, ServiceID: "svc_lostd", EnvironmentID: e.env, Status: core.DeployBuilding, CreatedAt: time.Now()}
	if err := e.st.Org(e.org).CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	helloLost(t, e, inst)
	e.o.bg.Wait()
	if ra.count() != 0 || !e.o.networkRepairWaiting(inst.ID) {
		t.Fatalf("sent %d, waiting %v", ra.count(), e.o.networkRepairWaiting(inst.ID))
	}
	if err := e.st.Org(e.org).UpdateDeploymentStatus(ctx, dep.ID, core.DeployBuilding, core.DeployFailed, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.checkRuntimeHealth(ctx, inst)
	waitRecovers(t, e, ra, 1)
	if ra.sent[0].GetInspectOnly() || e.o.networkRepairWaiting(inst.ID) {
		t.Fatalf("sent %v", ra.sent[0])
	}
}

// A repair that keeps failing stops with the budget, and says what is wrong.
func TestLostNetworkRepairIsBounded(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_lostf", nil)
	ra.fail = "network not found"
	helloLost(t, e, inst)
	waitRecovers(t, e, ra, 3)
	ev := e.events(d.ID)
	if n := strings.Count(ev, "runs without its environment network"); n != 3 || !strings.Contains(ev, "automatic recovery stopped") {
		t.Fatalf("%d repair failures in the timeline:\n%s", n, ev)
	}
}

// A proxy is reconnected under the database's name; a member of a database the panel fails over
// is left to a redeploy, which cannot revive a replaced primary.
func TestLostNetworkOfDatabase(t *testing.T) {
	e := newTestEnv(t, 2)
	redisCluster(e, "svc_lostdb", 2)
	d := e.queue("svc_lostdb", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	live := e.live("svc_lostdb")
	ra := &recoverAgent{outcome: "started"}
	e.agents.setHook(ra.hook)
	helloLost(t, e, live[0][0])
	helloLost(t, e, live[0][0]) // the node reconnects: not reported twice
	e.o.bg.Wait()
	if ra.count() != 0 {
		t.Fatalf("a failover member was restarted in place: %v", ra.sent)
	}
	if ev := e.events(d.ID); strings.Count(ev, "then redeploy the database") != 1 {
		t.Fatalf("timeline:\n%s", ev)
	}
	helloLost(t, e, live[databases.ProxyMember][0])
	waitRecovers(t, e, ra, 1)
	if a := ra.sent[0].GetNetworkAliases(); len(a) < 2 || strings.Contains(a[0], "--m") {
		t.Fatalf("proxy aliases %v", a)
	}
}

func TestMemberAliases(t *testing.T) {
	for kind, want := range map[string][]string{"postgres": {"pg--m1"}, "mongodb": {"pg--m1", "pg"}} {
		svc := &core.Service{Slug: "pg"}
		svc.Source.DatabaseKind = kind
		if got := memberAliases(svc, 1); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", kind, got, want)
		}
	}
}
