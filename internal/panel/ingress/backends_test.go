package ingress

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// app creates a public service with a live deployment, a hostname and routed instances.
type instanceSpec struct {
	id, node, addr string
}

func app(t *testing.T, st *memstore.Store, org, id, host string, generated bool, mut func(*core.Service), insts ...instanceSpec) {
	t.Helper()
	ctx := context.Background()
	os := st.Org(org)
	svc := &core.Service{ID: id, Name: id, Public: true, Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "nginx"}, Health: core.HealthCheck{Path: "/healthz"}}
	if mut != nil {
		mut(svc)
	}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ID: "dom_" + id, ServiceID: id, EnvironmentID: "prod", Hostname: host, Generated: generated}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep_" + id, ServiceID: id, EnvironmentID: "prod", Status: core.DeployLive, Image: "nginx"}); err != nil {
		t.Fatal(err)
	}
	for _, i := range insts {
		if err := os.CreateInstance(ctx, &core.Instance{ID: i.id, OrgID: org, DeploymentID: "dep_" + id, ServiceID: id, EnvironmentID: "prod", NodeID: i.node, ContainerID: "ctr-" + i.id, BackendAddr: i.addr, State: core.InstanceHealthy, Weight: 100}); err != nil {
			t.Fatal(err)
		}
	}
}

// meshNodes gives the candidate and a second worker mesh addresses.
func meshNodes(t *testing.T, st *memstore.Store) {
	t.Helper()
	ctx := context.Background()
	w, _ := st.System().Node(ctx, "worker")
	w.BackendIP, w.Name = "100.64.0.2", "tokyo-2"
	if err := st.System().UpsertNode(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "other", Name: "tokyo-1", Worker: true, Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.1", PublicIP: "203.0.113.11", Version: "v0.0.64"}); err != nil {
		t.Fatal(err)
	}
}

