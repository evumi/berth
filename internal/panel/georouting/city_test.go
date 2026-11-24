package georouting

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func cityManager(t *testing.T) (*Manager, *fakeAgents) {
	t.Helper()
	db := memstore.New()
	if err := db.System().UpsertNode(context.Background(), &core.Node{ID: "ingress", Name: "ingress", Ingress: true, EdgeProxy: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	agents := &fakeAgents{states: map[string]core.GeoStatus{}, offline: map[string]bool{}, old: map[string]bool{}, oldCity: map[string]bool{}}
	return New(Config{Store: db, Agents: agents, Edge: fakeEdge{}, IPs: fakeIPs{}}), agents
}

func lastCommand(t *testing.T, a *fakeAgents) (enabled, city bool) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.commands) == 0 {
		t.Fatal("no SetGeoIP was sent")
	}
	c := a.commands[len(a.commands)-1]
	return c.Enabled, c.City
}

func commandCount(a *fakeAgents) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.commands)
}

// City headers are off by default: a node is never asked for City Lite.
func TestCityOffByDefault(t *testing.T) {
	ctx := context.Background()
	m, agents := cityManager(t)
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: "ingress"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := m.Settings(ctx); p.City {
		t.Fatal("city on by default")
	}
	m.sync(ctx)
	if enabled, city := lastCommand(t, agents); !enabled || city {
		t.Fatalf("SetGeoIP enabled=%v city=%v", enabled, city)
	}
	// Nothing at all asked of a node while both are off.
	m2, agents2 := cityManager(t)
	if err := m2.Put(ctx, core.GeoPlatform{}); err != nil {
		t.Fatal(err)
	}
	agents2.states["ingress"] = core.GeoStatus{State: "disabled"}
	m2.sync(ctx)
	if n := commandCount(agents2); n != 0 {
		t.Fatalf("%d commands with geo and city off", n)
	}
}

// City on, geographic routing off: nodes load City Lite alone for the headers (no country
// database), routing stays off.
func TestCityWithoutGeoRouting(t *testing.T) {
	ctx := context.Background()
	m, agents := cityManager(t)
	if err := m.Put(ctx, core.GeoPlatform{City: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	// enabled is the country database alone: city does not turn it on, so the country header
	// stays as absent as it is with both settings off.
	if enabled, city := lastCommand(t, agents); enabled || !city {
		t.Fatalf("SetGeoIP enabled=%v city=%v", enabled, city)
	}
	saved, _ := m.Settings(ctx)
	agents.states["ingress"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: saved.Revision, City: true, Database: "dbip-city-lite-2026-12", Bytes: 130 << 20}
	before := commandCount(agents)
	m.sync(ctx)
	if commandCount(agents) != before {
		t.Fatal("a node serving City Lite was asked again")
	}
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "disabled" || !v.Settings.City || v.Settings.Enabled {
		t.Fatalf("routing state %q settings %+v", v.State, v.Settings)
	}
	if len(v.Nodes) != 1 || v.Nodes[0].Database != "dbip-city-lite-2026-12" || !v.Nodes[0].City {
		t.Fatalf("node status %+v", v.Nodes)
	}
	// Turning it off asks the node to unload.
	if err := m.Put(ctx, core.GeoPlatform{}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if enabled, city := lastCommand(t, agents); enabled || city {
		t.Fatalf("SetGeoIP enabled=%v city=%v after turning both off", enabled, city)
	}
}

// Flipping city while routing is on changes neither the revision nor the routing state, and the
// node is told to switch database.
func TestCityToggleKeepsRouting(t *testing.T) {
	ctx := context.Background()
	m, agents := cityManager(t)
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: "ingress"}); err != nil {
		t.Fatal(err)
	}
	first, _ := m.Settings(ctx)
	agents.states["ingress"] = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: first.Revision, Database: "dbip-country-lite-2026-12"}
	m.sync(ctx)
	before := commandCount(agents)
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: "ingress", City: true}); err != nil {
		t.Fatal(err)
	}
	second, _ := m.Settings(ctx)
	if second.Revision != first.Revision {
		t.Fatal("flipping city minted a new revision (the fleet would drop to plain routing)")
	}
	v, _ := m.View(ctx)
	if v.State == "preparing" {
		t.Fatalf("state %q", v.State)
	}
	m.sync(ctx)
	if commandCount(agents) != before+1 {
		t.Fatalf("commands %d, want %d", commandCount(agents), before+1)
	}
	if enabled, city := lastCommand(t, agents); !enabled || !city {
		t.Fatalf("SetGeoIP enabled=%v city=%v", enabled, city)
	}
}

// An agent that predates SetGeoIP.city is only asked for what it understands.
func TestCityNotSentToOldAgents(t *testing.T) {
	ctx := context.Background()
	m, agents := cityManager(t)
	agents.oldCity["ingress"] = true
	if err := m.Put(ctx, core.GeoPlatform{Enabled: true, DefaultNode: "ingress", City: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if enabled, city := lastCommand(t, agents); !enabled || city {
		t.Fatalf("SetGeoIP enabled=%v city=%v", enabled, city)
	}
	// City alone asks an old agent for nothing.
	m2, agents2 := cityManager(t)
	agents2.oldCity["ingress"] = true
	if err := m2.Put(ctx, core.GeoPlatform{City: true}); err != nil {
		t.Fatal(err)
	}
	agents2.states["ingress"] = core.GeoStatus{State: "disabled"}
	m2.sync(ctx)
	if n := commandCount(agents2); n != 0 {
		t.Fatalf("%d commands to an agent that cannot serve city", n)
	}
}
