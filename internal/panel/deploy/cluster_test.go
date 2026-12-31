package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func pgCluster(e *tenv, id string, replicas int) *core.Service {
	return e.service(id, func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 5432, false, true
		s.Replicas, s.Strategy = replicas, core.StrategyRolling
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17.11-alpine"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql/data"}}
		s.Command = databases.MemberCommand("postgres")
	})
}

func (e *tenv) members(svcID string) []core.DBMember {
	e.t.Helper()
	ms, err := e.st.Org(e.org).DBMembers(context.Background(), svcID, e.env)
	if err != nil {
		e.t.Fatal(err)
	}
	return ms
}

func (e *tenv) primaryOf(svcID string) int {
	for _, m := range e.members(svcID) {
		if m.Role == core.DBPrimary {
			return m.Ordinal
		}
	}
	return -1
}

// live returns the running instances of the service by member (proxies under ProxyMember).
func (e *tenv) live(svcID string) map[int][]core.Instance {
	is, _ := e.st.Org(e.org).ServiceInstances(context.Background(), svcID, e.env)
	out := map[int][]core.Instance{}
	for _, i := range is {
		if i.State == core.InstanceHealthy {
			out[i.Member] = append(out[i.Member], i)
		}
	}
	return out
}

// controls lists the DatabaseControl ops sent, as "op" or "op>target".
func (e *tenv) controls() []string {
	var out []string
	for _, s := range e.agents.cmds("dbcontrol") {
		q := s.msg.GetDatabaseControl()
		if q.GetOp() == "status" || q.GetOp() == "proxy_config" || q.GetOp() == "proxy_runtime" || q.GetOp() == "proxy_activity" {
			continue
		}
		op := q.GetOp()
		if q.GetTarget() != "" {
			op += ">" + q.GetTarget()
		}
		out = append(out, op)
	}
	return out
}

func TestClusterBootstrap(t *testing.T) {
	e := newTestEnv(t, 3)
	pgCluster(e, "svc_pg", 3)
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)

	ms := e.members("svc_pg")
	if len(ms) != 3 || e.primaryOf("svc_pg") != 0 {
		t.Fatalf("members %+v", ms)
	}
	nodes := map[string]bool{}
	for _, m := range ms {
		if m.Role != core.DBPrimary && m.Role != core.DBReplica {
			t.Errorf("member %d is %s", m.Ordinal, m.Role)
		}
		nodes[m.NodeID] = true
	}
	if len(nodes) != 3 {
		t.Fatalf("members share nodes: %+v", ms)
	}
	live := e.live("svc_pg")
	if len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies %+v", live[databases.ProxyMember])
	}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		env := r.GetEnv()
		if r.GetImage() == databases.PgBouncerImage {
			if !slices.Equal(r.GetNetworkAliases(), []string{"pg", core.ServiceHostname("svc_pg", e.env)}) || env["BERTH_PRIMARY_HOST"] != "pg--m0" || len(r.GetVolumes()) != 0 {
				t.Errorf("proxy run %v %v", r.GetNetworkAliases(), r.GetVolumes())
			}
			// The pinned image's entrypoint exits without DB_HOST before Berth's script runs.
			if !r.GetExecCommand() {
				t.Error("the proxy must run its own command, not the image entrypoint")
			}
			continue
		}
		if r.GetExecCommand() {
			t.Error("a member needs its image entrypoint (initdb)")
		}
		m := env[databases.EnvMember]
		want := "pg--m" + m
		if !slices.Equal(r.GetNetworkAliases(), []string{want}) {
			t.Errorf("member %s aliases %v", m, r.GetNetworkAliases())
		}
		vol := r.GetVolumes()[0].GetName()
		if (m == "0") != !strings.HasSuffix(vol, "-m"+m) {
			t.Errorf("member %s volume %s", m, vol)
		}
		if m != "0" && (env[databases.EnvRole] != "replica" || env[databases.EnvPrimaryHost] != "pg--m0" || env[databases.EnvReseed] != "1") {
			t.Errorf("member %s env %v", m, env)
		}
	}
	if c := e.controls(); !slices.Equal(c, []string{"unfence"}) {
		t.Fatalf("a new cluster needs no switchover: %v", c)
	}
}

