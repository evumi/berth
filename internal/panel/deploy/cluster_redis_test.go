package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

func redisCluster(e *tenv, id string, replicas int) *core.Service {
	return e.service(id, func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 6379, false, true
		s.Replicas, s.Strategy = replicas, core.StrategyRolling
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "redis:8-alpine"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.Command = databases.MemberCommand("redis")
	})
}

func TestPlatformValkeyRedeployPreservesCommandAndVolume(t *testing.T) {
	e := newTestEnv(t, 1)
	command := []string{"valkey-server", "--aclfile", "/data/users.acl"}
	e.service("svc_kv", func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 6379, false, true
		s.Replicas, s.Strategy = 1, core.StrategyRecreate
		s.Platform = core.PlatformValkey
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "valkey/valkey:9.0.6-alpine"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.Command = command
	})
	for range 2 {
		d := e.queue("svc_kv", nil)
		e.wait(d.ID, core.DeployLive)
	}
	if ms := e.members("svc_kv"); len(ms) != 0 {
		t.Fatalf("platform KV must not acquire cluster members: %+v", ms)
	}
	runs := e.agents.cmds("run")
	if len(runs) != 2 {
		t.Fatalf("want two KV containers, no cluster proxies; got %d", len(runs))
	}
	for _, cmd := range runs {
		r := cmd.msg.GetRun()
		if !slices.Equal(r.GetCommand(), command) {
			t.Fatalf("platform startup command replaced: %v", r.GetCommand())
		}
		if r.GetEnv()[databases.EnvMember] != "" {
			t.Fatal("platform KV received cluster member variables")
		}
	}
	first, second := runs[0].msg.GetRun().GetVolumes(), runs[1].msg.GetRun().GetVolumes()
	if len(first) != 1 || len(second) != 1 || first[0].GetName() != second[0].GetName() {
		t.Fatal("platform KV redeployment changed its persistent volume")
	}
}

func TestPlatformValkeyMembersKeepTheirCommand(t *testing.T) {
	e := newTestEnv(t, 3)
	command := []string{"sh", "-c", "valkey start script"}
	e.service("svc_kv", func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 6379, false, true
		s.Replicas, s.Strategy = 3, core.StrategyRecreate
		s.Platform = core.PlatformValkey
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "valkey/valkey:9.0.6-alpine"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.Command = command
	})
	d := e.queue("svc_kv", nil)
	e.wait(d.ID, core.DeployLive)
	if ms := e.members("svc_kv"); len(ms) != 3 || e.primaryOf("svc_kv") != 0 {
		t.Fatalf("members %+v", ms)
	}
	if live := e.live("svc_kv"); len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies %+v", live[databases.ProxyMember])
	}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		if r.GetImage() == databases.HAProxyImage {
			continue
		}
		if !slices.Equal(r.GetCommand(), command) {
			t.Fatalf("member command replaced: %v", r.GetCommand())
		}
		if env := r.GetEnv(); env[databases.EnvRole] == "" || env[databases.EnvMinReplicas] != "1" {
			t.Fatalf("member env %v", env)
		}
	}
}

// fakeClock makes the deploy's waits advance a clock instead of sleeping.
func fakeClock() envOpt {
	var mu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return func(c *Config) {
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			clock = clock.Add(d)
			mu.Unlock()
			return ctx.Err()
		}
	}
}

// handoverHook models FAILOVER: the target's container becomes the primary and the sender's
// stops being one.
func handoverHook(e *tenv, svcID string) func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	return func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.GetOp() != "handover" {
			return nil, nil, false
		}
		live := e.live(svcID)
		slug := strings.TrimPrefix(svcID, "svc_")
		for _, mem := range e.members(svcID) {
			if databases.MemberAlias(slug, mem.Ordinal) != q.GetTarget() {
				continue
			}
			e.agents.mu.Lock()
			delete(e.agents.primaries, q.GetContainerId())
			for _, i := range live[mem.Ordinal] {
				e.agents.primaries[i.ContainerID] = true
			}
			e.agents.mu.Unlock()
		}
		return nil, nil, false
	}
}

func TestRedisClusterBootstrap(t *testing.T) {
	e := newTestEnv(t, 3)
	redisCluster(e, "svc_x", 3)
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
	if live := e.live("svc_x"); len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("proxies %+v", live[databases.ProxyMember])
	}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		env := r.GetEnv()
		if r.GetImage() == databases.HAProxyImage {
			if !slices.Equal(r.GetNetworkAliases(), []string{"x", core.ServiceHostname("svc_x", e.env)}) {
				t.Errorf("proxy aliases %v", r.GetNetworkAliases())
			}
			continue
		}
		m := env[databases.EnvMember]
		if !slices.Equal(r.GetNetworkAliases(), []string{"x--m" + m}) {
			t.Errorf("member %s aliases %v", m, r.GetNetworkAliases())
		}
		if m != "0" && (env[databases.EnvRole] != "replica" || env[databases.EnvPrimaryHost] != "x--m0") {
			t.Errorf("member %s env %v", m, env)
		}
	}
	if c := e.controls(); len(c) != 0 {
		t.Fatalf("a new cluster needs no failover: %v", c)
	}
}

