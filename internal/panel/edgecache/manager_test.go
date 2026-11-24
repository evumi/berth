package edgecache

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/routing"
)

type fakeEdge struct{}

func (fakeEdge) EdgeInput(_ context.Context, ds []core.Domain) (*routing.EdgeInput, error) {
	out := &routing.EdgeInput{Hosts: map[string]routing.EdgeHost{}}
	for _, d := range ds {
		out.Hosts[d.ID] = routing.EdgeHost{}
	}
	return out, nil
}

type fakeRoutes struct{ n int }

func (f *fakeRoutes) RefreshRoutes(context.Context) error { f.n++; return nil }

type fakeAgents map[string]agentsrv.EdgeCacheStatus

func (f fakeAgents) EdgeCacheStatus(id string) (agentsrv.EdgeCacheStatus, bool) {
	s, ok := f[id]
	return s, ok
}

func TestManager(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	check(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
	check(db.System().CreateOrg(ctx, &core.Org{ID: "other"}, "user", nil))
	os := db.Org("org")
	project := &core.Project{ID: "project", Slug: "app"}
	env, e := os.CreateProject(ctx, project)
	check(e)
	svc := &core.Service{ID: "svc", ProjectID: project.ID, Slug: "web"}
	check(os.CreateService(ctx, svc))
	d := core.Domain{ID: "dom", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "Shop.Example.com"}
	check(os.CreateDomain(ctx, &d))
	check(db.System().UpsertNode(ctx, &core.Node{ID: "n1", Name: "ingress-1", Ingress: true}))
	check(db.System().UpsertNode(ctx, &core.Node{ID: "n2", Name: "worker", Worker: true}))
	now := time.Unix(1_800_000_000, 0)
	routes := &fakeRoutes{}
	m := New(Config{Store: db, Routes: routes, Edge: fakeEdge{}, Now: func() time.Time { return now },
		Agents: fakeAgents{"n1": {Enabled: true, Hits: 3, Misses: 1}, "n2": {Enabled: true}}})

	// Defaults, then a saved setting; both reach the edge table.
	in, err := m.EdgeInput(ctx, []core.Domain{d})
	check(err)
	if in.Cache == nil || !in.Cache.Enabled || in.Cache.MemoryMB != 256 || in.Hosts["dom"].CacheOff {
		t.Fatalf("defaults: %+v %+v", in.Cache, in.Hosts["dom"])
	}
	if err := m.Put(ctx, core.EdgeCachePlatform{Enabled: true, MemoryMB: 8}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("validation: %v", err)
	}
	check(m.Put(ctx, core.EdgeCachePlatform{Enabled: false, MemoryMB: 64, DiskMB: 0, MaxObjectMB: 2}))
	in, err = m.EdgeInput(ctx, []core.Domain{d})
	check(err)
	if in.Cache.Enabled || in.Cache.MemoryMB != 64 || routes.n != 1 {
		t.Fatalf("saved: %+v refreshes=%d", in.Cache, routes.n)
	}
	v, err := m.View(ctx)
	check(err)
	if v.Settings.MemoryMB != 64 || len(v.Nodes) != 1 || v.Nodes[0].Node != "n1" || v.Nodes[0].Name != "ingress-1" || v.Nodes[0].Hits != 3 {
		t.Fatalf("view %+v", v)
	}

	// The service switch is org-scoped and pushed.
	if _, err := m.Service(ctx, "other", svc.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org read: %v", err)
	}
	if err := m.PutService(ctx, "other", svc.ID, core.ServiceEdgeCache{Off: true}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org write: %v", err)
	}
	check(m.PutService(ctx, "org", svc.ID, core.ServiceEdgeCache{Off: true}))
	sv, err := m.Service(ctx, "org", svc.ID)
	check(err)
	if !sv.Settings.Off || sv.PlatformEnabled || routes.n != 2 {
		t.Fatalf("service view %+v refreshes=%d", sv, routes.n)
	}
	in, _ = m.EdgeInput(ctx, []core.Domain{d})
	if !in.Hosts["dom"].CacheOff {
		t.Fatal("cache_off not in the table")
	}

	// Purges: per hostname (lowercased), org-scoped, prefix validated, repeated for a while.
	if _, err := m.Purge(ctx, "other", svc.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org purge: %v", err)
	}
	for _, bad := range []string{"img/", "/a?b", "/a#b", "/\x01"} {
		if _, err := m.Purge(ctx, "org", svc.ID, bad); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("prefix %q: %v", bad, err)
		}
	}
	n, err := m.Purge(ctx, "org", svc.ID, "/img/")
	check(err)
	if n != 1 || routes.n != 3 {
		t.Fatalf("purge hosts=%d refreshes=%d", n, routes.n)
	}
	in, _ = m.EdgeInput(ctx, []core.Domain{d})
	if len(in.Purges) != 1 || in.Purges[0].Host != "shop.example.com" || in.Purges[0].Prefix != "/img/" || in.Purges[0].ID == "" {
		t.Fatalf("purges %+v", in.Purges)
	}
	first := in.Purges[0].ID
	now = now.Add(time.Minute)
	if _, err := m.Purge(ctx, "org", svc.ID, "/css/"); err != nil {
		t.Fatal(err)
	}
	in, _ = m.EdgeInput(ctx, []core.Domain{d})
	if len(in.Purges) != 2 || in.Purges[0].ID != first || in.Purges[1].ID == first {
		t.Fatalf("purges accumulate with distinct ids: %+v", in.Purges)
	}
	now = now.Add(purgeWindow)
	in, _ = m.EdgeInput(ctx, []core.Domain{d})
	if len(in.Purges) != 1 || in.Purges[0].ID == first {
		t.Fatalf("the old purge leaves the window: %+v", in.Purges)
	}
	// A purge of the whole host supersedes the older ones it covers: a node that missed them
	// runs the newer, wider one. The list a tenant can grow inside the window is bounded.
	if _, err := m.Purge(ctx, "org", svc.ID, ""); err != nil {
		t.Fatal(err)
	}
	in, _ = m.EdgeInput(ctx, []core.Domain{d})
	if len(in.Purges) != 1 || in.Purges[0].Prefix != "" {
		t.Fatalf("a host purge supersedes the prefix purge: %+v", in.Purges)
	}
	if _, err := m.Purge(ctx, "org", svc.ID, "/img/"); err != nil {
		t.Fatal(err)
	}
	if in, _ = m.EdgeInput(ctx, []core.Domain{d}); len(in.Purges) != 2 {
		t.Fatalf("a later prefix purge is not covered by the older host purge: %+v", in.Purges)
	}
	for i := range maxPurges + 10 {
		if _, err := m.Purge(ctx, "org", svc.ID, "/p"+strconv.Itoa(i)+"/"); err != nil {
			t.Fatal(err)
		}
	}
	in, _ = m.EdgeInput(ctx, []core.Domain{d})
	if len(in.Purges) != maxPurges || in.Purges[len(in.Purges)-1].Prefix != "/p"+strconv.Itoa(maxPurges+9)+"/" {
		t.Fatalf("bounded, newest kept: %d %+v", len(in.Purges), in.Purges[len(in.Purges)-1])
	}
	// A service without hostnames purges nothing and pushes nothing.
	svc2 := &core.Service{ID: "svc2", ProjectID: project.ID, Slug: "api"}
	check(os.CreateService(ctx, svc2))
	before := routes.n
	if n, err := m.Purge(ctx, "org", svc2.ID, ""); err != nil || n != 0 || routes.n != before {
		t.Fatalf("empty purge: %d %v", n, err)
	}
}