func TestClusterRollingSwitchover(t *testing.T) {
	e := newTestEnv(t, 3)
	pgCluster(e, "svc_pg", 3)
	d1 := e.queue("svc_pg", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()

	d2 := e.queue("svc_pg", nil)
	e.wait(d2.ID, core.DeployLive)
	if p := e.primaryOf("svc_pg"); p != 1 {
		t.Fatalf("primary %d, want the first replica of the new version", p)
	}
	// The promoted member restarts as the primary (unfenced) before the proxies resume.
	want := []string{"proxy_pause", "proxy_pause", "proxy_pause", "fence", "promote", "unfence",
		"proxy_primary>pg--m1", "proxy_resume", "proxy_primary>pg--m1", "proxy_resume", "proxy_primary>pg--m1", "proxy_resume"}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
	// Replicas first, one at a time; the old primary last, as a replica of member 1.
	var order []string
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() != databases.PgBouncerImage {
			order = append(order, r.GetEnv()[databases.EnvMember]+":"+r.GetEnv()[databases.EnvRole]+":"+r.GetEnv()[databases.EnvPrimaryHost])
		}
	}
	// Member 1 is promoted in place, then recreated so its container no longer says replica.
	if !slices.Equal(order, []string{"1:replica:pg--m0", "2:replica:pg--m0", "1:primary:", "0:replica:pg--m1"}) {
		t.Fatalf("member starts %v", order)
	}
	tokens := map[string]bool{}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		if r.GetImage() == databases.PgBouncerImage {
			continue
		}
		env := r.GetEnv()
		if env[databases.EnvRole] == "primary" && env[databases.EnvReseed] != "" {
			t.Fatalf("a primary started with %s: %v", databases.EnvReseed, env)
		}
		if env[databases.EnvPGDATA] != "/var/lib/postgresql/data" || len(env[databases.EnvStartToken]) < 16 || tokens[env[databases.EnvStartToken]] {
			t.Fatalf("member %s: PGDATA %q, start token %q", env[databases.EnvMember], env[databases.EnvPGDATA], env[databases.EnvStartToken])
		}
		tokens[env[databases.EnvStartToken]] = true
	}
	live := e.live("svc_pg")
	for m, is := range live {
		if m != databases.ProxyMember && (len(is) != 1 || is[0].DeploymentID != d2.ID) {
			t.Fatalf("member %d instances %+v", m, is)
		}
	}
	if len(live[databases.ProxyMember]) != 3 || len(live) != 4 {
		t.Fatalf("live %+v", live)
	}
	if got := e.supersededStatus(d1.ID); got != core.DeploySuperseded {
		t.Fatalf("previous deployment %s", got)
	}
}