func TestRedisClusterRollingHandover(t *testing.T) {
	e := newTestEnv(t, 3)
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	e.agents.setHook(handoverHook(e, "svc_x"))

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if log := storedLog(t, e, d2.ID); !strings.Contains(log, "(rolling strategy)") || strings.Contains(log, "(recreate strategy)") {
		t.Fatalf("cluster deployment reports wrong strategy: %s", log)
	}
	if p := e.primaryOf("svc_x"); p != 1 {
		t.Fatalf("primary %d, want the first replica of the new version", p)
	}
	// Member 1 takes over and is marked as promoted in place instead of being recreated (that
	// restart refused writes for seconds); member 0, already its replica after FAILOVER, and
	// member 2 follow it.
	want := []string{"handover>x--m1", "mark_promoted", "follow>x--m1", "follow>x--m1"}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
	if !slices.Equal(redisMemberStarts(e), []string{"1:replica:x--m0", "2:replica:x--m0", "0:replica:x--m1"}) {
		t.Fatalf("member starts %v", redisMemberStarts(e))
	}
	live := e.live("svc_x")
	for m := range 3 {
		if len(live[m]) != 1 || live[m][0].DeploymentID != d2.ID {
			t.Fatalf("member %d instances %+v", m, live[m])
		}
	}
	for _, p := range live[databases.ProxyMember] {
		if p.DeploymentID != d1.ID {
			t.Fatalf("proxy %+v", p)
		}
	}
	if len(live[databases.ProxyMember]) != 3 || len(live) != 4 {
		t.Fatalf("live %+v", live)
	}
	if got := e.supersededStatus(d1.ID); got != core.DeploySuperseded {
		t.Fatalf("previous deployment %s", got)
	}
}

// Proxies are reused across deployments, so one started with an older HAProxy configuration
// (slower primary detection) is replaced before the switchover relies on it. Current proxies
// are kept, and a proxy whose configuration cannot be read is kept too.
func TestRedisClusterReplacesOutdatedProxies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   func(m *agentpb.PanelMessage) (*agentpb.CommandResult, error)
		replaced bool
	}{
		{"older configuration", func(m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: "global"}}}, nil
		}, true},
		{"current configuration", nil, false},
		{"unreadable", func(*agentpb.PanelMessage) (*agentpb.CommandResult, error) { return nil, errors.New("exec failed") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 2)
			redisCluster(e, "svc_x", 2)
			d1 := e.queue("svc_x", nil)
			e.wait(d1.ID, core.DeployLive)
			e.agents.reset()
			handover := handoverHook(e, "svc_x")
			var mu sync.Mutex
			var order []string
			e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				mu.Lock()
				if r := m.GetRun(); r != nil && r.GetImage() == databases.HAProxyImage {
					order = append(order, "proxy")
				}
				if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "handover" {
					order = append(order, "handover")
				}
				mu.Unlock()
				if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" && tc.answer != nil {
					res, err := tc.answer(m)
					return res, err, true
				}
				return handover(node, m)
			})

			d2 := e.queue("svc_x", nil)
			e.wait(d2.ID, core.DeployLive)
			if p := e.primaryOf("svc_x"); p != 1 {
				t.Fatalf("primary %d", p)
			}
			proxies := e.live("svc_x")[databases.ProxyMember]
			if len(proxies) != 2 {
				t.Fatalf("proxies %+v", proxies)
			}
			want := d1.ID
			if tc.replaced {
				want = d2.ID
			}
			for _, p := range proxies {
				if p.DeploymentID != want {
					t.Fatalf("proxy %+v, want deployment %s", p, want)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.replaced && !slices.Equal(order, []string{"proxy", "proxy", "handover"}) {
				t.Fatalf("outdated proxies must be replaced before the switchover: %v", order)
			}
			if !tc.replaced && !slices.Equal(order, []string{"handover"}) {
				t.Fatalf("current proxies must be kept: %v", order)
			}
			evs := e.events(d2.ID)
			if got := strings.Contains(evs, "is replaced (it runs an older configuration)"); got != tc.replaced {
				t.Fatalf("replacement event %v:\n%s", got, evs)
			}
			if !strings.Contains(evs, "answered READONLY (it was not executed)") || strings.Contains(evs, "the proxies hold queries") {
				t.Fatalf("switchover event misstates what Redis clients see:\n%s", evs)
			}
		})
	}
}

