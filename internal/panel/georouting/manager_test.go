package georouting

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/routing"
	"sync"
	"testing"
	"time"
)

type fakeAgents struct {
	mu           sync.Mutex
	states       map[string]core.GeoStatus
	offline, old map[string]bool
	oldCity      map[string]bool // agents without SetGeoIP.city
	commands     []*agentpb.SetGeoIP
	// fail makes Send report a command failure for that node (with failErr, when set, as the
	// agent's own CommandResult.Error); sendCalls counts attempts actually made per node.
	fail      map[string]bool
	failErr   string
	sendCalls map[string]int
	// hook, when set, runs synchronously inside Send before it returns (G4: lets a test block
	// one Send to prove sync() now runs them concurrently instead of serially).
	hook func(node string)
}

func (f *fakeAgents) Connected(n string) bool { return !f.offline[n] }
func (f *fakeAgents) Capabilities(n string) agentsrv.Capabilities {
	return agentsrv.Capabilities{GeoRouting: !f.old[n], GeoCity: !f.oldCity[n]}
}
func (f *fakeAgents) GeoStatus(n string) ([]byte, bool) {
	s, ok := f.states[n]
	b, _ := json.Marshal(s)
	return b, ok
}
func (f *fakeAgents) Send(_ context.Context, n string, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if f.hook != nil {
		f.hook(n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, p.GetGeoIp())
	if f.sendCalls == nil {
		f.sendCalls = map[string]int{}
	}
	f.sendCalls[n]++
	if f.fail[n] {
		return &agentpb.CommandResult{Ok: false, Error: f.failErr}, nil
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

type fakeIPs struct{}

func (fakeIPs) ClientIP(context.Context) (core.WAFClientIP, error) {
	return core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{"173.245.48.0/20"}}, nil
}
func (fakeIPs) RefreshClientIP(context.Context) {}

type fakeEdge struct{}

func (fakeEdge) EdgeInput(context.Context, []core.Domain) (*routing.EdgeInput, error) {
	return &routing.EdgeInput{Hosts: map[string]routing.EdgeHost{}}, nil
}

type routesFunc func(context.Context) error

func (f routesFunc) RefreshRoutes(ctx context.Context) error { return f(ctx) }

func TestServicePolicySavedDuringRefreshIsAppliedNext(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.System().UpsertNode(ctx, &core.Node{ID: "ingress", Name: "ingress", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}))
	check(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
	os := db.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	check(err)
	check(os.CreateService(ctx, &core.Service{ID: "svc", ProjectID: "project", Public: true, Port: 3000}))
	domains := []core.Domain{{ID: "domain", OrgID: "org", ServiceID: "svc", EnvironmentID: env.ID}}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}, offline: map[string]bool{}, old: map[string]bool{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}})
	check(m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: "ingress"}))
	saved, err := m.Settings(ctx)
	check(err)
	agents.states["ingress"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: saved.Revision}
	var rendered []bool
	m.c.Routes = routesFunc(func(ctx context.Context) error {
		input, err := m.EdgeInput(ctx, domains)
		if err != nil {
			return err
		}
		rendered = append(rendered, input.Hosts["domain"].Geo != nil)
		if len(rendered) == 1 {
			// Reproduce a successful service settings PUT after the old route was rendered.
			if err := os.PutServiceGeoRouting(ctx, "svc", core.ServiceGeoRouting{Production: true}); err != nil {
				return err
			}
			m.Kick()
		}
		return nil
	})
	m.sync(ctx)
	v, err := m.View(ctx)
	check(err)
	if v.State == "active" {
		t.Fatal("older route acknowledged the newer service policy")
	}
	m.sync(ctx)
	m.sync(ctx)
	if len(rendered) != 2 || rendered[0] || !rendered[1] {
		t.Fatalf("expected old then updated route: %v", rendered)
	}
	v, err = m.View(ctx)
	check(err)
	if v.State != "active" {
		t.Fatalf("updated policy not acknowledged: %s", v.State)
	}
}
func TestPrepareActivateAndOfflineFallback(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	for _, id := range []string{"a", "b"} {
		check(db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, Ingress: true, EdgeProxy: true, Status: core.NodeOnline}))
	}
	check(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
	os := db.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	check(err)
	svc := &core.Service{ID: "svc", ProjectID: "project", Public: true, Port: 3000}
	check(os.CreateService(ctx, svc))
	check(os.PutServiceGeoRouting(ctx, svc.ID, core.ServiceGeoRouting{Production: true}))
	ds := []core.Domain{{ID: "domain", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID}}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}, offline: map[string]bool{}, old: map[string]bool{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, IsControl: func(n core.Node) bool { return n.ID == "a" }})
	failRoutes := false
	m.c.Routes = routesFunc(func(ctx context.Context) error {
		_, err := m.EdgeInput(ctx, ds)
		if err != nil {
			return err
		}
		if failRoutes {
			return errors.New("not acknowledged")
		}
		return nil
	})
	check(m.Put(ctx, core.GeoPlatform{Enabled: true, Rules: []core.GeoRule{{Country: "US", Regions: []string{"us"}}}}))
	m.sync(ctx)
	v, err := m.View(ctx)
	check(err)
	if v.State != "preparing" || len(agents.commands) != 2 {
		t.Fatalf("%+v %d", v, len(agents.commands))
	}
	input, err := m.EdgeInput(ctx, ds)
	check(err)
	if input.Hosts["domain"].Geo != nil {
		t.Fatal("activated before download")
	}
	saved, err := m.Settings(ctx)
	check(err)
	for _, id := range []string{"a", "b"} {
		agents.states[id] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: saved.Revision}
	}
	failRoutes = true
	m.sync(ctx)
	v, err = m.View(ctx)
	check(err)
	if v.State == "active" {
		t.Fatal("claimed active before route acknowledgement")
	}
	failRoutes = false
	m.routeFailedAt = time.Now().Add(-routeRetryEvery) // the retry waits out its interval
	m.sync(ctx)
	v, err = m.View(ctx)
	check(err)
	if v.State != "active" {
		t.Fatal(v)
	}
	input, err = m.EdgeInput(ctx, ds)
	check(err)
	if g := input.Hosts["domain"].Geo; g == nil || g.DefaultNode != "a" || len(g.ClientIP.TrustedCIDRs) == 0 {
		t.Fatal("missing geo or independent client IP policy", g)
	}
	agents.offline["b"] = true
	input, err = m.EdgeInput(ctx, ds)
	check(err)
	if input.Hosts["domain"].Geo != nil {
		t.Fatal("offline target was ready")
	}
	agents.offline["b"] = false
	agents.old["b"] = true
	v, err = m.View(ctx)
	check(err)
	if v.State != "failed" {
		t.Fatal("old agent not reported", v)
	}
	agents.old["b"] = false
	check(m.Put(ctx, core.GeoPlatform{}))
	m.sync(ctx)
	if agents.commands[len(agents.commands)-1].Enabled {
		t.Fatal("did not disable data")
	}
	input, err = m.EdgeInput(ctx, ds)
	check(err)
	if input.Hosts["domain"].Geo != nil {
		t.Fatal("disabled kept routes")
	}
}

