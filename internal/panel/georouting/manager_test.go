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
	"testing"
)

type fakeAgents struct {
	states       map[string]core.GeoStatus
	offline, old map[string]bool
	commands     []*agentpb.SetGeoIP
}

func (f *fakeAgents) Connected(n string) bool { return !f.offline[n] }
func (f *fakeAgents) Capabilities(n string) agentsrv.Capabilities {
	return agentsrv.Capabilities{GeoRouting: !f.old[n]}
}
func (f *fakeAgents) GeoStatus(n string) ([]byte, bool) {
	s, ok := f.states[n]
	b, _ := json.Marshal(s)
	return b, ok
}
func (f *fakeAgents) Send(_ context.Context, _ string, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.commands = append(f.commands, p.GetGeoIp())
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