func promoted(t *testing.T, m *Manager) {
	t.Helper()
	ctx := context.Background()
	if err := m.Start(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	if err := m.promote(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
}

func backendOf(v *View, host string) (Record, bool) {
	for _, r := range v.Records {
		if r.Host == host {
			return r, true
		}
	}
	for _, r := range v.Blocked {
		if r.Host == host {
			return r, false
		}
	}
	return Record{}, false
}

// TestBackendVerificationStates covers served / partial / unserved and where View puts them:
// a single-copy service on the other node with a mesh address is served; two nodes with one
// instance each, one of them loopback on the other node, is partial (switchable with a
// warning); a service whose only instance is loopback on the other node is unserved and
// blocked; the loopback instance is reported without being dialled, with the migration mode.
func TestBackendVerificationStates(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "solo", "solo.example.com", false, nil, instanceSpec{"i_solo", "other", "100.64.0.1:32001"})
	app(t, st, "o1", "pair", "pair.example.com", false, func(s *core.Service) { s.Replicas = 2 }, instanceSpec{"i_pair_a", "worker", "127.0.0.1:32002"}, instanceSpec{"i_pair_b", "other", "127.0.0.1:32003"})
	app(t, st, "o1", "legacy", "legacy.example.com", false, nil, instanceSpec{"i_legacy", "other", "127.0.0.1:32004"})
	app(t, st, "o1", "db", "db.example.com", false, func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} }, instanceSpec{"i_db", "other", "127.0.0.1:32005"})
	promoted(t, m)
	ctx := context.Background()
	v, err := m.View(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	switchable := map[string]bool{}
	for _, r := range append(append([]Record{}, v.Records...), v.Blocked...) {
		states[r.Host] = r.Backend
	}
	for _, r := range v.Records {
		switchable[r.Host] = true
	}
	want := map[string]string{
		"panel.example.com": core.IngressServed, "*.harbor.preview.example.com": core.IngressServed,
		"solo.example.com": core.IngressServed, "pair.example.com": core.IngressPartial,
		"legacy.example.com": core.IngressUnserved, "db.example.com": core.IngressUnserved,
	}
	if !reflect.DeepEqual(states, want) {
		t.Fatalf("backend states %+v", states)
	}
	if !switchable["solo.example.com"] || !switchable["pair.example.com"] || switchable["legacy.example.com"] || switchable["db.example.com"] {
		t.Fatalf("switchable %+v", switchable)
	}
	if v.Summary != (Summary{Switchable: 4, Blocked: 2}) {
		t.Fatalf("summary %+v", v.Summary)
	}
	// Loopback instances of the other node are never dialled; the same-node loopback one and
	// the mesh one are.
	dials := a.dials()
	for _, addr := range dials {
		if addr == "127.0.0.1:32003" || addr == "127.0.0.1:32004" || addr == "127.0.0.1:32005" {
			t.Fatalf("dialled a loopback backend of another node: %v", dials)
		}
	}
	if len(dials) != 2 {
		t.Fatalf("dialled %v", dials)
	}
	legacy, _ := backendOf(v, "legacy.example.com")
	if len(legacy.Instances) != 1 || legacy.Instances[0].OK || legacy.Instances[0].Reason != core.IngressLoopbackOnNode || legacy.Instances[0].Migrate != core.MigrateRolling || legacy.Instances[0].NodeName != "tokyo-1" || !strings.Contains(legacy.Instances[0].Hint, "Migrate legacy") || legacy.CheckedAt == nil {
		t.Fatalf("legacy instance %+v", legacy)
	}
	db, _ := backendOf(v, "db.example.com")
	if db.Instances[0].Migrate != core.MigrateRestart || !strings.Contains(db.Instances[0].Hint, "stops once") {
		t.Fatalf("stateful instance %+v", db.Instances[0])
	}
	solo, _ := backendOf(v, "solo.example.com")
	if !solo.Instances[0].OK || solo.Instances[0].Reason != "" || solo.Instances[0].Addr != "100.64.0.1:32001" || solo.Instances[0].Service != "solo" {
		t.Fatalf("solo instance %+v", solo.Instances[0])
	}
	// Verification only observes: no deployment was queued for any service.
	for _, id := range []string{"solo", "pair", "legacy", "db"} {
		ds, _ := st.Org("o1").Deployments(ctx, id, "prod", 10)
		if len(ds) != 1 {
			t.Fatalf("verification queued a deployment for %s: %+v", id, ds)
		}
	}
	// The persisted results survive a re-read of the node row.
	n, _ := st.System().Node(ctx, "worker")
	if len(n.IngressBackends) != 4 {
		t.Fatalf("persisted %+v", n.IngressBackends)
	}
}

// TestLoopbackOnNodeWithoutMeshAddressIsNotMigratable: the other node itself has no mesh
// backend address, so recreating the container would not help; the hint says so.
func TestLoopbackOnNodeWithoutMeshAddressIsNotMigratable(t *testing.T) {
	m, st, _ := fixture(t)
	ctx := context.Background()
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "other", Name: "tokyo-1", Worker: true, Status: core.NodeOnline, BackendIP: "127.0.0.1", Version: "v0.0.64"}); err != nil {
		t.Fatal(err)
	}
	app(t, st, "o1", "legacy", "legacy.example.com", false, nil, instanceSpec{"i_legacy", "other", "127.0.0.1:32004"})
	promoted(t, m)
	v, _ := m.View(ctx, "worker")
	r, ok := backendOf(v, "legacy.example.com")
	if ok || r.Instances[0].Migrate != "" || r.Instances[0].Reason != core.IngressLoopbackOnNode || !strings.Contains(r.Instances[0].Hint, "--backend-ip") {
		t.Fatalf("%+v", r)
	}
}