// A database deployed as a single copy becomes member 0 on its own volume.
func TestClusterMigratesSingleCopy(t *testing.T) {
	e := newTestEnv(t, 2)
	svc := pgCluster(e, "svc_pg", 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	svc.Command = nil
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	legacyDep := &core.Deployment{ID: "dep_legacy", ProjectID: e.proj, ServiceID: svc.ID, EnvironmentID: e.env, Status: core.DeployLive}
	if err := os.CreateDeployment(ctx, legacyDep); err != nil {
		t.Fatal(err)
	}
	legacy := &core.Instance{ID: "ins_legacy", OrgID: e.org, DeploymentID: legacyDep.ID, ServiceID: svc.ID, EnvironmentID: e.env,
		NodeID: "node2", ContainerID: "ctr-legacy", BackendAddr: "127.0.0.1:5432", State: core.InstanceHealthy, Weight: 100}
	if err := os.CreateInstance(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVolumeNode(ctx, svc.ID, e.env, "node2"); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	ms := e.members("svc_pg")
	if len(ms) != 1 || ms[0].Ordinal != 0 || ms[0].NodeID != "node2" || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	if !slices.ContainsFunc(e.agents.cmds("stop"), func(s sent) bool { return s.msg.GetStop().GetContainerId() == "ctr-legacy" }) {
		t.Fatal("the single copy was not stopped")
	}
	runs := e.agents.cmds("run")
	if len(runs) != 2 || runs[0].node != "node2" || runs[0].msg.GetRun().GetVolumes()[0].GetName() != dockerVolumeName(e.org, svc.ID, e.env, "data") ||
		runs[1].msg.GetRun().GetImage() != databases.PgBouncerImage || !slices.Equal(runs[0].msg.GetRun().GetCommand(), databases.MemberCommand("postgres")) {
		t.Fatalf("runs %v", runs)
	}
	if !strings.Contains(e.events(d.ID), "needs one restart") {
		t.Fatal(e.events(d.ID))
	}
}

// One member: restarted in place while PgBouncer holds queries.
func TestClusterSingleMemberRestartsUnderPause(t *testing.T) {
	e := newTestEnv(t, 1)
	pgCluster(e, "svc_pg", 1)
	d1 := e.queue("svc_pg", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	d2 := e.queue("svc_pg", nil)
	e.wait(d2.ID, core.DeployLive)
	if got, want := e.controls(), []string{"proxy_pause", "unfence", "proxy_primary>pg--m0", "proxy_resume"}; !slices.Equal(got, want) {
		t.Fatalf("controls %v", got)
	}
	// The pause comes before the member's stop, the resume after its start.
	var seq []string
	for _, k := range e.agents.log {
		switch q := k.msg.GetDatabaseControl(); {
		case q != nil && q.GetOp() != "status":
			seq = append(seq, q.GetOp())
		case k.msg.GetStop() != nil && !strings.Contains(k.msg.GetStop().GetContainerId(), "ctr-"+e.live("svc_pg")[databases.ProxyMember][0].ID):
			seq = append(seq, "stop")
		case k.msg.GetRun() != nil && k.msg.GetRun().GetImage() != databases.PgBouncerImage:
			seq = append(seq, "run")
		}
	}
	if i, j, k := slices.Index(seq, "proxy_pause"), slices.Index(seq, "run"), slices.Index(seq, "proxy_resume"); !(i >= 0 && i < j && j < k) {
		t.Fatalf("sequence %v", seq)
	}
}

func TestClusterScaleDown(t *testing.T) {
	e := newTestEnv(t, 3)
	pgCluster(e, "svc_pg", 3)
	d1 := e.queue("svc_pg", nil)
	e.wait(d1.ID, core.DeployLive)
	if err := e.st.Org(e.org).UpdateService(context.Background(), func() *core.Service {
		s, _ := e.st.Org(e.org).Service(context.Background(), "svc_pg")
		s.Replicas = 1
		return s
	}()); err != nil {
		t.Fatal(err)
	}
	d2 := e.queue("svc_pg", nil)
	e.wait(d2.ID, core.DeployLive)
	ms := e.members("svc_pg")
	if len(ms) != 1 || ms[0].Ordinal != 0 || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	live := e.live("svc_pg")
	if len(live[0]) != 1 || len(live[1]) != 0 || len(live[2]) != 0 || len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("live %+v", live)
	}
}

// A target that does not replay the old primary's last writes is not promoted: the old
// primary comes back and the proxies resume against it.
func TestClusterSwitchoverAbortsWithoutCatchUp(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := newTestEnv(t, 2, func(c *Config) {
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			clock = clock.Add(d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	pgCluster(e, "svc_pg", 2)
	d1 := e.queue("svc_pg", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	fenced := false
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		switch {
		case q == nil:
		case q.GetOp() == "fence":
			fenced = true
		case q.GetOp() == "status" && fenced:
			e.agents.mu.Lock()
			role := "replica"
			if e.agents.primaries[q.GetContainerId()] {
				role = "primary"
			}
			e.agents.mu.Unlock()
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
				DatabaseControl: &agentpb.DatabaseControlResult{Role: role, Ready: true, Position: "0/1000000"}}}, nil, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_pg", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "did not replay the primary's last writes") {
		t.Fatalf("error %q", got.Error)
	}
	if p := e.primaryOf("svc_pg"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	want := []string{"proxy_pause", "proxy_pause", "fence", "unfence", "proxy_primary>pg--m0", "proxy_resume", "proxy_primary>pg--m0", "proxy_resume"}
	if c := e.controls(); !slices.Equal(c, want) {
		t.Fatalf("controls\n got %v\nwant %v", c, want)
	}
	if live := e.live("svc_pg"); len(live[0]) != 1 || len(live[1]) != 1 || len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("live %+v", live)
	}
}

// A PgBouncer started by an older script (no version line: it predates isolated-role auth)
// is replaced on the next deployment; a current one is kept.
func TestClusterReplacesOutdatedPgBouncer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   string
		replaced bool
	}{
		{"older configuration", "[databases]", true},
		{"current configuration", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 2)
			pgCluster(e, "svc_pg", 2)
			d1 := e.queue("svc_pg", nil)
			e.wait(d1.ID, core.DeployLive)
			e.agents.reset()
			if tc.answer != "" {
				e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
					if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
						return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: tc.answer}}}, nil, true
					}
					return nil, nil, false
				})
			}
			d2 := e.queue("svc_pg", nil)
			e.wait(d2.ID, core.DeployLive)
			want := d1.ID
			if tc.replaced {
				want = d2.ID
			}
			proxies := e.live("svc_pg")[databases.ProxyMember]
			if len(proxies) != 2 {
				t.Fatalf("proxies %+v", proxies)
			}
			for _, p := range proxies {
				if p.DeploymentID != want {
					t.Fatalf("proxy %+v, want deployment %s", p, want)
				}
			}
		})
	}
}