func TestReenableRequiresCurrentRevision(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "n", Ingress: true, EdgeProxy: true}); err != nil {
		t.Fatal(err)
	}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, Routes: routesFunc(func(context.Context) error { return nil })})
	p := core.GeoPlatform{Enabled: true, DefaultNode: "n"}
	if err := m.Put(ctx, p); err != nil {
		t.Fatal(err)
	}
	first, _ := m.Settings(ctx)
	agents.states["n"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: first.Revision}
	m.sync(ctx)
	p.Enabled = false
	if err := m.Put(ctx, p); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	p.Enabled = true
	if err := m.Put(ctx, p); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.State == "active" {
		t.Fatal("previous activation's readiness was reused")
	}
	if v.Settings.Revision == first.Revision {
		t.Fatal("activation generation did not change")
	}
}

// G2: a rules-only (or default-node-only) edit must not mint a new activation generation. It
// must not drop an already-ready node's readiness, or push plain routing fleet-wide, even
// though the node's heartbeat still reports the unchanged pre-edit revision. A real enable/
// disable flip is a genuine admin change and still pays that cost.
func TestRulesOnlyEditKeepsReadyAndRevision(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.System().UpsertNode(ctx, &core.Node{ID: "ingress", Name: "ingress", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}))
	check(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
	os := db.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	check(err)
	check(os.CreateService(ctx, &core.Service{ID: "svc", ProjectID: "project", Public: true, Port: 3000}))
	check(os.PutServiceGeoRouting(ctx, "svc", core.ServiceGeoRouting{Production: true}))
	domains := []core.Domain{{ID: "domain", OrgID: "org", ServiceID: "svc", EnvironmentID: env.ID}}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, IsControl: func(n core.Node) bool { return true }})
	var geoSeen []bool
	m.c.Routes = routesFunc(func(ctx context.Context) error {
		input, err := m.EdgeInput(ctx, domains)
		if err != nil {
			return err
		}
		geoSeen = append(geoSeen, input.Hosts["domain"].Geo != nil)
		return nil
	})
	check(m.Put(ctx, core.GeoPlatform{Enabled: true}))
	first, err := m.Settings(ctx)
	check(err)
	agents.states["ingress"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: first.Revision}
	m.sync(ctx)
	if len(geoSeen) == 0 || !geoSeen[len(geoSeen)-1] {
		t.Fatalf("did not activate before the edit: %v", geoSeen)
	}
	check(m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: first.DefaultNode, Rules: []core.GeoRule{{Country: "US", Regions: []string{"us"}}}}))
	second, err := m.Settings(ctx)
	check(err)
	if second.Revision != first.Revision {
		t.Fatal("rules-only edit minted a new activation generation")
	}
	m.sync(ctx)
	if !geoSeen[len(geoSeen)-1] {
		t.Fatal("rules-only edit pushed plain routing fleet-wide")
	}
	check(m.Put(ctx, core.GeoPlatform{Enabled: false}))
	third, err := m.Settings(ctx)
	check(err)
	if third.Revision == second.Revision {
		t.Fatal("an enable/disable flip must mint a new revision")
	}
}