// FAILOVER that never takes effect: the old primary keeps serving and stays the primary.
func TestRedisClusterHandoverTimeout(t *testing.T) {
	e := newTestEnv(t, 2, fakeClock())
	redisCluster(e, "svc_x", 2)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()

	d2 := e.queue("svc_x", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "did not become the primary within") {
		t.Fatalf("error %q", got.Error)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	if want := []string{"handover>x--m1"}; !slices.Equal(e.controls(), want) {
		t.Fatalf("controls %v", e.controls())
	}
	if live := e.live("svc_x"); len(live[0]) != 1 || len(live[1]) != 1 || len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("live %+v", live)
	}
}

// One member has no replica to hand over to: it restarts in place, with no failover.
func TestRedisClusterSingleMemberRestart(t *testing.T) {
	e := newTestEnv(t, 1)
	redisCluster(e, "svc_x", 1)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	old := e.live("svc_x")[0][0].ContainerID
	e.agents.reset()

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if c := e.controls(); len(c) != 0 {
		t.Fatalf("controls %v", c)
	}
	if !slices.ContainsFunc(e.agents.cmds("stop"), func(s sent) bool { return s.msg.GetStop().GetContainerId() == old }) {
		t.Fatal("the member was not stopped")
	}
	var members int
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		if r.GetImage() != databases.HAProxyImage && r.GetEnv()[databases.EnvMember] == "0" && r.GetEnv()[databases.EnvRole] == "primary" {
			members++
		}
	}
	if members != 1 {
		t.Fatalf("member 0 started %d times", members)
	}
	if live := e.live("svc_x"); len(live[0]) != 1 || live[0][0].DeploymentID != d2.ID {
		t.Fatalf("live %+v", live)
	}
}

func TestRedisClusterScaleDown(t *testing.T) {
	e := newTestEnv(t, 3)
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	if err := e.st.Org(e.org).UpdateService(context.Background(), func() *core.Service {
		s, _ := e.st.Org(e.org).Service(context.Background(), "svc_x")
		s.Replicas = 1
		return s
	}()); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	ms := e.members("svc_x")
	if len(ms) != 1 || ms[0].Ordinal != 0 || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	if c := e.controls(); len(c) != 0 {
		t.Fatalf("controls %v", c)
	}
	live := e.live("svc_x")
	if len(live[0]) != 1 || len(live[1]) != 0 || len(live[2]) != 0 || len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("live %+v", live)
	}
}

// outdatedProxies makes every proxy report an older configuration; FAILOVER takes effect.
func outdatedProxies(e *tenv, svcID string) {
	handover := handoverHook(e, svcID)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "proxy_config" {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: "# berth-redis-proxy 000000000000"}}}, nil, true
		}
		return handover(node, m)
	})
}

// A proxy kept on a node whose members were removed still serves clients, so an outdated one
// is retired instead of kept.
func TestRedisClusterRetiresOutdatedStaleProxies(t *testing.T) {
	e := newTestEnv(t, 3)
	redisCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	if err := e.st.Org(e.org).UpdateService(context.Background(), func() *core.Service {
		s, _ := e.st.Org(e.org).Service(context.Background(), "svc_x")
		s.Replicas = 1
		return s
	}()); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	outdatedProxies(e, "svc_x")

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	proxies := e.live("svc_x")[databases.ProxyMember]
	if len(proxies) != 1 || proxies[0].DeploymentID != d2.ID || proxies[0].NodeID != e.live("svc_x")[0][0].NodeID {
		t.Fatalf("proxies %+v", proxies)
	}
	if evs := e.events(d2.ID); strings.Count(evs, "database proxy kept on node") != 2 {
		t.Fatalf("events:\n%s", evs)
	}
}

// The proxy owning the published port cannot overlap its replacement; the event says so.
func TestRedisClusterReplacesOutdatedExternalProxy(t *testing.T) {
	e := newTestEnv(t, 2)
	redisCluster(e, "svc_x", 2)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_x", Enabled: true, RequestedPort: 26379, Port: 26379})
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	old := externalRun(e)
	e.agents.reset()
	outdatedProxies(e, "svc_x")

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if !slices.ContainsFunc(e.agents.cmds("stop"), func(s sent) bool {
		return s.msg.GetStop().GetContainerId() == "ctr-"+old.msg.GetRun().GetInstanceId()
	}) {
		t.Fatal("the outdated external proxy was kept")
	}
	if ext := externalRun(e); ext.msg.GetRun().GetInstanceId() == old.msg.GetRun().GetInstanceId() {
		t.Fatal("no new proxy took the published port")
	}
	evs := e.events(d2.ID)
	if strings.Count(evs, "is replaced (it runs an older configuration)") != 2 || strings.Count(evs, "owns the published port") != 1 {
		t.Fatalf("events:\n%s", evs)
	}
}