// The PgBouncer script tracks search_path only from PostgreSQL 18, so the proxy is told the
// major version of the database it fronts (pgCluster runs the default version).
func TestPostgresProxyReceivesMajorVersion(t *testing.T) {
	e := newTestEnv(t, 1)
	svc := pgCluster(e, "svc_major", 1)
	e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
	want := fmt.Sprint(databases.PostgresMajor(svc))
	if want == "0" {
		t.Fatal("the test service has no PostgreSQL major version")
	}
	n := 0
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() == databases.PgBouncerImage {
			n++
			if got := r.GetEnv()[databases.PostgresMajorEnv]; got != want {
				t.Fatalf("proxy %s = %q, want %q", databases.PostgresMajorEnv, got, want)
			}
		}
	}
	if n == 0 {
		t.Fatal("no proxy was started")
	}
}

func TestPostgresSessionPoolSwitchover(t *testing.T) {
	for _, members := range []int{1, 3} {
		t.Run(fmt.Sprint(members), func(t *testing.T) {
			e := newTestEnv(t, members)
			svc := pgCluster(e, "svc_session", members)
			svc.Source.DatabasePoolMode = "session"
			if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
				t.Fatal(err)
			}
			e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
			for _, s := range e.agents.cmds("run") {
				if r := s.msg.GetRun(); r.GetImage() == databases.PgBouncerImage && r.GetEnv()[databases.PostgresPoolModeEnv] != "session" {
					t.Fatal("proxy did not receive session mode")
				}
			}
			e.agents.reset()
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
					return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: databases.ServiceProxyConfigVersion(svc)}}}, nil, true
				}
				return nil, nil, false
			})
			e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
			controls := e.controls()
			if !slices.Contains(controls, "proxy_kill") || slices.Contains(controls, "proxy_pause") || !slices.Contains(controls, "proxy_resume") {
				t.Fatalf("unexpected switch commands: %v", controls)
			}
			for _, sent := range e.agents.cmds("run") {
				if sent.msg.GetRun().GetImage() == databases.PgBouncerImage {
					t.Fatal("replaced an already compatible session proxy")
				}
			}
		})
	}
}