// TestBackendFailureDoesNotRollBack: an unreachable or unhealthy backend keeps the hostname out
// of the switchable list but never fails the promotion, and the dial error is recorded.
func TestBackendFailureDoesNotRollBack(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "down", "down.example.com", false, nil, instanceSpec{"i_down", "other", "100.64.0.1:32001"})
	app(t, st, "o1", "sick", "sick.example.com", false, nil, instanceSpec{"i_sick", "other", "100.64.0.1:32002"})
	app(t, st, "o1", "gone", "gone.example.com", false, nil, instanceSpec{"i_gone", "other", "100.64.0.1:32003"})
	a.health = func(addr string) (*agentpb.CommandResult, error) {
		switch addr {
		case "100.64.0.1:32001":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: "dial tcp 100.64.0.1:32001: i/o timeout"}}}, nil
		case "100.64.0.1:32002":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Detail: "not healthy within 5s: http status 503"}}}, nil
		default:
			return nil, errors.New("agent disconnected")
		}
	}
	promoted(t, m)
	ctx := context.Background()
	n, _ := st.System().Node(ctx, "worker")
	if !n.Ingress || n.IngressPhase != "ready" {
		t.Fatalf("backend failure changed the promotion outcome: %+v", n)
	}
	if last := a.commands[len(a.commands)-1]; last == "reset" {
		t.Fatal("backend failure rolled the promotion back")
	}
	v, _ := m.View(ctx, "worker")
	if len(v.Records) != 2 || len(v.Blocked) != 3 { // panel + wildcard switchable
		t.Fatalf("records %d blocked %d", len(v.Records), len(v.Blocked))
	}
	for host, want := range map[string][2]string{
		"down.example.com": {core.IngressUnreachable, "i/o timeout"},
		"sick.example.com": {core.IngressUnhealthy, "http status 503"},
		"gone.example.com": {core.IngressAgentUnavailable, "agent disconnected"},
	} {
		r, ok := backendOf(v, host)
		if ok || r.Backend != core.IngressUnserved || r.Instances[0].Reason != want[0] || !strings.Contains(r.Instances[0].Detail, want[1]) || r.Instances[0].Hint == "" {
			t.Fatalf("%s: %+v", host, r)
		}
	}
}