// G1: a broken download (404, checksum drift, blocked egress) must not be retried every time
// an unrelated Kick (e.g. a different service toggling its geo opt-in) wakes sync().
func TestKickDoesNotResetNodeBackoff(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "n", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	failErr := "GeoIP download checksum mismatch; retry installation"
	agents := &fakeAgents{states: map[string]core.GeoStatus{}, fail: map[string]bool{"n": true}, failErr: failErr}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, Routes: routesFunc(func(context.Context) error { return nil }), IsControl: func(n core.Node) bool { return true }})
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if agents.sendCalls["n"] != 1 {
		t.Fatalf("expected one attempt, got %d", agents.sendCalls["n"])
	}
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Nodes) != 1 || v.Nodes[0].State != "failed" || v.Nodes[0].Error != failErr {
		// G3: the panel keeps the agent's own CommandResult.Error instead of a fixed string.
		t.Fatalf("expected the agent's own error surfaced, got %+v", v.Nodes[0])
	}
	m.Kick()
	m.sync(ctx)
	if agents.sendCalls["n"] != 1 {
		t.Fatalf("Kick reset the node's backoff and triggered a resend: %d calls", agents.sendCalls["n"])
	}
	// An actual admin change (a real enable/disable flip, which mints a new revision) is not
	// a retry of the same desired state and must go out right away.
	if err := m.Put(ctx, core.GeoPlatform{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if agents.sendCalls["n"] != 2 {
		t.Fatalf("an actual settings change was throttled: %d calls", agents.sendCalls["n"])
	}
}

// G4: an admin save must not queue behind a sync() that is blocked inside Send.
func TestPutDoesNotBlockBehindSlowSync(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "n", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	agents := &fakeAgents{states: map[string]core.GeoStatus{}}
	var once sync.Once
	agents.hook = func(string) {
		once.Do(func() { close(entered) })
		<-release
	}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, Routes: routesFunc(func(context.Context) error { return nil }), IsControl: func(n core.Node) bool { return true }})
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	go m.sync(ctx)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("sync never reached Send")
	}
	defer close(release)
	done := make(chan error, 1)
	go func() { done <- m.Put(ctx, core.GeoPlatform{Enabled: false}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Put blocked behind a slow Send")
	}
}

