package eastwest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	agenteastwest "github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func redisSvc(id, org, project, slug string) core.Service {
	s := svc(id, org, project, slug, 6379)
	s.Replicas = 3
	s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis"}
	return s
}

func member(id, org, svcID, env, node, addr string, m int, st core.InstanceState) core.Instance {
	w := 100
	if st != core.InstanceHealthy {
		w = 0
	}
	i := inst(id, org, svcID, env, node, addr, st, w)
	i.Member = m
	return i
}

// renderRedis prints the redis routes of a computed set: node: alias=members|primary|probe.
func renderRedis(sets map[string][]*agentpb.EnvProxy, nodes ...string) string {
	var b strings.Builder
	for _, n := range nodes {
		fmt.Fprintf(&b, "%s:", n)
		for _, e := range sets[n] {
			for _, s := range e.GetServices() {
				r := s.GetRedis()
				if r == nil {
					continue
				}
				probe := "-"
				if r.GetProbe() != nil {
					probe = r.GetProbe().GetUser()
				}
				fmt.Fprintf(&b, " %s/%s[%s]=%s|%s|%s|%s", e.GetEnvId(), s.GetAlias(), s.GetServiceId(), strings.Join(r.GetMembers(), ","), r.GetPrimary(), probe, strings.Join(s.GetBackends(), ","))
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestComputeRedisForwarderRoutes(t *testing.T) {
	const h, s, st = core.InstanceHealthy, core.InstanceStarting, core.InstanceStopped
	services := map[string]core.Service{
		"svc_r":   redisSvc("svc_r", "org1", "prj1", "cache"),
		"svc_app": svc("svc_app", "org1", "prj1", "app", 3000),
		// another org's replicated Redis with the same slug and environment id
		"svc_r2":   redisSvc("svc_r2", "org2", "prj2", "cache"),
		"svc_app2": svc("svc_app2", "org2", "prj2", "web", 80),
	}
	insts := []core.Instance{
		// members: the recorded primary is member 1 (on B); member 2 is being replaced on C
		// (old one stopped, new one starting).
		member("m0", "org1", "svc_r", "env", "A", "10.0.0.1:32000", 0, h),
		member("m1", "org1", "svc_r", "env", "B", "10.0.0.2:32001", 1, h),
		member("m2old", "org1", "svc_r", "env", "C", "10.0.0.3:32002", 2, st),
		member("m2", "org1", "svc_r", "env", "C", "10.0.0.3:32012", 2, s),
		// proxies on A and B (legacy HAProxy entry points)
		member("pA", "org1", "svc_r", "env", "A", "10.0.0.1:32100", -1, h),
		member("pB", "org1", "svc_r", "env", "B", "10.0.0.2:32101", -1, h),
		inst("app", "org1", "svc_app", "env", "D", "10.0.0.4:3000", h, 100),
		member("x0", "org2", "svc_r2", "env", "D", "10.0.0.4:33000", 0, h),
		inst("web", "org2", "svc_app2", "env", "A", "10.0.0.1:33001", h, 100),
	}
	in := Input{Instances: insts, Services: services, Nodes: []string{"A", "B", "C", "D"},
		Redis: map[string]RedisInfo{redisKey("svc_r", "env"): {Primary: 1, ProbePassword: "probe-secret"}}}

	// No forwarder anywhere: exactly the legacy sets (no redis field).
	legacy := Compute(in)
	if got := renderRedis(legacy, "A", "B", "C", "D"); got != "A:\nB:\nC:\nD:\n" {
		t.Fatalf("redis routes without the capability:\n%s", got)
	}

	in.Forwarder = map[string]bool{"A": true, "C": true, "D": true}
	got := Compute(in)
	// Nodes without the capability get exactly what they got before.
	if a, b := render(got, "B"), render(legacy, "B"); a != b {
		t.Fatalf("legacy node B changed:\n got %s want %s", a, b)
	}
	// A has org2's environment too (web): its own route, never merged with org1's.
	// org2's Redis has no proxy: its members never carry the slug for HAProxy (no backends).
	want := "A: env/cache[svc_r]=10.0.0.2:32001,10.0.0.1:32000,10.0.0.3:32012|10.0.0.2:32001|berth-probe| env/cache[svc_r2]=10.0.0.4:33000|10.0.0.4:33000|-|\n" +
		"B:\n" +
		"C: env/cache[svc_r]=10.0.0.2:32001,10.0.0.1:32000,10.0.0.3:32012|10.0.0.2:32001|berth-probe|10.0.0.1:32100,10.0.0.2:32101\n" +
		// D: org1's route only; org2's single-member Redis (replicas 3 but one live member)
		// has no recorded info, so primary 0 and no probe.
		"D: env/cache[svc_r]=10.0.0.2:32001,10.0.0.1:32000,10.0.0.3:32012|10.0.0.2:32001|berth-probe|10.0.0.1:32100,10.0.0.2:32101 env/cache[svc_r2]=10.0.0.4:33000|10.0.0.4:33000|-|\n"
	if r := renderRedis(got, "A", "B", "C", "D"); r != want {
		t.Fatalf("redis routes:\n got %s want %s", r, want)
	}
	// Legacy backends kept: on A (a local proxy) the entry has none, as the legacy set lists
	// none; other aliases are untouched.
	for _, e := range got["A"] {
		for _, s := range e.GetServices() {
			if s.GetAlias() != "cache" && s.GetRedis() != nil {
				t.Fatalf("redis route on %s", s.GetAlias())
			}
		}
	}
	// The two orgs never mix: org1's routes list no org2 member and the reverse.
	for _, e := range append(got["A"], got["D"]...) {
		for _, s := range e.GetServices() {
			if s.GetRedis() == nil {
				continue
			}
			org := e.GetLabels()["berth.org"]
			for _, m := range s.GetRedis().GetMembers() {
				if (org == "org1") != !strings.HasSuffix(m, ":33000") {
					t.Fatalf("org %s lists %s", org, m)
				}
			}
		}
	}
}

// A single host publishes members on loopback: the route lists them only on their own node.
func TestComputeRedisLoopbackMembers(t *testing.T) {
	const h = core.InstanceHealthy
	services := map[string]core.Service{"svc_r": redisSvc("svc_r", "org1", "prj1", "cache"), "svc_app": svc("svc_app", "org1", "prj1", "app", 3000)}
	insts := []core.Instance{
		member("m0", "org1", "svc_r", "env", "A", "127.0.0.1:32000", 0, h),
		member("m1", "org1", "svc_r", "env", "A", "127.0.0.1:32001", 1, h),
		member("m2", "org1", "svc_r", "env", "B", "10.0.0.2:32002", 2, h),
		inst("app", "org1", "svc_app", "env", "C", "10.0.0.3:3000", h, 100),
	}
	got := Compute(Input{Instances: insts, Services: services, Nodes: []string{"A", "B", "C"}, Forwarder: map[string]bool{"A": true, "B": true, "C": true},
		Redis: map[string]RedisInfo{redisKey("svc_r", "env"): {Primary: 0, ProbePassword: "p"}}})
	// No proxy: the members never carry the slug for HAProxy envproxies (no backends).
	want := "A: env/cache[svc_r]=127.0.0.1:32000,127.0.0.1:32001,10.0.0.2:32002|127.0.0.1:32000|berth-probe|\n" +
		"B: env/cache[svc_r]=10.0.0.2:32002||berth-probe|\n" +
		"C: env/cache[svc_r]=10.0.0.2:32002||berth-probe|\n"
	if r := renderRedis(got, "A", "B", "C"); r != want {
		t.Fatalf("got %s want %s", r, want)
	}
}

type fwNodes struct {
	nodes
	fw     map[string]bool
	legacy map[string][]*agentpb.LegacyResolverEnv
}

func (f fwNodes) SupportsDBForwarder(id string) bool { return f.fw[id] }
func (f fwNodes) LegacyResolvers(id string) ([]*agentpb.LegacyResolverEnv, bool) {
	return f.legacy[id], true
}

type pwSecrets map[string]string // service|env -> REDIS_PASSWORD

func (p pwSecrets) Resolve(_ context.Context, _ store.OrgStore, env, svc string) (map[string]string, []string, error) {
	return map[string]string{"REDIS_PASSWORD": p[svc+"|"+env]}, nil, nil
}

func TestManagerRedisProbeFromSecrets(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	o := st.Org("org1")
	if err := o.CreateEnvironment(ctx, &core.Environment{ID: "env_prod", ProjectID: "prj1", Kind: core.EnvProduction}); err != nil {
		t.Fatal(err)
	}
	r := redisSvc("svc_r", "org1", "prj1", "cache")
	if err := o.CreateService(ctx, &r); err != nil {
		t.Fatal(err)
	}
	for _, m := range []core.DBMember{{ServiceID: "svc_r", EnvironmentID: "env_prod", Ordinal: 0, NodeID: "nA", Role: core.DBReplica},
		{ServiceID: "svc_r", EnvironmentID: "env_prod", Ordinal: 1, NodeID: "nB", Role: core.DBPrimary}} {
		if err := o.PutDBMember(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range []core.Instance{member("m0", "org1", "svc_r", "env_prod", "nA", "100.64.0.1:32000", 0, core.InstanceHealthy),
		member("m1", "org1", "svc_r", "env_prod", "nB", "100.64.0.2:32001", 1, core.InstanceHealthy)} {
		if err := o.CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	pw := pwSecrets{"svc_r|env_prod": "db-secret-1"}
	m := New(st, fs, fwNodes{nodes: nodes{"nA", "nB"}, fw: map[string]bool{"nA": true}}, Config{Log: quiet(), Secrets: pw})
	m.now = func() time.Time { return time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC) }
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	a := fs.last("nA")
	route := a.GetEnvs()[0].GetServices()[0].GetRedis()
	if route.GetPrimary() != "100.64.0.2:32001" || route.GetMembers()[0] != "100.64.0.2:32001" || len(route.GetMembers()) != 2 {
		t.Fatalf("route %v", route)
	}
	if route.GetProbe().GetUser() != core.RedisProbeUser || route.GetProbe().GetPassword() != core.RedisProbePassword("db-secret-1") {
		t.Fatal("probe credentials not derived from the database password")
	}
	if fs.last("nB").GetEnvs()[0].GetServices()[0].GetRedis() != nil {
		t.Fatal("an agent without the capability got a redis route")
	}
	// A password change alone is pushed again, but the version's hash part does not depend on it.
	pw["svc_r|env_prod"] = "db-secret-2"
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	a2 := fs.last("nA")
	if fs.count("nA") != 2 || a2.GetEnvs()[0].GetServices()[0].GetRedis().GetProbe().GetPassword() != core.RedisProbePassword("db-secret-2") {
		t.Fatal("changed probe password not pushed")
	}
	if strings.SplitN(a.GetVersion(), "-", 2)[1] != strings.SplitN(a2.GetVersion(), "-", 2)[1] {
		t.Fatalf("version hash depends on the probe password: %s %s", a.GetVersion(), a2.GetVersion())
	}
	// Router reports the capability only with secrets configured.
	if !(Router{EW: m}).SupportsDBForwarder("nA") || (Router{EW: m}).SupportsDBForwarder("nB") {
		t.Fatal("router capability")
	}
	m.cfg.Secrets = nil
	if (Router{EW: m}).SupportsDBForwarder("nA") {
		t.Fatal("forwarder mode without probe credentials")
	}
}

// After its proxies retired, a replicated Redis's slug is never a round robin over its members
// for a node that still renders HAProxy envproxies (an agent without the forwarder, or one
// with --forwarder off): writes would land on replicas.
func TestComputeRedisMembersNeverCarryTheSlug(t *testing.T) {
	const h = core.InstanceHealthy
	services := map[string]core.Service{"svc_r": redisSvc("svc_r", "org1", "prj1", "cache"), "svc_app": svc("svc_app", "org1", "prj1", "app", 3000)}
	insts := []core.Instance{
		member("m0", "org1", "svc_r", "env", "A", "10.0.0.1:32000", 0, h),
		member("m1", "org1", "svc_r", "env", "B", "10.0.0.2:32001", 1, h),
		inst("app", "org1", "svc_app", "env", "C", "10.0.0.3:3000", h, 100),
	}
	got := Compute(Input{Instances: insts, Services: services, Nodes: []string{"A", "B", "C"}})
	for _, e := range got["C"] {
		for _, s := range e.GetServices() {
			if s.GetAlias() == "cache" && len(s.GetBackends()) > 0 {
				t.Fatalf("the slug balances over members: %v", s.GetBackends())
			}
		}
	}
}

// REDIS_PASSWORD changed but the database was not redeployed: its members (and their probe
// user) still use the old one, so the routes carry no probe credentials (the agents keep the
// ones they have) instead of ones that fail with WRONGPASS.
func TestManagerRedisProbeNotFromUndeployedPassword(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	o := st.Org("org1")
	if err := o.CreateEnvironment(ctx, &core.Environment{ID: "env_prod", ProjectID: "prj1", Kind: core.EnvProduction}); err != nil {
		t.Fatal(err)
	}
	r := redisSvc("svc_r", "org1", "prj1", "cache")
	if err := o.CreateService(ctx, &r); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for _, i := range []core.Instance{member("m0", "org1", "svc_r", "env_prod", "nA", "100.64.0.1:32000", 0, core.InstanceHealthy),
		member("m1", "org1", "svc_r", "env_prod", "nB", "100.64.0.2:32001", 1, core.InstanceHealthy)} {
		i.CreatedAt = started
		if err := o.CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.SetVariable(ctx, &core.Variable{ID: "var_pw", EnvironmentID: "env_prod", ServiceID: "svc_r", Key: "REDIS_PASSWORD", UpdatedAt: started.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	pw := pwSecrets{"svc_r|env_prod": "db-secret-1"}
	m := New(st, fs, fwNodes{nodes: nodes{"nA", "nB"}, fw: map[string]bool{"nA": true}}, Config{Log: quiet(), Secrets: pw})
	m.now = func() time.Time { return started.Add(48 * time.Hour) }
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fs.last("nA").GetEnvs()[0].GetServices()[0].GetRedis().GetProbe() == nil {
		t.Fatal("no probe for a password the members were started with")
	}
	// Changed after the members started, not redeployed.
	pw["svc_r|env_prod"] = "db-secret-2"
	if err := o.SetVariable(ctx, &core.Variable{ID: "var_pw", EnvironmentID: "env_prod", ServiceID: "svc_r", Key: "REDIS_PASSWORD", UpdatedAt: started.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if p := fs.last("nA").GetEnvs()[0].GetServices()[0].GetRedis().GetProbe(); p != nil {
		t.Fatalf("probe derived from a password the members do not use: %v", p.GetUser())
	}
}

// The password check counts the members of the route's own environment only: an older copy of
// the same database in another environment (a preview) does not withhold the probe credentials
// of production, whose members started after the change.
func TestManagerRedisProbePasswordCheckPerEnvironment(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	o := st.Org("org1")
	for _, e := range []core.Environment{{ID: "env_prod", ProjectID: "prj1", Kind: core.EnvProduction, Name: "production"}, {ID: "env_pr", ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1}} {
		if err := o.CreateEnvironment(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	r := redisSvc("svc_r", "org1", "prj1", "cache")
	if err := o.CreateService(ctx, &r); err != nil {
		t.Fatal(err)
	}
	changed := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	insts := []core.Instance{
		member("m0", "org1", "svc_r", "env_prod", "nA", "100.64.0.1:32000", 0, core.InstanceHealthy),
		member("m1", "org1", "svc_r", "env_prod", "nB", "100.64.0.2:32001", 1, core.InstanceHealthy),
		member("p0", "org1", "svc_r", "env_pr", "nA", "100.64.0.1:32100", 0, core.InstanceHealthy),
		member("p1", "org1", "svc_r", "env_pr", "nB", "100.64.0.2:32101", 1, core.InstanceHealthy),
	}
	for _, i := range insts {
		i.CreatedAt = changed.Add(time.Hour)
		if i.EnvironmentID == "env_pr" {
			i.CreatedAt = changed.Add(-time.Hour) // started before the production change
		}
		if err := o.CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.SetVariable(ctx, &core.Variable{ID: "var_pw", EnvironmentID: "env_prod", ServiceID: "svc_r", Key: "REDIS_PASSWORD", UpdatedAt: changed}); err != nil {
		t.Fatal(err)
	}
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	pw := pwSecrets{"svc_r|env_prod": "db-secret-1", "svc_r|env_pr": "db-secret-pr"}
	m := New(st, fs, fwNodes{nodes: nodes{"nA", "nB"}, fw: map[string]bool{"nA": true}}, Config{Log: quiet(), Secrets: pw})
	m.now = func() time.Time { return changed.Add(48 * time.Hour) }
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range fs.last("nA").GetEnvs() {
		if e.GetEnvId() != "env_prod" {
			continue
		}
		for _, s := range e.GetServices() {
			if s.GetRedis() != nil {
				found = true
				if s.GetRedis().GetProbe().GetPassword() != core.RedisProbePassword("db-secret-1") {
					t.Fatal("production's probe credentials withheld because of another environment's members")
				}
			}
		}
	}
	if !found {
		t.Fatal("no production redis route")
	}
}

// A forwarder node with a local replicated Redis proxy must not emit the Redis slug in both
// Services (via withRedisRoutes) and LocalServices: agent Plan and PlanForward reject duplicate
// aliases.
func TestComputeRedisForwarderValidForAgentPlan(t *testing.T) {
	const h = core.InstanceHealthy
	services := map[string]core.Service{
		"svc_r":   redisSvc("svc_r", "org1", "prj1", "cache"),
		"svc_app": svc("svc_app", "org1", "prj1", "app", 3000),
		"svc_api": svc("svc_api", "org1", "prj1", "api", 8080),
	}
	insts := []core.Instance{
		member("m0", "org1", "svc_r", "env_prod", "A", "10.0.0.1:32000", 0, h),
		member("m1", "org1", "svc_r", "env_prod", "B", "10.0.0.2:32001", 1, h),
		// Local proxy of replicated Redis on forwarder node A:
		member("pA", "org1", "svc_r", "env_prod", "A", "10.0.0.1:32100", -1, h),
		member("pB", "org1", "svc_r", "env_prod", "B", "10.0.0.2:32101", -1, h),
		// Normal local service on A and remote service on B:
		inst("appA", "org1", "svc_app", "env_prod", "A", "10.0.0.1:3000", h, 100),
		inst("apiB", "org1", "svc_api", "env_prod", "B", "10.0.0.2:8080", h, 100),
	}
	sets := Compute(Input{
		Instances: insts,
		Services:  services,
		Nodes:     []string{"A", "B"},
		Forwarder: map[string]bool{"A": true, "B": true},
		Redis:     map[string]RedisInfo{redisKey("svc_r", "env_prod"): {Primary: 0, ProbePassword: "probe-secret"}},
	})
	for _, node := range []string{"A", "B"} {
		req := &agentpb.ApplyEnvProxies{Version: "1", Envs: sets[node]}
		if _, err := agenteastwest.Plan(req); err != nil {
			t.Fatalf("node %s: agent Plan failed: %v", node, err)
		}
		fwd, err := agenteastwest.PlanForward(req)
		if err != nil {
			t.Fatalf("node %s: agent PlanForward failed: %v", node, err)
		}
		if len(fwd) == 0 {
			t.Fatalf("node %s: expected forwarder routes", node)
		}
	}
	// Verify on node A: cache is in Services (with Redis route) and NOT in LocalServices,
	// while normal local service app IS in LocalServices.
	if len(sets["A"]) != 1 {
		t.Fatalf("node A envs = %d, want 1", len(sets["A"]))
	}
	envA := sets["A"][0]
	for _, ls := range envA.GetLocalServices() {
		if ls.GetAlias() == "cache" {
			t.Fatalf("replicated Redis slug %q appeared in LocalServices", ls.GetAlias())
		}
	}
	hasLocalApp := false
	for _, ls := range envA.GetLocalServices() {
		if ls.GetAlias() == "app" {
			hasLocalApp = true
		}
	}
	if !hasLocalApp {
		t.Fatal("normal local service app missing from LocalServices on forwarder node A")
	}
	hasRedisCache := false
	for _, s := range envA.GetServices() {
		if s.GetAlias() == "cache" && s.GetRedis() != nil {
			hasRedisCache = true
		}
	}
	if !hasRedisCache {
		t.Fatal("replicated Redis route for cache missing from Services on forwarder node A")
	}
}
