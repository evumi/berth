package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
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
	// Replicas 1 and 2 are replaced first, following member 0; the switchover pauses the old
	// primary and the target on every proxy (ProxySQL would move the target into the writer
	// hostgroup once it is writable, while it is still to be restarted), fences member 0 and
	// promotes member 1, which is marked as promoted in place instead of being recreated (that
	// restart held writes for ~20 s); member 2 is repointed before the proxies resume; member 0
	// comes back as a replica of member 1.
	want := []string{
		"follow>x--m0", "follow>x--m0",
		"proxy_pause>x--m0", "proxy_pause>x--m0", "proxy_pause>x--m0",
		"proxy_pause>x--m1", "proxy_pause>x--m1", "proxy_pause>x--m1",
		"fence", "promote", "mark_promoted", "follow>x--m1",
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
	if got := e.supersededStatus(d1.ID); got != core.DeploySuperseded {
		t.Fatalf("previous deployment %s", got)
	}
	// Member 1 was started once (as a replica of the new version): the switchover did not
	// recreate it.
	if got := mysqlMemberStarts(e); !slices.Equal(got, []string{"1:replica", "2:replica", "0:replica"}) {
		t.Fatalf("member starts %v", got)
	}
}

func mysqlMemberStarts(e *tenv) []string {
	var order []string
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() != databases.ProxySQLImage {
			order = append(order, r.GetEnv()[databases.EnvMember]+":"+r.GetEnv()[databases.EnvRole])
		}
	}
	return order
}

// An agent without mark_promoted: the promoted member is recreated as the primary, as before,
// still under the proxies' pause.
func TestClusterMySQLSwitchoverRestartsWithoutMark(t *testing.T) {
	e := newTestEnv(t, 3)
	mysqlCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "mark_promoted" {
			return nil, errors.New("unsupported database control op"), true
		}
		return nil, nil, false
	})
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	if p := e.primaryOf("svc_x"); p != 1 {
		t.Fatalf("primary %d", p)
	}
	if got := mysqlMemberStarts(e); !slices.Equal(got, []string{"1:replica", "2:replica", "1:primary", "0:replica"}) {
		t.Fatalf("member starts %v", got)
	}
	c := e.controls()
	i := slices.Index(c, "mark_promoted")
	// Tried first, then the restart: the new container's start promotes it, before the proxies resume.
	if i < 0 || c[i+1] != "promote" || !slices.Contains(c[i:], "proxy_resume>x--m1") || slices.Index(c, "proxy_resume>x--m0") < i {
		t.Fatalf("controls %v", c)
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
	if !strings.Contains(got.Error, "promotion is unresolved") {
		t.Fatalf("error %q", got.Error)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	want := []string{
		"follow>x--m0",
		"proxy_pause>x--m0", "proxy_pause>x--m0",
		"proxy_pause>x--m1", "proxy_pause>x--m1",
		"fence", "promote",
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
		case q != nil && q.GetOp() != "status" && q.GetOp() != "proxy_runtime" && q.GetOp() != "proxy_config": // a ProxySQL proxy reports its version now too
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
	if len(live[0]) != 1 || len(live[1]) != 0 || len(live[2]) != 0 || len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("live %+v", live)
	}
	want := []string{
		"proxy_offline>x--m2", "proxy_offline>x--m2", "proxy_offline>x--m2",
		"proxy_offline>x--m1", "proxy_offline>x--m1", "proxy_offline>x--m1",
		"proxy_pause>x--m0", "proxy_pause>x--m0", "proxy_pause>x--m0", "promote",
		"proxy_resume>x--m0", "proxy_resume>x--m0", "proxy_resume>x--m0",
	}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
}

// A replaced replica whose server is not taking connections yet is asked to follow again rather
// than copied from the primary again (that took minutes per deployment on real hosts).
func TestClusterMySQLReplacedMemberRetriesFollow(t *testing.T) {
	e := newTestEnv(t, 3, fakeClock())
	mysqlCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.agents.reset()
	var mu sync.Mutex
	failed := map[string]int{}
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.GetOp() != "follow" {
			return nil, nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		if failed[q.GetInstanceId()] < 2 {
			failed[q.GetInstanceId()]++
			return nil, errors.New("mysql follow: client exited with status 1"), true
		}
		return nil, nil, false
	})
	d := e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	if log := storedLog(t, e, d.ID); strings.Contains(log, "Copying the primary's data to it again") {
		t.Fatalf("a replaced member was copied again:\n%s", log)
	}
	for _, c := range e.controls() {
		if strings.HasPrefix(c, "clone") {
			t.Fatalf("clone sent: %v", e.controls())
		}
	}
}

// A switchover that stopped after promoting the target but before it resumed the proxies leaves
// the target paused (OFFLINE_SOFT): the next deployment finishes the promotion and resumes every
// member on every proxy, not only the ones it moves itself.
func TestClusterMySQLResumesProxiesAfterInterruptedSwitchover(t *testing.T) {
	e := newTestEnv(t, 2)
	mysqlCluster(e, "svc_x", 2)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	var m1 core.DBMember
	for _, m := range e.members("svc_x") {
		if m.Ordinal == 1 {
			m1 = m
		}
	}
	m1.PromotionPending = true
	if err := e.st.Org(e.org).PutDBMember(context.Background(), &m1); err != nil {
		t.Fatal(err)
	}
	// The target was promoted before the panel stopped.
	e.agents.mu.Lock()
	for o, is := range e.live("svc_x") {
		for _, i := range is {
			e.agents.primaries[i.ContainerID] = o == 1
		}
	}
	e.agents.mu.Unlock()
	e.agents.reset()
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	if p := e.primaryOf("svc_x"); p != 1 {
		t.Fatalf("primary %d, want the promoted member 1", p)
	}
	// Before the deployment's own switchover pauses anything again: 2 proxies x 2 members.
	var resumed []string
	for _, c := range e.controls() {
		if strings.HasPrefix(c, "proxy_pause") {
			break
		}
		if strings.HasPrefix(c, "proxy_resume") {
			resumed = append(resumed, c)
		}
	}
	if len(resumed) != 4 {
		t.Fatalf("proxy resumes before the first pause %v; controls %v", resumed, e.controls())
	}
}
