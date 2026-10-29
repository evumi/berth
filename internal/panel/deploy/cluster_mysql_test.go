package deploy

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func mysqlCluster(e *tenv, id string, replicas int) *core.Service {
	return e.service(id, func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 3306, false, true
		s.Replicas, s.Strategy = replicas, core.StrategyRolling
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "mysql", Image: "mysql:8.4"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/mysql"}}
		s.Command = databases.MemberCommand("mysql")
	})
}

func TestClusterMySQLBootstrap(t *testing.T) {
	e := newTestEnv(t, 3)
	mysqlCluster(e, "svc_x", 3)
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)

	ms := e.members("svc_x")
	if len(ms) != 3 || e.primaryOf("svc_x") != 0 {
		t.Fatalf("members %+v", ms)
	}
	nodes := map[string]bool{}
	for _, m := range ms {
		nodes[m.NodeID] = true
	}
	if len(nodes) != 3 {
		t.Fatalf("members share nodes: %+v", ms)
	}
	proxies := 0
	for _, s := range e.agents.cmds("run") {
		if s.msg.GetRun().GetImage() == databases.ProxySQLImage {
			proxies++
		}
	}
	if proxies != 3 || len(e.live("svc_x")[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies started %d, live %+v", proxies, e.live("svc_x")[databases.ProxyMember])
	}
	want := []string{"promote", "clone>x--m0", "follow>x--m0", "clone>x--m0", "follow>x--m0"}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
}

func TestClusterMySQLRollingRedeploy(t *testing.T) {
	e := newTestEnv(t, 3)
	mysqlCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if p := e.primaryOf("svc_x"); p != 1 {
		t.Fatalf("primary %d, want the first replica of the new version", p)
	}
	// Replicas 1 and 2 are replaced first, following member 0; the switchover pauses the
	// proxies, fences member 0 and promotes member 1; member 2 is repointed before the proxies
	// resume; member 0 comes back as a replica of member 1.
	want := []string{
		"follow>x--m0", "follow>x--m0",
		"proxy_pause>x--m0", "proxy_pause>x--m0", "proxy_pause>x--m0",
		"fence", "promote", "follow>x--m1",
		"proxy_resume>x--m0", "proxy_resume>x--m1", "proxy_resume>x--m2",
		"proxy_resume>x--m0", "proxy_resume>x--m1", "proxy_resume>x--m2",
		"proxy_resume>x--m0", "proxy_resume>x--m1", "proxy_resume>x--m2",
		"follow>x--m1",
	}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
	live := e.live("svc_x")
	for m := range 3 {
		if len(live[m]) != 1 || live[m][0].DeploymentID != d2.ID {
			t.Fatalf("member %d instances %+v", m, live[m])
		}
	}
	if len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies %+v", live[databases.ProxyMember])
	}
	if got := e.dep(d1.ID).Status; got != core.DeploySuperseded {
		t.Fatalf("previous deployment %s", got)
	}
}

func TestClusterMySQLSwitchoverAbortsWithoutPromotion(t *testing.T) {
	e := newTestEnv(t, 2)
	mysqlCluster(e, "svc_x", 2)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	// The old primary is not replaced before the switchover, so its instance ID is stable; the
	// replica (member 1) is replaced first in this deployment, so its ID is not.
	oldPrimary := e.live("svc_x")[0][0].ID
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.GetOp() != "promote" || q.GetInstanceId() == oldPrimary {
			return nil, nil, false
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: true, Position: "0/3000060"}}}, nil, true
	})
	d2 := e.queue("svc_x", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "after the promotion") {
		t.Fatalf("error %q", got.Error)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	want := []string{
		"follow>x--m0",
		"proxy_pause>x--m0", "proxy_pause>x--m0",
		"fence", "promote", "promote",
		"proxy_resume>x--m0", "proxy_resume>x--m1",
		"proxy_resume>x--m0", "proxy_resume>x--m1",
	}
	if c := e.controls(); !slices.Equal(c, want) {
		t.Fatalf("controls\n got %v\nwant %v", c, want)
	}
	if live := e.live("svc_x"); len(live[0]) != 1 || len(live[1]) != 1 || len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("live %+v", live)
	}
}

// One member: restarted in place while the proxy holds queries; the pause precedes the stop and
// the resume follows the start.
func TestClusterMySQLSingleMemberRestartsUnderPause(t *testing.T) {
	e := newTestEnv(t, 1)
	mysqlCluster(e, "svc_x", 1)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	member := e.live("svc_x")[0][0].ContainerID
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if got, want := e.controls(), []string{"proxy_pause>x--m0", "promote", "proxy_resume>x--m0"}; !slices.Equal(got, want) {
		t.Fatalf("controls %v", got)
	}
	var seq []string
	for _, k := range e.agents.log {
		switch q := k.msg.GetDatabaseControl(); {
		case q != nil && q.GetOp() != "status":
			seq = append(seq, q.GetOp())
		case k.msg.GetStop() != nil && k.msg.GetStop().GetContainerId() == member:
			seq = append(seq, "stop")
		case k.msg.GetRun() != nil && k.msg.GetRun().GetImage() == "mysql:8.4":
			seq = append(seq, "run")
		}
	}
	if want := []string{"proxy_pause", "stop", "run", "promote", "proxy_resume"}; !slices.Equal(seq, want) {
		t.Fatalf("sequence %v, want %v", seq, want)
	}
}

func TestClusterMySQLScaleDown(t *testing.T) {
	e := newTestEnv(t, 3)
	mysqlCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	ctx := context.Background()
	if err := e.st.Org(e.org).UpdateService(ctx, func() *core.Service {
		s, _ := e.st.Org(e.org).Service(ctx, "svc_x")
		s.Replicas = 1
		return s
	}()); err != nil {
		t.Fatal(err)
	}
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	ms := e.members("svc_x")
	if len(ms) != 1 || ms[0].Ordinal != 0 || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	live := e.live("svc_x")
	if len(live[0]) != 1 || len(live[1]) != 0 || len(live[2]) != 0 || len(live[databases.ProxyMember]) != 1 ||
		live[databases.ProxyMember][0].NodeID != ms[0].NodeID {
		t.Fatalf("live %+v", live)
	}
	want := []string{"proxy_pause>x--m0", "proxy_pause>x--m0", "proxy_pause>x--m0", "promote",
		"proxy_resume>x--m0", "proxy_resume>x--m0", "proxy_resume>x--m0"}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
}