// A public bucket's download domains are purged by hostname, which the caller resolved; the
// purges ride the same edge table as a service's.
func TestPurgeHostsForStorageHosts(t *testing.T) {
	ctx := context.Background()
	routes := &fakeRoutes{}
	now := time.Unix(1_800_000_000, 0)
	m := New(Config{Store: memstore.New(), Routes: routes, Edge: fakeEdge{}, Now: func() time.Time { return now }})
	for _, bad := range []string{"img/", "/a?b", "/a#b", "/a\x00", "/" + string(make([]byte, 600))} {
		if _, err := m.PurgeHosts(ctx, []string{"cdn.example.org"}, bad); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("prefix %q: %v", bad, err)
		}
	}
	if routes.n != 0 {
		t.Fatal("an invalid purge pushed routes")
	}
	if n, err := m.PurgeHosts(ctx, nil, "/"); err != nil || n != 0 || routes.n != 0 {
		t.Fatalf("no hosts: %d %v pushes=%d", n, err, routes.n)
	}
	n, err := m.PurgeHosts(ctx, []string{"CDN.Example.org", "assets.example.org"}, "/img/")
	if err != nil || n != 2 || routes.n != 1 {
		t.Fatalf("purge %d %v pushes=%d", n, err, routes.n)
	}
	in, err := m.EdgeInput(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Purges) != 2 || in.Purges[0].Host != "cdn.example.org" || in.Purges[1].Host != "assets.example.org" || in.Purges[0].Prefix != "/img/" || in.Purges[0].ID == in.Purges[1].ID {
		t.Fatalf("purges %+v", in.Purges)
	}
	// A whole-host purge supersedes the host's prefix purges, as for services.
	if _, err = m.PurgeHosts(ctx, []string{"cdn.example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	in, _ = m.EdgeInput(ctx, nil)
	if len(in.Purges) != 2 || in.Purges[0].Host != "assets.example.org" || in.Purges[1].Host != "cdn.example.org" || in.Purges[1].Prefix != "" {
		t.Fatalf("after a host purge: %+v", in.Purges)
	}
}