// TestRecheckUpdatesResults: once the backend answers, POST .../recheck turns the hostname
// served, with a newer checked_at; a second concurrent recheck is refused; a node that is not
// ready has nothing to recheck.
func TestRecheckUpdatesResults(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	a.health = func(string) (*agentpb.CommandResult, error) { return nil, errors.New("not yet") }
	if _, err := m.Recheck(context.Background(), "worker"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("recheck before ready: %v", err)
	}
	now := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	promoted(t, m)
	ctx := context.Background()
	v, _ := m.View(ctx, "worker")
	if r, ok := backendOf(v, "app.example.com"); ok || r.Backend != core.IngressUnserved || !r.CheckedAt.Equal(now) {
		t.Fatalf("before: %+v", r)
	}
	a.health = nil
	now = now.Add(time.Minute)
	v, err := m.Recheck(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := backendOf(v, "app.example.com"); !ok || r.Backend != core.IngressServed || !r.CheckedAt.Equal(now) || !r.Instances[0].OK {
		t.Fatalf("after: %+v", r)
	}
	if v.Summary != (Summary{Switchable: 3}) {
		t.Fatalf("summary %+v", v.Summary)
	}
}

// TestRollbackClearsBackendResults: a promotion that is rolled back (here: the commit never
// acknowledged and the retry budget spent) leaves no stale verification behind, and a new
// attempt starts without one.
func TestRollbackClearsBackendResults(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	a.commitError = true
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted missing commit ACK")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.IngressPhase != "activating" || n.Ingress || len(n.IngressBackends) != 1 {
		t.Fatalf("after verifying: %+v", n)
	}
	if err := m.rollback(ctx, "worker", "commit never acknowledged"); err != nil {
		t.Fatal(err)
	}
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "failed" || n.Ingress || len(n.IngressBackends) != 0 {
		t.Fatalf("after rollback: %+v", n)
	}
	if err := st.System().SetNodeIngressBackends(ctx, "worker", []core.IngressHostname{{Host: "stale.example.com"}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	n, _ = st.System().Node(ctx, "worker")
	if len(n.IngressBackends) != 0 {
		t.Fatalf("a new attempt kept stale results: %+v", n.IngressBackends)
	}
}

// TestPublicProbeGatesReadyBeforeBackends: the public HTTPS probe still decides the promotion;
// when it fails nothing is verified, nothing persisted, and the node is rolled back.
func TestPublicProbeGatesReadyBeforeBackends(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	m.verify = func(context.Context, core.Node) error { return errors.New("probe failed") }
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted failed probe")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.Ingress || n.IngressPhase != "failed" || len(n.IngressBackends) != 0 || len(a.dials()) != 0 {
		t.Fatalf("%+v dials %v", n, a.dials())
	}
}

// TestReadyOnlyAfterCommitAck pins the flag/phase order through the fake agent: when the
// commit command arrives the node is still "activating" without the ingress flag; both are
// written after the acknowledgement.
func TestReadyOnlyAfterCommitAck(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	seen := make(chan core.Node, 1)
	base := a
	m.c.Agents = agentsFunc{base, func(msg *agentpb.PanelMessage) {
		if r := msg.GetConfigureIngress(); r != nil && r.GetCommit() {
			n, _ := st.System().Node(ctx, "worker")
			seen <- *n
		}
	}}
	promoted(t, m)
	n := <-seen
	if n.Ingress || n.IngressPhase != "activating" {
		t.Fatalf("at commit time: ingress=%v phase=%s", n.Ingress, n.IngressPhase)
	}
	n2, _ := st.System().Node(ctx, "worker")
	if !n2.Ingress || n2.IngressPhase != "ready" {
		t.Fatalf("after ack: %+v", n2)
	}
}

// agentsFunc wraps fakeAgents to observe every command before it is answered.
type agentsFunc struct {
	*fakeAgents
	observe func(*agentpb.PanelMessage)
}

func (a agentsFunc) Send(ctx context.Context, id string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.observe(msg)
	return a.fakeAgents.Send(ctx, id, msg)
}

// TestRunResumesVerifying: a panel restart while a node sits in "verifying" resumes the
// promotion through Run (revalidating from the start) and ends ready with fresh backend
// results.
func TestRunResumesVerifying(t *testing.T) {
	m, st, _ := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := m.Start(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"plugins", "routes", "opening", "verifying"} {
		n, _ := st.System().Node(ctx, "worker")
		if err := st.System().SetNodeIngressPhase(ctx, "worker", n.IngressPhase, next, ""); err != nil {
			t.Fatal(err)
		}
	}
	go m.Run(ctx)
	deadline := time.Now().Add(12 * time.Second)
	for {
		n, _ := st.System().Node(ctx, "worker")
		if n.IngressPhase == "ready" {
			if !n.Ingress || len(n.IngressBackends) != 1 || n.IngressBackends[0].State != core.IngressServed {
				t.Fatalf("resumed without verification: %+v", n)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run did not resume verifying: %+v", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestRoutesPushedRechecksOnce: route pushes after a deployment trigger one debounced backend
// re-check of the ready node, and are ignored for a node that is not an active ingress.
func TestRoutesPushedRechecksOnce(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	m.recheckDelay = 30 * time.Millisecond
	m.RoutesPushed("worker") // not ready yet: nothing happens
	time.Sleep(80 * time.Millisecond)
	if len(a.dials()) != 0 {
		t.Fatalf("checked a node that is not an ingress: %v", a.dials())
	}
	promoted(t, m)
	before := len(a.dials())
	for range 5 {
		m.RoutesPushed("worker")
		time.Sleep(5 * time.Millisecond)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(a.dials()) == before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := len(a.dials()) - before; got != 1 {
		t.Fatalf("re-checks after a burst of pushes: %d dials, want 1", got)
	}
}

// TestWildcardBlockedByMember: a preview wildcard is offered only when every hostname it
// covers can be switched; a blocked member blocks the group and is named.
func TestWildcardBlockedByMember(t *testing.T) {
	m, st, _ := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "pr1", "web-pr-1.harbor.preview.example.com", true, nil, instanceSpec{"i_pr1", "other", "100.64.0.1:32001"})
	app(t, st, "o1", "pr2", "web-pr-2.harbor.preview.example.com", true, nil, instanceSpec{"i_pr2", "other", "127.0.0.1:32002"})
	promoted(t, m)
	v, _ := m.View(context.Background(), "worker")
	w, ok := backendOf(v, "*.harbor.preview.example.com")
	if ok || w.Backend != core.IngressUnserved || !reflect.DeepEqual(w.Blocking, []string{"web-pr-2.harbor.preview.example.com"}) {
		t.Fatalf("wildcard %+v (switchable=%v)", w, ok)
	}
	if _, ok := backendOf(v, "web-pr-1.harbor.preview.example.com"); !ok {
		t.Fatal("served member not switchable on its own")
	}
	// Once the member is served the group is offered again.
	if err := st.Org("o1").UpdateInstanceAddr(context.Background(), "i_pr2", "ctr-i_pr2", "100.64.0.1:32002"); err != nil {
		t.Fatal(err)
	}
	v, err := m.Recheck(context.Background(), "worker")
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := backendOf(v, "*.harbor.preview.example.com"); !ok || w.Backend != core.IngressServed || len(w.Blocking) != 0 {
		t.Fatalf("wildcard after fix %+v", w)
	}
}

// TestClassifyConnectionFailures: only an HTTP status from the backend means the node reached
// the instance ("unhealthy"). The agent's probe reports a refused or timed-out connection
// behind an HTTP health path as "http get: ...", which must stay "unreachable", or the operator
// is sent to the service's health path instead of the mesh policy.
func TestClassifyConnectionFailures(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	for detail, want := range map[string]string{
		"not healthy within 5s: http get: dial tcp: connect: connection refused":    core.IngressUnreachable,
		"not healthy within 5s: http get: i/o timeout":                              core.IngressUnreachable,
		"not healthy within 5s: tcp connect: connection refused":                    core.IngressUnreachable,
		"tcp connect: connection closed by the backend (is the app listening yet?)": core.IngressUnreachable,
		"not healthy within 5s: http status 503":                                    core.IngressUnhealthy,
		"HTTP status 404":                                                           core.IngressUnhealthy,
		"http status 100.64.0.1":                                                    core.IngressUnreachable,
	} {
		var b core.IngressBackend
		m.classify(core.Node{ID: "worker"}, &b, detail)
		if b.Reason != want {
			t.Errorf("%q: classified %s, want %s", detail, b.Reason, want)
		}
	}
	// Through the agent: a refused connection on an HTTP health path.
	a.health = func(addr string) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Detail: "not healthy within 5s: http get: dial tcp: connect: connection refused"}}}, nil
	}
	promoted(t, m)
	v, err := m.View(context.Background(), "worker")
	if err != nil {
		t.Fatal(err)
	}
	r, ok := backendOf(v, "app.example.com")
	if ok || len(r.Instances) != 1 || r.Instances[0].Reason != core.IngressUnreachable || !strings.Contains(r.Instances[0].Hint, "mesh policy") {
		t.Fatalf("%+v (switchable=%v)", r, ok)
	}
}

// TestRoutesPushedStopsAtShutdown: once Run returned, a re-check armed before the shutdown
// does not fire, and a push confirmed after it arms nothing.
func TestRoutesPushedStopsAtShutdown(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	app(t, st, "o1", "app", "app.example.com", false, nil, instanceSpec{"i_app", "other", "100.64.0.1:32001"})
	promoted(t, m)
	before := len(a.dials())
	m.recheckDelay = 50 * time.Millisecond
	m.RoutesPushed("worker")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.Run(ctx) // returns at once: the shutdown
	m.RoutesPushed("worker")
	time.Sleep(150 * time.Millisecond)
	if got := len(a.dials()) - before; got != 0 {
		t.Fatalf("backend check ran after shutdown: %d dials", got)
	}
}

// TestCheckBudgetExhausted: instances the verification could not get to within its budget are
// reported as not checked (with a re-check hint), not as an agent that did not answer; they
// are not dialled after the budget ran out.
func TestCheckBudgetExhausted(t *testing.T) {
	m, st, a := fixture(t)
	meshNodes(t, st)
	var insts []instanceSpec
	for i := range 6 {
		insts = append(insts, instanceSpec{"i_" + string(rune('a'+i)), "other", "100.64.0.1:3200" + string(rune('0'+i))})
	}
	app(t, st, "o1", "wide", "wide.example.com", false, func(s *core.Service) { s.Replicas = 6 }, insts...)
	m.checkBudget = 40 * time.Millisecond
	a.health = func(string) (*agentpb.CommandResult, error) {
		time.Sleep(100 * time.Millisecond) // the first four (the concurrency bound) take the whole budget
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: true}}}, nil
	}
	promoted(t, m)
	if n := len(a.dials()); n != 4 {
		t.Fatalf("dialled %d instances after the budget ran out, want the 4 that started in time", n)
	}
	v, err := m.View(context.Background(), "worker")
	if err != nil {
		t.Fatal(err)
	}
	r, _ := backendOf(v, "wide.example.com")
	unchecked := 0
	for _, b := range r.Instances {
		if b.OK {
			continue
		}
		if b.Reason != core.IngressAgentUnavailable || !strings.Contains(b.Detail, "ran out of time") || !strings.Contains(b.Hint, "Re-check") {
			t.Fatalf("instance past the budget: %+v", b)
		}
		unchecked++
	}
	if unchecked != 2 || r.Backend != core.IngressPartial {
		t.Fatalf("%d unchecked, state %s: %+v", unchecked, r.Backend, r.Instances)
	}
}

