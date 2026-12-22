package georouting

import (
	"context"
	"fmt"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// goneStore reports one environment and one service's geo policy as deleted, as a store does
// for an entity removed between two reads of the same render.
type goneStore struct {
	store.Store
	env, svc string
}

func (g goneStore) Org(id string) store.OrgStore {
	return goneOrg{g.Store.Org(id), g.env, g.svc}
}

type goneOrg struct {
	store.OrgStore
	env, svc string
}

func (o goneOrg) Environment(ctx context.Context, id string) (*core.Environment, error) {
	if id == o.env {
		return nil, fmt.Errorf("environment %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.Environment(ctx, id)
}

func (o goneOrg) ServiceGeoRouting(ctx context.Context, id string) (*core.ServiceGeoRouting, error) {
	if id == o.svc {
		return nil, fmt.Errorf("service %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.ServiceGeoRouting(ctx, id)
}

// readyGeo returns a manager whose single ingress node is ready, so EdgeInput attaches profiles.
func readyGeo(t *testing.T, db store.Store, rules []core.GeoRule) *Manager {
	t.Helper()
	ctx := context.Background()
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "ingress", Name: "ingress", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}, offline: map[string]bool{}, old: map[string]bool{}}
	m := New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}})
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: "ingress", Rules: rules}); err != nil {
		t.Fatal(err)
	}
	saved, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	agents.states["ingress"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: saved.Revision}
	return m
}

func geoService(t *testing.T, db store.Store, org, project, id string) {
	t.Helper()
	ctx := context.Background()
	if err := db.Org(org).CreateService(ctx, &core.Service{ID: id, ProjectID: project, Public: true, Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := db.Org(org).PutServiceGeoRouting(ctx, id, core.ServiceGeoRouting{Production: true}); err != nil {
		t.Fatal(err)
	}
}

// A service or environment deleted while a render is under way must cost only its own domain:
// the render serves every organization, so an error here fails another tenant's deployment.
func TestEdgeInputSkipsDomainsOfDeletedEntities(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	if err := mem.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil); err != nil {
		t.Fatal(err)
	}
	env, err := mem.Org("org").CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"svc_ok", "svc_gone", "svc_envgone"} {
		geoService(t, mem, "org", "project", id)
	}
	ds := []core.Domain{
		{ID: "dom_ok", OrgID: "org", ServiceID: "svc_ok", EnvironmentID: env.ID},
		{ID: "dom_svc_gone", OrgID: "org", ServiceID: "svc_gone", EnvironmentID: env.ID},
		{ID: "dom_env_gone", OrgID: "org", ServiceID: "svc_envgone", EnvironmentID: "env_gone"},
	}
	db := goneStore{Store: mem, env: "env_gone", svc: "svc_gone"}
	m := readyGeo(t, db, []core.GeoRule{{Country: "US", Regions: []string{"us"}}})
	input, err := m.EdgeInput(ctx, ds)
	if err != nil {
		t.Fatalf("a deleted entity failed the whole render: %v", err)
	}
	if input.Hosts["dom_ok"].Geo == nil {
		t.Fatal("the healthy domain lost geo routing")
	}
	for _, id := range []string{"dom_svc_gone", "dom_env_gone"} {
		if input.Hosts[id].Geo != nil {
			t.Fatalf("%s got geo routing", id)
		}
	}
}