func TestPostgresDoesNotResumeAfterPrimaryRewriteFails(t *testing.T) {
	for _, members := range []int{1, 2} {
		for _, mode := range []string{"transaction", "session"} {
			t.Run(fmt.Sprintf("%d/%s", members, mode), func(t *testing.T) {
				e := newTestEnv(t, members)
				svc := pgCluster(e, "svc_repoint", members)
				svc.Source.DatabasePoolMode = mode
				if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
					t.Fatal(err)
				}
				e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
				e.agents.reset()
				e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
					if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_primary" {
						return &agentpb.CommandResult{Ok: false, Error: "rewrite failed"}, nil, true
					}
					return nil, nil, false
				})
				e.wait(e.queue(svc.ID, nil).ID, core.DeployFailed)
				for _, control := range e.agents.cmds("dbcontrol") {
					if control.msg.GetDatabaseControl().GetOp() == "proxy_resume" {
						t.Fatal("resumed a proxy whose primary rewrite failed")
					}
				}
				// A new deployment rebuilds its current-member set and retries the release.
				e.agents.reset()
				e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
					if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
						return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: databases.ServiceProxyConfigVersion(svc)}}}, nil, true
					}
					return nil, nil, false
				})
				e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
				if !slices.Contains(e.controls(), "proxy_resume") {
					t.Fatal("retry left the proxies paused")
				}
				for _, sent := range e.agents.cmds("run") {
					if sent.msg.GetRun().GetImage() == databases.PgBouncerImage {
						t.Fatal("retry replaced a proxy instead of releasing it")
					}
				}
			})
		}
	}
}

// A fence that fails (it may already have rejected every client) stops the switchover before
// any promotion: the old primary is unfenced, nothing stays pending, and the proxies resume on
// it. It used to report "promotion outcome is unknown" and leave the proxies paused.
func TestClusterSwitchoverFenceFailureResumes(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_pg", 2)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "fence" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "postgres fence: client exited with status 3"}, nil, true
		}
		return nil, nil, false
	})
	got := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	if strings.Contains(got.Error, "outcome is unknown") {
		t.Fatalf("error %q", got.Error)
	}
	if p := e.primaryOf("svc_pg"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	want := []string{"proxy_pause", "proxy_pause", "fence", "unfence", "proxy_primary>pg--m0", "proxy_resume", "proxy_primary>pg--m0", "proxy_resume"}
	if c := e.controls(); !slices.Equal(c, want) {
		t.Fatalf("controls %v, want %v", c, want)
	}
	for _, m := range e.members("svc_pg") {
		if m.PromotionPending {
			t.Fatalf("member %d left pending", m.Ordinal)
		}
	}
}

// A pending promotion left by a switchover whose fence failed (before the fix that withdraws
// it) blocked every later deployment ("promotion is unresolved"). The target still replicates,
// so it was never promoted: the claim is dropped, the recorded primary unfenced, and the
// deployment proceeds.
func TestClusterRecoversPendingPromotionThatNeverHappened(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_pg", 2)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	ms := e.members("svc_pg")
	var m1 core.DBMember
	for _, m := range ms {
		if m.Ordinal == 1 {
			m1 = m
		}
	}
	m1.PromotionPending = true
	if err := e.st.Org(e.org).PutDBMember(context.Background(), &m1); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	if p := e.primaryOf("svc_pg"); p != 0 && p != 1 {
		t.Fatalf("primary %d", p)
	}
	if c := e.controls(); len(c) == 0 || c[0] != "unfence" {
		t.Fatalf("controls %v: the recorded primary was not unfenced first", c)
	}
	for _, m := range e.members("svc_pg") {
		if m.PromotionPending {
			t.Fatalf("member %d still pending", m.Ordinal)
		}
	}
}