// G7: a stored default_node that no longer names any node (an older setting saved before
// store.DeleteNode started clearing it, or a store that predates that cleanup) must be
// surfaced as a view error instead of snapshot() silently treating it as if nothing were
// selected.
func TestSnapshotSurfacesMissingDefaultNode(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "n", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(core.GeoPlatform{Enabled: true, DefaultNode: "deleted-node", Revision: "r1", Rules: []core.GeoRule{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.System().PutSystemSetting(ctx, "geo_routing", raw); err != nil {
		t.Fatal(err)
	}
	m := New(Config{Store: db, Edge: fakeEdge{}, IPs: fakeIPs{}})
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Error == "" {
		t.Fatal("a default_node naming no existing node was not surfaced")
	}
}

// G9: an ingress node with Edge turned off must never be sent SetGeoIP. Nothing on it will
// ever query the database (Edge is what does the local country lookup), so it has no reason
// to download one.
func TestSyncSkipsNodesWithEdgeOff(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "edge-on", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "edge-off", Ingress: true, EdgeProxy: false, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, Routes: routesFunc(func(context.Context) error { return nil }), IsControl: func(n core.Node) bool { return n.ID == "edge-on" }})
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if agents.sendCalls["edge-on"] == 0 {
		t.Fatal("the node with Edge on was never sent SetGeoIP")
	}
	if agents.sendCalls["edge-off"] != 0 {
		t.Fatalf("a node with Edge off was sent SetGeoIP %d times", agents.sendCalls["edge-off"])
	}
}

// Issue #104: whether the default node was picked by the platform (the control node) or by
// an admin is stored, so the edge prefers its local replica only over an automatic pick.
func TestPutRecordsDefaultNodeProvenance(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	for _, id := range []string{"control", "eu"} {
		if err := db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
			t.Fatal(err)
		}
	}
	m := New(Config{Store: db, Agents: &fakeAgents{states: map[string]core.GeoStatus{}}, Edge: fakeEdge{}, IPs: fakeIPs{}, IsControl: func(n core.Node) bool { return n.ID == "control" }})
	for _, tt := range []struct {
		name     string
		send     core.GeoPlatform
		wantNode string
		wantAuto bool
	}{
		{"empty picks the control node automatically", core.GeoPlatform{Enabled: true}, "control", true},
		{"choosing the auto-picked control node pins it explicitly", core.GeoPlatform{Enabled: true, DefaultNode: "control"}, "control", false},
		{"empty again is automatic again", core.GeoPlatform{Enabled: true}, "control", true},
		{"a client cannot claim auto for a node", core.GeoPlatform{Enabled: true, DefaultNode: "eu", DefaultNodeAuto: true}, "eu", false},
		{"an explicit node stays explicit", core.GeoPlatform{Enabled: true, DefaultNode: "eu"}, "eu", false},
	} {
		if err := m.Put(ctx, tt.send); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		got, err := m.Settings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.DefaultNode != tt.wantNode || got.DefaultNodeAuto != tt.wantAuto {
			t.Fatalf("%s: got %q auto=%v", tt.name, got.DefaultNode, got.DefaultNodeAuto)
		}
	}
}

// The edge profile carries the provenance.
func TestEdgeProfileCarriesDefaultNodeAuto(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "control", Name: "control", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil); err != nil {
		t.Fatal(err)
	}
	os := db.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc", ProjectID: "project", Public: true, Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := os.PutServiceGeoRouting(ctx, "svc", core.ServiceGeoRouting{Production: true}); err != nil {
		t.Fatal(err)
	}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}, Routes: routesFunc(func(context.Context) error { return nil }), IsControl: func(n core.Node) bool { return true }})
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	p, _ := m.Settings(ctx)
	agents.states["control"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: p.Revision}
	m.sync(ctx)
	in, err := m.EdgeInput(ctx, []core.Domain{{ID: "domain", OrgID: "org", ServiceID: "svc", EnvironmentID: env.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if g := in.Hosts["domain"].Geo; g == nil || !g.DefaultNodeAuto || g.DefaultNode != "control" {
		t.Fatalf("%+v", g)
	}
}