func redisMemberStarts(e *tenv) []string {
	var order []string
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); r.GetImage() != databases.HAProxyImage {
			order = append(order, r.GetEnv()[databases.EnvMember]+":"+r.GetEnv()[databases.EnvRole]+":"+r.GetEnv()[databases.EnvPrimaryHost])
		}
	}
	return order
}

// An agent without mark_promoted: the promoted member is recreated as the primary, as before.
func TestRedisClusterHandoverRestartsWithoutMark(t *testing.T) {
	e := newTestEnv(t, 3)
	redisCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.agents.reset()
	handover := handoverHook(e, "svc_x")
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "mark_promoted" {
			return nil, errors.New("unsupported database control op"), true
		}
		return handover(node, m)
	})
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	if p := e.primaryOf("svc_x"); p != 1 {
		t.Fatalf("primary %d", p)
	}
	if !slices.Equal(redisMemberStarts(e), []string{"1:replica:x--m0", "2:replica:x--m0", "1:primary:", "0:replica:x--m1"}) {
		t.Fatalf("member starts %v", redisMemberStarts(e))
	}
}

// A replicated project Valkey marks the promoted member only when its start script reads the
// mark (core.RedisPromotedFile); a service created by an older panel keeps its old command and
// gets the recreate, since a restart of the in-place primary would otherwise make it follow the
// old primary, which is its replica after FAILOVER.
func TestPlatformValkeyHandoverMarksOnlyWithScriptSupport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command []string
		want    []string
		starts  []string
	}{
		{"script reads the mark", []string{"sh", "-c", "read " + core.RedisPromotedFile},
			[]string{"handover>x--m1", "mark_promoted", "follow>x--m1", "follow>x--m1"},
			[]string{"1:replica:x--m0", "2:replica:x--m0", "0:replica:x--m1"}},
		{"older script", []string{"sh", "-c", "valkey start script"},
			[]string{"handover>x--m1", "follow>x--m1", "follow>x--m1"},
			[]string{"1:replica:x--m0", "2:replica:x--m0", "1:primary:", "0:replica:x--m1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 3)
			e.service("svc_x", func(s *core.Service) {
				s.Port, s.Public, s.Stateful = 6379, false, true
				s.Replicas, s.Strategy = 3, core.StrategyRolling
				s.Platform = core.PlatformValkey
				s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "valkey/valkey:9.0.6-alpine"}
				s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
				s.Command = tc.command
			})
			e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
			e.agents.reset()
			e.agents.setHook(handoverHook(e, "svc_x"))
			e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
			if p := e.primaryOf("svc_x"); p != 1 {
				t.Fatalf("primary %d", p)
			}
			if got := e.controls(); !slices.Equal(got, tc.want) {
				t.Fatalf("controls\n got %v\nwant %v", got, tc.want)
			}
			if got := redisMemberStarts(e); !slices.Equal(got, tc.starts) {
				t.Fatalf("member starts %v\nwant %v", got, tc.starts)
			}
		})
	}
}

// If the old primary cannot be repointed after FAILOVER it may still carry the promoted mark of
// an earlier in-place promotion, and a restart would make it a second master: the deployment
// stops (after one retry) instead of replacing it as if it were a replica.
func TestRedisClusterHandoverStopsWhenOldPrimaryCannotFollow(t *testing.T) {
	e := newTestEnv(t, 3)
	redisCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.agents.reset()
	handover := handoverHook(e, "svc_x")
	var mu sync.Mutex
	var oldPrimary string
	follows := 0
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case q != nil && q.GetOp() == "handover":
			oldPrimary = q.GetContainerId()
		case q != nil && q.GetOp() == "follow" && q.GetContainerId() == oldPrimary:
			follows++
			return nil, errors.New("client exited with status 1"), true
		}
		return handover(node, m)
	})
	d := e.queue("svc_x", nil)
	got := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "repoint the old primary, member 0") {
		t.Fatalf("error %q", got.Error)
	}
	if follows != 2 {
		t.Fatalf("follow attempts on the old primary: %d, want one retry", follows)
	}
	if log := e.events(d.ID); !strings.Contains(log, "second primary") {
		t.Fatalf("log: %s", log)
	}
	// Member 0 is not recreated as a replica while its state is unknown.
	if got := redisMemberStarts(e); !slices.Equal(got, []string{"1:replica:x--m0", "2:replica:x--m0"}) {
		t.Fatalf("member starts %v", got)
	}
}