// MySQL proxies receive BERTH_MYSQL_MEMBERS matching the active ordinals; scaling up resumes
// newly added slots on existing proxies (OFFLINE_HARD -> ONLINE), and scaling down best-effort
// parks removed slots back to OFFLINE_HARD without failing on older agents.
func TestClusterMySQLSlotLifecycle(t *testing.T) {
	e := newTestEnv(t, 3)
	mysqlCluster(e, "svc_x", 1)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)

	var initialMembers []string
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() == databases.ProxySQLImage {
			initialMembers = append(initialMembers, r.GetEnv()[databases.MySQLMembersEnv])
		}
	}
	if !slices.Equal(initialMembers, []string{"0"}) {
		t.Fatalf("initial proxy %s = %v, want [0]", databases.MySQLMembersEnv, initialMembers)
	}

	// Scale up 1 -> 3: existing proxy gets proxy_resume for m1 and m2; new proxies get 0,1,2.
	ctx := context.Background()
	e.agents.reset()
	s, err := e.st.Org(e.org).Service(ctx, "svc_x")
	if err != nil {
		t.Fatal(err)
	}
	s.Replicas = 3
	if err := e.st.Org(e.org).UpdateService(ctx, s); err != nil {
		t.Fatal(err)
	}
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)

	var newProxyMembers []string
	for _, c := range e.agents.cmds("run") {
		if r := c.msg.GetRun(); r.GetImage() == databases.ProxySQLImage {
			newProxyMembers = append(newProxyMembers, r.GetEnv()[databases.MySQLMembersEnv])
		}
	}
	if !slices.Equal(newProxyMembers, []string{"0,1,2", "0,1,2"}) {
		t.Fatalf("new proxy %s = %v, want [0,1,2 0,1,2]", databases.MySQLMembersEnv, newProxyMembers)
	}
	ctrls := e.controls()
	if !slices.Contains(ctrls, "proxy_resume>x--m1") || !slices.Contains(ctrls, "proxy_resume>x--m2") {
		t.Fatalf("scale-up did not resume new slots on existing proxy: %v", ctrls)
	}

	// Scale down 3 -> 1 with older agents rejecting proxy_offline: must still succeed.
	// The previous rolling deploy switched primary to member 1, so members 2 and 0 leave.
	primaryBeforeDown := e.primaryOf("svc_x")
	e.agents.reset()
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_offline" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "mysql does not support proxy_offline"}, nil, true
		}
		return nil, nil, false
	})
	s, _ = e.st.Org(e.org).Service(ctx, "svc_x")
	s.Replicas = 1
	if err := e.st.Org(e.org).UpdateService(ctx, s); err != nil {
		t.Fatal(err)
	}
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	downCtrls := e.controls()
	for o := range 3 {
		wantOp := fmt.Sprintf("proxy_offline>x--m%d", o)
		if o == primaryBeforeDown {
			if slices.Contains(downCtrls, wantOp) {
				t.Fatalf("scale-down sent proxy_offline for primary %d: %v", o, downCtrls)
			}
			continue
		}
		if !slices.Contains(downCtrls, wantOp) {
			t.Fatalf("scale-down did not send %s: %v", wantOp, downCtrls)
		}
	}
}

// A switchover that stopped after promoting the target but before it repointed and resumed the
// proxies leaves PgBouncer paused on the old primary. The next deployment finishes the promotion
// and then repoints and resumes every proxy (it used to do that for MySQL only, and reported
// live with the proxies still paused).
func TestClusterPostgresResumesProxiesAfterInterruptedSwitchover(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_pg", 2)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	var m1 core.DBMember
	for _, m := range e.members("svc_pg") {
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
	for o, is := range e.live("svc_pg") {
		for _, i := range is {
			e.agents.primaries[i.ContainerID] = o == 1
		}
	}
	e.agents.mu.Unlock()
	e.agents.reset()
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	if p := e.primaryOf("svc_pg"); p != 1 {
		t.Fatalf("primary %d, want the promoted member 1", p)
	}
	// Before the deployment's own switchover pauses anything again: each of the 2 proxies is
	// pointed at the promoted member, then resumed.
	var before []string
	for _, c := range e.controls() {
		if strings.HasPrefix(c, "proxy_pause") {
			break
		}
		if strings.HasPrefix(c, "proxy_primary") || strings.HasPrefix(c, "proxy_resume") {
			before = append(before, c)
		}
	}
	want := []string{"proxy_primary>pg--m1", "proxy_resume", "proxy_primary>pg--m1", "proxy_resume"}
	if !slices.Equal(before, want) {
		t.Fatalf("proxy controls before the first pause %v, want %v; all controls %v", before, want, e.controls())
	}
}

// A never-promoted Postgres recovery must resume the paused proxies AND keep PromotionPending
// persisted if proxy release fails so the next deployment retries cleanup cleanly.
func TestClusterRecoveryNeverPromotedResumesProxiesAndRetriesOnFailure(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_pg", 2)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	var m1 core.DBMember
	for _, m := range e.members("svc_pg") {
		if m.Ordinal == 1 {
			m1 = m
		}
	}
	m1.PromotionPending = true
	if err := e.st.Org(e.org).PutDBMember(context.Background(), &m1); err != nil {
		t.Fatal(err)
	}

	// Fail proxy_resume on the first recovery attempt: deploy must fail and keep PromotionPending.
	e.agents.reset()
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_resume" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "proxy unreachable"}, nil, true
		}
		return nil, nil, false
	})
	e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	var stillPending bool
	for _, m := range e.members("svc_pg") {
		if m.Ordinal == 1 {
			stillPending = m.PromotionPending
		}
	}
	if !stillPending {
		t.Fatal("PromotionPending was cleared despite proxy release failing")
	}

	// Next deploy succeeds: unfences primary 0, repoints and resumes both proxies, clears pending.
	e.agents.setHook(nil)
	e.agents.reset()
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	var before []string
	for _, c := range e.controls() {
		if strings.HasPrefix(c, "proxy_pause") {
			break
		}
		before = append(before, c)
	}
	want := []string{"unfence", "proxy_primary>pg--m0", "proxy_resume", "proxy_primary>pg--m0", "proxy_resume"}
	if !slices.Equal(before, want) {
		t.Fatalf("recovery controls before first pause = %v, want %v (all %v)", before, want, e.controls())
	}
	for _, m := range e.members("svc_pg") {
		if m.PromotionPending {
			t.Fatalf("member %d still pending after recovery", m.Ordinal)
		}
	}
}

