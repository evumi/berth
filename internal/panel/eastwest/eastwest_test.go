package eastwest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/prototext"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func svc(id, org, project, slug string, port int) core.Service {
	return core.Service{ID: id, OrgID: org, ProjectID: project, Slug: slug, Port: port}
}

func inst(id, org, svcID, env, node, addr string, st core.InstanceState, w int) core.Instance {
	return core.Instance{ID: id, OrgID: org, ServiceID: svcID, EnvironmentID: env, NodeID: node, BackendAddr: addr, State: st, Weight: w}
}

// render prints a computed set compactly: node: env{alias:port=backends ...}.
func render(sets map[string][]*agentpb.EnvProxy, nodes ...string) string {
	var b strings.Builder
	for _, n := range nodes {
		fmt.Fprintf(&b, "%s:", n)
		for _, e := range sets[n] {
			fmt.Fprintf(&b, " %s[%s/%s]{", e.GetEnvId(), e.GetLabels()["berth.org"], e.GetLabels()["berth.project"])
			for i, s := range e.GetServices() {
				if i > 0 {
					b.WriteString(" ")
				}
				fmt.Fprintf(&b, "%s:%d=%s", s.GetAlias(), s.GetPort(), strings.Join(s.GetBackends(), ","))
				for _, x := range s.GetExtraPorts() {
					fmt.Fprintf(&b, "+%d=%s", x.GetPort(), strings.Join(x.GetBackends(), ","))
				}
			}
			b.WriteString("}")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestCompute(t *testing.T) {
	const h, s, d, st = core.InstanceHealthy, core.InstanceStarting, core.InstanceDraining, core.InstanceStopped
	services := map[string]core.Service{
		"svc_app":  svc("svc_app", "org1", "prj1", "app", 3000),
		"svc_db":   svc("svc_db", "org1", "prj1", "db", 5432),
		"svc_wrk":  svc("svc_wrk", "org1", "prj1", "worker", 0),
		"svc_api":  svc("svc_api", "org1", "prj1", "api", 8080),
		"svc_db2":  svc("svc_db2", "org2", "prj2", "db", 5432), // same slug, other org
		"svc_web2": svc("svc_web2", "org2", "prj2", "web", 80),
	}
	insts := []core.Instance{
		// org1 production: app replicas split over A and B, db only on B, a worker on C.
		inst("i1", "org1", "svc_app", "env_prod", "nA", "100.64.0.1:32001", h, 100),
		inst("i2", "org1", "svc_app", "env_prod", "nB", "100.64.0.2:32001", h, 100),
		inst("i3", "org1", "svc_db", "env_prod", "nB", "100.64.0.2:32002", h, 100),
		inst("i4", "org1", "svc_wrk", "env_prod", "nC", "", h, 100),
		// api: new version healthy on C, the old one draining on A (weight 0): A proxies to C.
		inst("i5", "org1", "svc_api", "env_prod", "nC", "100.64.0.3:32005", h, 100),
		inst("i6", "org1", "svc_api", "env_prod", "nA", "100.64.0.1:32006", d, 0),
		// a starting (unrouted) instance never becomes a backend
		inst("i7", "org1", "svc_db", "env_prod", "nC", "100.64.0.3:32007", s, 0),
		// org1 preview of the same project: db on C only; app on A.
		inst("p1", "org1", "svc_db", "env_pr7", "nC", "100.64.0.3:32100", h, 100),
		inst("p2", "org1", "svc_app", "env_pr7", "nA", "100.64.0.1:32101", h, 100),
		// org2: db on B, web on A; a stopped instance of web on C does not make C present.
		inst("o1", "org2", "svc_db2", "env_o2", "nB", "100.64.0.2:32200", h, 100),
		inst("o2", "org2", "svc_web2", "env_o2", "nA", "100.64.0.1:32201", h, 100),
		inst("o3", "org2", "svc_web2", "env_o2", "nC", "100.64.0.3:32202", st, 0),
		// an instance whose service is another org's: ignored entirely
		inst("x1", "org2", "svc_db", "env_o2", "nA", "100.64.0.1:39999", h, 100),
		// loopback backend from a single-node setup: not reachable from another node
		inst("l1", "org1", "svc_api", "env_pr7", "nB", "127.0.0.1:32300", h, 100),
	}
	got := render(Compute(Input{Instances: insts, Services: services, Nodes: []string{"nA", "nB", "nC", "nD"}}), "nA", "nB", "nC", "nD")
	want := strings.Join([]string{
		"nA: env_pr7[org1/prj1]{db:5432=100.64.0.3:32100} env_prod[org1/prj1]{api:8080=100.64.0.3:32005 db:5432=100.64.0.2:32002} env_o2[org2/prj2]{db:5432=100.64.0.2:32200}",
		"nB: env_pr7[org1/prj1]{app:3000=100.64.0.1:32101 db:5432=100.64.0.3:32100} env_prod[org1/prj1]{api:8080=100.64.0.3:32005} env_o2[org2/prj2]{web:80=100.64.0.1:32201}",
		"nC: env_pr7[org1/prj1]{app:3000=100.64.0.1:32101} env_prod[org1/prj1]{app:3000=100.64.0.1:32001,100.64.0.2:32001 db:5432=100.64.0.2:32002}",
		"nD:",
	}, "\n") + "\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// No set ever contains a backend of another org or another environment.
func TestComputeNeverCrossesEnvironments(t *testing.T) {
	services := map[string]core.Service{
		"a": svc("a", "org1", "p1", "db", 5432),
		"b": svc("b", "org2", "p2", "db", 5432),
		"c": svc("c", "org1", "p1", "app", 80),
		"d": svc("d", "org2", "p2", "app", 80),
	}
	var insts []core.Instance
	for n := range 4 {
		node := fmt.Sprintf("n%d", n)
		for _, e := range []struct{ org, svc, env string }{{"org1", "a", "e1"}, {"org2", "b", "e2"}, {"org1", "c", "e1"}, {"org2", "d", "e2"}, {"org1", "a", "e3"}} {
			if (n+len(e.svc)+len(e.env))%2 == 0 {
				continue
			}
			addr := fmt.Sprintf("100.64.%d.%d:3%d", n, len(insts), len(insts))
			insts = append(insts, inst(fmt.Sprintf("i%d", len(insts)), e.org, e.svc, e.env, node, addr, core.InstanceHealthy, 100))
		}
	}
	owner := map[string]core.Instance{}
	for _, i := range insts {
		owner[i.BackendAddr] = i
	}
	sets := Compute(Input{Instances: insts, Services: services, Nodes: []string{"n0", "n1", "n2", "n3"}})
	for node, envs := range sets {
		for _, e := range envs {
			for _, s := range e.GetServices() {
				for _, b := range s.GetBackends() {
					o := owner[b]
					if o.EnvironmentID != e.GetEnvId() || o.OrgID != e.GetLabels()["berth.org"] || services[o.ServiceID].Slug != s.GetAlias() {
						t.Fatalf("node %s env %s alias %s lists %s of %s/%s", node, e.GetEnvId(), s.GetAlias(), b, o.OrgID, o.EnvironmentID)
					}
					if o.NodeID == node {
						t.Fatalf("node %s proxies to itself", node)
					}
				}
			}
		}
	}
}

func TestComputeProjectMismatch(t *testing.T) {
	services := map[string]core.Service{
		"a": svc("a", "org1", "p1", "db", 5432),
		"b": svc("b", "org1", "p2", "app", 80),
	}
	insts := []core.Instance{
		inst("1", "org1", "a", "e1", "n1", "100.64.0.1:1", core.InstanceHealthy, 100),
		inst("2", "org1", "b", "e1", "n2", "100.64.0.2:2", core.InstanceHealthy, 100),
	}
	if got := render(Compute(Input{Instances: insts, Services: services, Nodes: []string{"n1", "n2"}}), "n1", "n2"); got != "n1:\nn2:\n" {
		t.Fatalf("an environment spanning two projects must be skipped, got\n%s", got)
	}
}

// ---------- manager ----------

type fakeSender struct {
	mu    sync.Mutex
	msgs  map[string][]*agentpb.ApplyEnvProxies
	fail  map[string]bool
	other []string
}

func (f *fakeSender) Send(_ context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ep := cmd.GetEnvProxies(); ep != nil {
		if f.fail[node] {
			return nil, errors.New("offline")
		}
		f.msgs[node] = append(f.msgs[node], ep)
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_EnvProxies{EnvProxies: &agentpb.EnvProxiesResult{Version: ep.GetVersion()}}}, nil
	}
	f.other = append(f.other, fmt.Sprintf("%T", cmd.GetCmd()))
	return &agentpb.CommandResult{Ok: true}, nil
}

func (f *fakeSender) Subscribe(string) (<-chan *agentpb.LogChunk, func()) { return nil, func() {} }

func (f *fakeSender) count(node string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.msgs[node])
}

func (f *fakeSender) last(node string) *agentpb.ApplyEnvProxies {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.msgs[node]
	if len(m) == 0 {
		return nil
	}
	return m[len(m)-1]
}

type nodes []string

func (n nodes) ConnectedNodes() []string { return n }

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestManagerSyncVersions(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	o := st.Org("org1")
	if err := o.CreateEnvironment(ctx, &core.Environment{ID: "env_prod", ProjectID: "prj1", Kind: core.EnvProduction, DNSCode: "abc234"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []core.Service{svc("svc_app", "org1", "prj1", "app", 3000), svc("svc_db", "org1", "prj1", "db", 5432)} {
		if err := o.CreateService(ctx, &s); err != nil {
			t.Fatal(err)
		}
	}
	add := func(i core.Instance) {
		if err := o.CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
	add(inst("i1", "org1", "svc_app", "env_prod", "nA", "100.64.0.1:32001", core.InstanceHealthy, 100))
	add(inst("i2", "org1", "svc_db", "env_prod", "nB", "100.64.0.2:32002", core.InstanceHealthy, 100))

	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(st, fs, nodes{"nA", "nB"}, Config{Log: quiet()})
	clock := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return clock }

	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	a1 := fs.last("nA")
	if a1 == nil || len(a1.GetEnvs()) != 1 || a1.GetEnvs()[0].GetServices()[0].GetAlias() != "db" {
		t.Fatalf("nA got %v", prototext.Format(a1))
	}
	b1 := fs.last("nB")
	if b1 == nil || b1.GetEnvs()[0].GetServices()[0].GetAlias() != "app" {
		t.Fatalf("nB got %v", b1)
	}
	if a1.GetVersion() >= b1.GetVersion() && a1.GetVersion() == b1.GetVersion() {
		t.Fatalf("versions must be distinct: %s %s", a1.GetVersion(), b1.GetVersion())
	}

	// Nothing changed: no push.
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fs.count("nA") != 1 || fs.count("nB") != 1 {
		t.Fatal("unchanged sets must not be pushed again")
	}

	// A second db replica on C (a new node B does not see): only nA's set changes, the version
	// grows even though the clock did not move.
	add(inst("i3", "org1", "svc_db", "env_prod", "nC", "100.64.0.3:32003", core.InstanceHealthy, 100))
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fs.count("nA") != 2 || fs.count("nB") != 1 {
		t.Fatalf("pushes: nA=%d nB=%d", fs.count("nA"), fs.count("nB"))
	}
	a2 := fs.last("nA")
	if !(a2.GetVersion() > a1.GetVersion() && a2.GetVersion() > b1.GetVersion()) {
		t.Fatalf("version not monotonic: %s after %s/%s", a2.GetVersion(), a1.GetVersion(), b1.GetVersion())
	}
	if got := a2.GetEnvs()[0].GetServices()[0].GetBackends(); len(got) != 2 {
		t.Fatalf("backends = %v", got)
	}

	// A failed push is retried with the same version at the next sync.
	fs.fail["nA"] = true
	add(inst("i4", "org1", "svc_db", "env_prod", "nB", "100.64.0.2:32004", core.InstanceHealthy, 100))
	if err := m.Sync(ctx); err == nil || !strings.Contains(err.Error(), "nA") {
		t.Fatalf("err = %v", err)
	}
	fs.fail["nA"] = false
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := fs.count("nA"); n != 3 {
		t.Fatalf("nA pushes = %d", n)
	}

	// A reconnected node gets its set again (same content, same version).
	before := fs.last("nB").GetVersion()
	m.NodeConnected("nB")
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fs.count("nB") != 2 || fs.last("nB").GetVersion() <= before {
		t.Fatalf("nB after reconnect: %d pushes, version %s (before %s)", fs.count("nB"), fs.last("nB").GetVersion(), before)
	}
}

func TestAgentsHook(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	o := st.Org("org1")
	if err := o.CreateEnvironment(ctx, &core.Environment{ID: "env_prod", ProjectID: "prj1", Kind: core.EnvProduction, DNSCode: "abc234"}); err != nil {
		t.Fatal(err)
	}
	s1, s2 := svc("svc_app", "org1", "prj1", "app", 3000), svc("svc_db", "org1", "prj1", "db", 5432)
	_ = o.CreateService(ctx, &s1)
	_ = o.CreateService(ctx, &s2)
	db := inst("i2", "org1", "svc_db", "env_prod", "nB", "100.64.0.2:32002", core.InstanceHealthy, 100)
	_ = o.CreateInstance(ctx, &db)

	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(st, fs, nodes{"nA", "nB"}, Config{Log: quiet()})
	hooked := Agents{Inner: fs, EW: m}

	// The orchestrator records the starting instance, then sends RunContainer: nA must have its
	// db proxy before the container starts.
	app := inst("i1", "org1", "svc_app", "env_prod", "nA", "", core.InstanceStarting, 0)
	_ = o.CreateInstance(ctx, &app)
	if _, err := hooked.Send(ctx, "nA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{}}}); err != nil {
		t.Fatal(err)
	}
	if fs.last("nA") == nil || fs.last("nA").GetEnvs()[0].GetServices()[0].GetAlias() != "db" {
		t.Fatal("RunContainer was sent before the node had its proxy")
	}
	if len(fs.other) != 1 {
		t.Fatalf("inner sends: %v", fs.other)
	}
	// Stop triggers an asynchronous sync.
	if _, err := hooked.Send(ctx, "nA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.trigger:
	default:
		t.Fatal("stop did not trigger a sync")
	}
}

func TestRunDebounces(t *testing.T) {
	st := memstore.New()
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(st, fs, nodes{"nA"}, Config{Log: quiet(), Debounce: 20 * time.Millisecond, Resync: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	for range 5 {
		m.Trigger()
	}
	deadline := time.Now().Add(2 * time.Second)
	for fs.count("nA") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	if n := fs.count("nA"); n != 1 {
		t.Fatalf("pushes = %d, want 1 (empty set, then nothing changed)", n)
	}
}

// A clustered database's members are reached by their member alias and its proxies by the
// slug; before any proxy is live (migration from a single copy) members carry the slug too.
func TestComputeClusterAliases(t *testing.T) {
	const h = core.InstanceHealthy
	pg := svc("svc_pg", "org1", "prj1", "pg", 5432)
	pg.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}
	app := svc("svc_app", "org1", "prj1", "app", 3000)
	services := map[string]core.Service{"svc_pg": pg, "svc_app": app}
	member := func(id, node, addr string, m int) core.Instance {
		i := inst(id, "org1", "svc_pg", "production", node, addr, h, 100)
		i.Member = m
		return i
	}
	base := []core.Instance{
		member("m0", "A", "10.0.0.1:5432", 0),
		member("m1", "B", "10.0.0.2:5432", 1),
		inst("app", "org1", "svc_app", "production", "C", "10.0.0.3:3000", h, 100),
	}
	got := render(Compute(Input{Instances: base, Services: services, Nodes: []string{"C"}}), "C")
	if want := "C: production[org1/prj1]{pg:5432=10.0.0.1:5432,10.0.0.2:5432 pg--m0:5432=10.0.0.1:5432 pg--m1:5432=10.0.0.2:5432}\n"; got != want {
		t.Errorf("without proxies:\n got %s want %s", got, want)
	}
	withProxy := append(base, member("px", "A", "10.0.0.1:6432", -1))
	got = render(Compute(Input{Instances: withProxy, Services: services, Nodes: []string{"A", "C"}}), "A", "C")
	want := "A: production[org1/prj1]{app:3000=10.0.0.3:3000 pg--m1:5432=10.0.0.2:5432}\n" +
		"C: production[org1/prj1]{pg:5432=10.0.0.1:6432 pg--m0:5432=10.0.0.1:5432 pg--m1:5432=10.0.0.2:5432}\n"
	if got != want {
		t.Errorf("with a proxy:\n got %s want %s", got, want)
	}
}

// A D2 replica dials its primary's member alias on the replication port, which is not the
// service port: only member aliases forward it, and only to members on other nodes.
func TestComputeMemberExtraPorts(t *testing.T) {
	const h = core.InstanceHealthy
	d2 := svc("svc_d2", "org1", "prj1", "d2", 8080)
	d2.Platform, d2.Replicas = core.PlatformD2, 2
	d2.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}
	member := func(id, node, addr, repl string, m int) core.Instance {
		i := inst(id, "org1", "svc_d2", "production", node, addr, h, 100)
		i.Member, i.ExtraBackends = m, map[int]string{5001: repl}
		return i
	}
	in := Input{Instances: []core.Instance{
		member("m0", "A", "10.0.0.1:40000", "10.0.0.1:40001", 0),
		member("m1", "B", "10.0.0.2:40000", "10.0.0.2:40001", 1),
	}, Services: map[string]core.Service{"svc_d2": d2}, Nodes: []string{"A", "B"}}
	got := render(Compute(in), "A", "B")
	want := "A: production[org1/prj1]{d2--m1:8080=10.0.0.2:40000+5001=10.0.0.2:40001}\n" +
		"B: production[org1/prj1]{d2--m0:8080=10.0.0.1:40000+5001=10.0.0.1:40001}\n"
	if got != want {
		t.Errorf("got %s want %s", got, want)
	}
	// A third node sees both members; the slug alias never carries the replication port.
	in.Instances = append(in.Instances, inst("app", "org1", "svc_d2", "production", "C", "", core.InstanceStarting, 0))
	in.Nodes = []string{"C"}
	got = render(Compute(in), "C")
	want = "C: production[org1/prj1]{d2:8080=10.0.0.1:40000,10.0.0.2:40000 d2--m0:8080=10.0.0.1:40000+5001=10.0.0.1:40001 d2--m1:8080=10.0.0.2:40000+5001=10.0.0.2:40001}\n"
	if got != want {
		t.Errorf("third node: got %s want %s", got, want)
	}
}

type capNodes struct {
	nodes
	capable map[string]bool
}

func (c capNodes) SupportsExtraPorts(id string) bool { return c.capable[id] }

// An agent without extra ports gets proxies without them; the computed set is left intact.
func TestForAgentStripsExtraPorts(t *testing.T) {
	m := New(memstore.New(), &fakeSender{}, capNodes{nodes{"nA", "nB"}, map[string]bool{"nA": true}}, Config{Log: quiet()})
	envs := []*agentpb.EnvProxy{{EnvId: "e", Services: []*agentpb.ProxiedService{{Alias: "d2--m0", Port: 8080,
		ExtraPorts: []*agentpb.ProxiedPort{{Port: 5001, Backends: []string{"100.64.0.2:40001"}}}}}}}
	if got := m.forAgent("nA", envs); len(got[0].GetServices()[0].GetExtraPorts()) != 1 {
		t.Fatal("capable agent lost its extra ports")
	}
	got := m.forAgent("nB", envs)
	if len(got[0].GetServices()[0].GetExtraPorts()) != 0 || got[0].GetServices()[0].GetAlias() != "d2--m0" {
		t.Fatalf("older agent got %v", prototext.Format(got[0]))
	}
	if len(envs[0].GetServices()[0].GetExtraPorts()) != 1 {
		t.Fatal("computed set mutated")
	}
	if !m.warned["nB"] {
		t.Fatal("no warning recorded")
	}
}

// Connected: every node of this fake is connected (what an Agents without the method meant before).
func (*fakeSender) Connected(string) bool { return true }

// A member whose traffic was withdrawn (it exited once) keeps its member alias: a replica on
// another node dials its primary by it. Clients still reach only routed instances (the slug).
func TestComputeWithdrawnMemberKeepsItsAlias(t *testing.T) {
	pg := svc("svc_pg", "org1", "prj1", "pg", 5432)
	pg.Replicas = 2
	pg.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}
	member := func(id, node, addr string, m, weight int, st core.InstanceState) core.Instance {
		i := inst(id, "org1", "svc_pg", "production", node, addr, st, weight)
		i.Member = m
		return i
	}
	in := Input{Instances: []core.Instance{
		member("m0", "A", "10.0.0.1:40000", 0, 0, core.InstanceHealthy), // withdrawn
		member("m1", "B", "10.0.0.2:40000", 1, 100, core.InstanceHealthy),
		member("px", "B", "10.0.0.2:40100", -1, 100, core.InstanceHealthy),
		member("m2", "C", "10.0.0.3:40000", 2, 0, core.InstanceFailed),
	}, Services: map[string]core.Service{"svc_pg": pg}, Nodes: []string{"A", "B"}}
	got := render(Compute(in), "A", "B")
	want := "A: production[org1/prj1]{pg:5432=10.0.0.2:40100 pg--m1:5432=10.0.0.2:40000}\n" +
		"B: production[org1/prj1]{pg--m0:5432=10.0.0.1:40000}\n"
	if got != want {
		t.Errorf("got %s want %s", got, want)
	}
}

type waitBlockingSender struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

func (b *waitBlockingSender) Send(ctx context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	b.mu.Lock()
	b.calls++
	n := b.calls
	b.mu.Unlock()
	if n == 1 && b.started != nil {
		close(b.started)
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_EnvProxies{
		EnvProxies: &agentpb.EnvProxiesResult{Version: cmd.GetEnvProxies().GetVersion()},
	}}, nil
}

func TestManagerRunPushSkipsAckedAndNodeGoneCleansUp(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	bs := &waitBlockingSender{started: make(chan struct{}), release: make(chan struct{})}
	m := New(st, bs, capNodes{nodes{"nA"}, map[string]bool{}}, Config{Log: quiet(), Debounce: 5 * time.Millisecond, Resync: time.Hour})

	// Seed warned maps to verify NodeGone clears them.
	m.sentMu.Lock()
	m.warned = map[string]bool{"nA": true}
	m.warnedInstance = map[string]bool{"nA": true}
	m.sentMu.Unlock()

	p := push{node: "nA", hash: "h1", msg: &agentpb.ApplyEnvProxies{Version: "0000000000000002-aaaaaaaaaaaa"}}
	m.sentMu.Lock()
	m.sent["nA"] = sentState{hash: p.hash, version: p.msg.GetVersion()}
	m.sentMu.Unlock()

	// Start two concurrent runPushes of the same version: the second must see acked and skip the RPC.
	res1Ch := make(chan pushResult, 1)
	go func() { res1Ch <- m.runPush(ctx, p) }()
	<-bs.started
	res2Ch := make(chan pushResult, 1)
	go func() { res2Ch <- m.runPush(ctx, p) }()
	time.Sleep(15 * time.Millisecond)
	close(bs.release)

	if r1 := <-res1Ch; r1.err != nil {
		t.Fatalf("first push failed: %v", r1.err)
	}
	if r2 := <-res2Ch; r2.err != nil {
		t.Fatalf("second push failed: %v", r2.err)
	}
	bs.mu.Lock()
	calls := bs.calls
	bs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("sender calls = %d, want 1 (duplicate acked version must be skipped)", calls)
	}

	m.NodeGone("nA")
	m.sentMu.Lock()
	_, hasSent := m.sent["nA"]
	_, hasWarn := m.warned["nA"]
	_, hasWarnInst := m.warnedInstance["nA"]
	m.sentMu.Unlock()
	m.pushMu.Lock()
	_, hasWorker := m.workers["nA"]
	_, hasPushLock := m.pushing["nA"]
	m.pushMu.Unlock()
	if hasSent || hasWarn || hasWarnInst || hasWorker || hasPushLock {
		t.Fatalf("NodeGone left state behind: sent=%v warn=%v warnInst=%v worker=%v pushLock=%v",
			hasSent, hasWarn, hasWarnInst, hasWorker, hasPushLock)
	}
}

func TestManagerRunWaitsForWorkers(t *testing.T) {
	st := memstore.New()
	bs := &waitBlockingSender{started: make(chan struct{}), release: make(chan struct{})}
	m := New(st, bs, nodes{"nA"}, Config{Log: quiet(), Debounce: 5 * time.Millisecond, Resync: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	m.Trigger()
	<-bs.started
	cancel()
	// Run must wait for the background enqueue worker to finish (its ctx cancels immediately).
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit after cancel")
	}
	m.pushMu.Lock()
	nWorkers := len(m.workers)
	m.pushMu.Unlock()
	if nWorkers != 0 {
		t.Fatalf("workers map still has %d entries after Run returned", nWorkers)
	}
}

type fakeRouterInner struct{ calls int }

func (f *fakeRouterInner) RefreshRoutes(context.Context) error       { f.calls++; return nil }
func (f *fakeRouterInner) RefreshNode(context.Context, string) error { return nil }
func (f *fakeRouterInner) Converge(context.Context) error            { return nil }

func TestRouterRefreshRoutesTriggersOnce(t *testing.T) {
	m := New(memstore.New(), &fakeSender{}, nodes{}, Config{Log: quiet()})
	triggers := 0
	m.OnTrigger(func() { triggers++ })
	inner := &fakeRouterInner{}
	r := Router{Inner: inner, EW: m}
	if err := r.RefreshRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if inner.calls != 1 || triggers != 1 {
		t.Fatalf("inner=%d triggers=%d, want 1 and 1", inner.calls, triggers)
	}
}