// With deployment regions a service may run on one node only. The records of a new ingress say
// how the node relates to where each service runs, so an operator does not point a hostname to
// an ingress in another region without knowing every request then crosses regions.
func TestRecordsSayWhereTheServiceRuns(t *testing.T) {
	m, st, _ := fixture(t)
	meshNodes(t, st)
	ctx := context.Background()
	if err := st.System().SetNodeRegion(ctx, "worker", "hk"); err != nil {
		t.Fatal(err)
	}
	if err := st.System().SetNodeRegion(ctx, "other", "us"); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "hk2", Name: "hk-2", Worker: true, PublicIP: "203.0.113.30", BackendIP: "100.64.0.3", Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().SetNodeRegion(ctx, "hk2", "hk"); err != nil {
		t.Fatal(err)
	}
	app(t, st, "o1", "here", "here.example.com", false, nil, instanceSpec{"i_here", "worker", "100.64.0.2:32001"})
	app(t, st, "o1", "near", "near.example.com", false, nil, instanceSpec{"i_near", "hk2", "100.64.0.3:32002"})
	app(t, st, "o1", "far", "far.example.com", false, nil, instanceSpec{"i_far", "other", "100.64.0.1:32003"})
	promoted(t, m)
	v, err := m.View(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"here.example.com": "local", "near.example.com": "region", "far.example.com": "remote", "panel.example.com": ""} {
		r, _ := backendOf(v, host)
		if r.Host == "" || r.Placement != want {
			t.Errorf("%s: placement %q, want %q (runs on %v)", host, r.Placement, want, r.RunsOn)
		}
		if r.RunsOn == nil {
			t.Errorf("%s: runs_on is null", host)
		}
	}
	far, _ := backendOf(v, "far.example.com")
	if len(far.RunsOn) != 1 || !strings.Contains(far.RunsOn[0], "(us)") {
		t.Fatalf("far runs on %v", far.RunsOn)
	}
	// Remote is information, not a verdict: the hostname stays switchable when it is served.
	if _, switchable := backendOf(v, "far.example.com"); !switchable {
		t.Fatal("a served hostname of a service in another region was blocked")
	}
}