// A promoted recovery must invoke proxy release BEFORE SetDBPrimary clears PromotionPending:
// if release fails mid-recovery, PromotionPending stays set in the store so the next deploy
// retries proxy resumption instead of leaving proxies paused or OFFLINE_SOFT.
func TestClusterRecoveryPromotedKeepsPendingUntilReleaseSucceeds(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql"} {
		t.Run(kind, func(t *testing.T) {
			e := newTestEnv(t, 2)
			if kind == "postgres" {
				pgCluster(e, "svc_db", 2)
			} else {
				mysqlCluster(e, "svc_db", 2)
			}
			e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
			var m1 core.DBMember
			for _, m := range e.members("svc_db") {
				if m.Ordinal == 1 {
					m1 = m
				}
			}
			m1.PromotionPending = true
			if err := e.st.Org(e.org).PutDBMember(context.Background(), &m1); err != nil {
				t.Fatal(err)
			}
			e.agents.mu.Lock()
			for o, is := range e.live("svc_db") {
				for _, i := range is {
					e.agents.primaries[i.ContainerID] = o == 1
				}
			}
			e.agents.mu.Unlock()

			// Fail proxy_resume on first attempt: PromotionPending must remain set in store.
			e.agents.reset()
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_resume" {
					return &agentpb.CommandResult{RequestId: m.RequestId, Error: "proxy unreachable"}, nil, true
				}
				return nil, nil, false
			})
			e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
			if p := e.primaryOf("svc_db"); p != 0 {
				t.Fatalf("primary switched to %d before proxy release succeeded", p)
			}
			var stillPending bool
			for _, m := range e.members("svc_db") {
				if m.Ordinal == 1 {
					stillPending = m.PromotionPending
				}
			}
			if !stillPending {
				t.Fatal("PromotionPending was cleared before proxy release succeeded")
			}

			// Retry succeeds: resumes proxies, switches recorded primary to 1, clears pending.
			e.agents.setHook(nil)
			e.agents.reset()
			e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
			if p := e.primaryOf("svc_db"); p != 1 {
				t.Fatalf("primary %d after retry, want 1", p)
			}
			for _, m := range e.members("svc_db") {
				if m.PromotionPending {
					t.Fatalf("member %d still pending after retry", m.Ordinal)
				}
			}
			var before []string
			for _, c := range e.controls() {
				if strings.HasPrefix(c, "proxy_pause") {
					break
				}
				if strings.HasPrefix(c, "proxy_primary") || strings.HasPrefix(c, "proxy_resume") {
					before = append(before, c)
				}
			}
			if kind == "postgres" {
				want := []string{"proxy_primary>db--m1", "proxy_resume", "proxy_primary>db--m1", "proxy_resume"}
				if !slices.Equal(before, want) {
					t.Fatalf("postgres retry proxy controls = %v, want %v", before, want)
				}
			} else if len(before) != 4 {
				t.Fatalf("mysql retry proxy resumes = %v, want 4", before)
			}
		})
	}
}
