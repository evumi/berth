package databases

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// otherProject is a second project of f's org with one application.
func (f *fixture) otherProject(t *testing.T) (*core.Environment, *core.Environment, *core.Service) {
	t.Helper()
	ctx := context.Background()
	p := &core.Project{ID: ids.New(ids.Project), Slug: "other"}
	prod, err := f.os.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	pr := &core.Environment{ID: ids.New(ids.Environment), ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, Status: core.EnvActive}
	if err := f.os.CreateEnvironment(ctx, pr); err != nil {
		t.Fatal(err)
	}
	app := &core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Slug: "api", Name: "api", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := f.os.CreateService(ctx, app); err != nil {
		t.Fatal(err)
	}
	return prod, pr, app
}

func TestOrgSharedLink(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"postgres", "redis"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			iso := &fakeIsolator{}
			p := &pushes{}
			f.m.Isolator, f.m.Push = iso, p
			db := f.newDB(t, kind, f.app.ID)
			if kind == "postgres" {
				db.Source.DatabasePoolMode = "session"
				if err := f.os.UpdateService(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			bProd, bPreview, api := f.otherProject(t)

			if err := f.m.Link(ctx, f.org, db.ID, api.ID, ""); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("linked an unshared database from another project: %v", err)
			}
			sh, err := f.m.Share(ctx, f.org, db.ID, "usr_owner")
			if err != nil || sh.GatewayPort != store.PreviewGatewayPortFirst {
				t.Fatalf("share %+v %v", sh, err)
			}
			p.take()
			if err := f.m.Link(ctx, f.org, db.ID, api.ID, "usr_member"); err != nil {
				t.Fatal(err)
			}
			if got := p.take(); !slices.Contains(got, bProd.ID) || slices.Contains(got, bPreview.ID) {
				t.Fatalf("pushed %v", got)
			}
			admin := vars(t, f.os, f.prod.ID, db.ID)
			url := vars(t, f.os, bProd.ID, api.ID)[strings.ToUpper(kind)+"_URL"]
			if !strings.Contains(url, GatewayHost(db.ID, f.prod.ID)+":7310") {
				t.Fatalf("consumer url %q", url)
			}
			if len(vars(t, f.os, bPreview.ID, api.ID)) != 0 {
				t.Fatal("a preview of the consumer got the shared database")
			}
			switch kind {
			case "postgres":
				if len(iso.requiredModes) != 1 || iso.requiredModes[0] != "" {
					t.Fatalf("ordinary orgshare link required modes = %v", iso.requiredModes)
				}
				if len(iso.provisioned) != 1 || !strings.HasPrefix(iso.provisioned[0], f.prod.ID+"/t_shared_") {
					t.Fatalf("provisioned %v", iso.provisioned)
				}
				if strings.Contains(url, admin["POSTGRES_PASSWORD"]) {
					t.Fatal("the consumer got the instance's admin password")
				}
			case "redis":
				if !strings.HasSuffix(url, "/1") {
					t.Fatalf("redis index %q", url)
				}
			}
			// Linking again changes nothing.
			if err := f.m.Link(ctx, f.org, db.ID, api.ID, ""); err != nil || len(iso.provisioned) > 1 {
				t.Fatalf("relink %v %v", err, iso.provisioned)
			}

			healthy(t, f.os, db, f.prod.ID, "nod_a", "10.0.0.5:5432", 0)
			es, err := f.m.EnvDatabases(ctx, f.org, bProd.ProjectID, bProd.ID)
			if err != nil || len(es) != 1 {
				t.Fatalf("consumer gateway %v %v", es, err)
			}
			if e := es[0]; e.GetServiceId() != db.ID || e.GetPort() != 7310 || e.GetResourceEnvironmentId() != f.prod.ID || len(e.GetBackends()) != 1 {
				t.Fatalf("entry %+v", e)
			}
			for _, env := range []*core.Environment{bPreview, f.prod} {
				if es, err := f.m.EnvDatabases(ctx, f.org, env.ProjectID, env.ID); err != nil || len(es) != 0 {
					t.Fatalf("%s got gateway entries %v %v", env.Name, es, err)
				}
			}
			if err := f.m.Unshare(ctx, f.org, db.ID); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("unshared while linked: %v", err)
			}
			if inUse, _ := SharedInUse(ctx, f.os, f.project.ID, ""); !inUse {
				t.Fatal("not reported in use")
			}

			// Deleting the consumer drops its link (and its own Postgres database).
			if _, err := f.m.ServiceDeleting(ctx, f.os, api); err != nil {
				t.Fatal(err)
			}
			if kind == "postgres" && len(iso.deprovisioned) != 1 {
				t.Fatalf("deprovisioned %v", iso.deprovisioned)
			}
			if es, _ := f.m.EnvDatabases(ctx, f.org, bProd.ProjectID, bProd.ID); len(es) != 0 {
				t.Fatalf("gateway after delete %v", es)
			}
			if err := f.m.Unshare(ctx, f.org, db.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Deleting a shared database removes its variables from the consumers of other projects.
func TestOrgSharedDatabaseDeleted(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.m.Push = &pushes{}
	db := f.newDB(t, "redis")
	bProd, _, api := f.otherProject(t)
	if _, err := f.m.Share(ctx, f.org, db.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Link(ctx, f.org, db.ID, api.ID, ""); err != nil {
		t.Fatal(err)
	}
	removed, err := f.m.ServiceDeleting(ctx, f.os, db)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(removed, api.ID+"/"+bProd.ID+"/REDIS_URL") {
		t.Fatalf("removed %v", removed)
	}
	if _, ok := vars(t, f.os, bProd.ID, api.ID)["REDIS_URL"]; ok {
		t.Fatal("consumer kept the URL")
	}
}

// Another org can neither share, link to, nor see the gateway of a shared database.
func TestOrgSharedCrossOrg(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "redis")
	if _, err := f.m.Share(ctx, f.org, db.ID, ""); err != nil {
		t.Fatal(err)
	}
	other := &core.Org{ID: ids.New(ids.Org), Slug: "b"}
	if err := f.ms.System().CreateOrg(ctx, other, "usr_x", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	os := f.ms.Org(other.ID)
	p := &core.Project{ID: ids.New(ids.Project), Slug: "theirs"}
	prod, err := os.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	app := &core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Slug: "x", Name: "x", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := os.CreateService(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Link(ctx, other.ID, db.ID, app.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org linked: %v", err)
	}
	if err := f.m.Link(ctx, f.org, db.ID, app.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("linked another org's service: %v", err)
	}
	if _, err := f.m.Share(ctx, other.ID, db.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org shared: %v", err)
	}
	if es, err := f.m.EnvDatabases(ctx, other.ID, p.ID, prod.ID); err != nil || len(es) != 0 {
		t.Fatalf("other org gateway %v %v", es, err)
	}
	if l, _ := os.SharedDatabases(ctx); len(l) != 0 {
		t.Fatalf("other org lists %v", l)
	}
}

// An application gets one database of a kind across the project boundary: a shared link never
// overwrites the variables of its own project's link (or the other way round), unlinking removes
// the shared link's variables, and a deploy restores a shared Redis URL that went missing.
func TestOrgSharedLinkVariablesStaySeparate(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.m.Isolator, f.m.Push = &fakeIsolator{}, &pushes{}
	sharedPG := f.newDB(t, "postgres")
	sharedRedis := f.newDB(t, "redis")
	for _, db := range []*core.Service{sharedPG, sharedRedis} {
		if _, err := f.m.Share(ctx, f.org, db.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	bProd, _, api := f.otherProject(t)
	own := &core.Service{ProjectID: api.ProjectID, Name: "own", Slug: "own", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	own.Defaults()
	if err := Normalize(own); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Create(ctx, f.ms, f.org, own, CreateOptions{LinkTo: []string{api.ID}}); err != nil {
		t.Fatal(err)
	}
	ownURL := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]

	var lc *LinkConflictError
	if err := f.m.Link(ctx, f.org, sharedPG.ID, api.ID, ""); !errors.As(err, &lc) || !errors.Is(err, core.ErrConflict) {
		t.Fatalf("shared link over the project's own Postgres: %v", err)
	}
	if got := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]; got != ownURL {
		t.Fatal("a refused link changed POSTGRES_URL")
	}
	// Another kind does not conflict.
	if err := f.m.Link(ctx, f.org, sharedRedis.ID, api.ID, ""); err != nil {
		t.Fatal(err)
	}

	// The other way round: with the shared Postgres linked, the project's own is refused.
	if err := f.m.Unlink(ctx, f.org, own.ID, api.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Link(ctx, f.org, sharedPG.ID, api.ID, ""); err != nil {
		t.Fatal(err)
	}
	sharedURL := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]
	if sharedURL == ownURL || !strings.Contains(sharedURL, GatewayHost(sharedPG.ID, f.prod.ID)) {
		t.Fatalf("shared url %q", sharedURL)
	}
	if err := f.m.Link(ctx, f.org, own.ID, api.ID, ""); !errors.As(err, &lc) {
		t.Fatalf("project link over a shared Postgres: %v", err)
	}
	if got := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]; got != sharedURL {
		t.Fatal("a refused link changed POSTGRES_URL")
	}

	// A deploy restores a missing shared Redis URL.
	redisURL := vars(t, f.os, bProd.ID, api.ID)["REDIS_URL"]
	all, _ := f.os.Variables(ctx, bProd.ID)
	for _, v := range all {
		if v.ServiceID == api.ID && v.Key == "REDIS_URL" {
			if err := f.os.DeleteVariable(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.m.PrepareDeploy(ctx, f.os, api, bProd); err != nil {
		t.Fatal(err)
	}
	if got := vars(t, f.os, bProd.ID, api.ID)["REDIS_URL"]; got != redisURL {
		t.Fatalf("restored %q, want %q", got, redisURL)
	}

	// Unlinking a shared database removes its variables, so the project's own can be linked.
	if err := f.m.Unlink(ctx, f.org, sharedPG.ID, api.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]; ok {
		t.Fatal("the shared link's POSTGRES_URL survived the unlink")
	}
	if _, ok := vars(t, f.os, bProd.ID, api.ID)["REDIS_URL"]; !ok {
		t.Fatal("unlinking Postgres removed REDIS_URL")
	}
	if err := f.m.Link(ctx, f.org, own.ID, api.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]; got != ownURL {
		t.Fatalf("own url after relink %q", got)
	}
}

// barrier holds the first n callers until all n arrived (or a timeout, when the code under test
// serializes them), so concurrent links read the same links before either writes.
type barrier struct {
	mu      sync.Mutex
	n, seen int
	all     chan struct{}
}

func newBarrier(n int) *barrier { return &barrier{n: n, all: make(chan struct{})} }

func (b *barrier) wait() {
	b.mu.Lock()
	b.seen++
	if b.seen > b.n {
		b.mu.Unlock()
		return
	}
	if b.seen == b.n {
		close(b.all)
	}
	b.mu.Unlock()
	select {
	case <-b.all:
	case <-time.After(300 * time.Millisecond):
	}
}

// gatedStore stops at the barrier after each read of databaseID's links (outside transactions;
// memstore's Tx hands over the plain store).
type gatedStore struct {
	store.Store
	databaseID string
	b          *barrier
}

func (g gatedStore) Org(orgID string) store.OrgStore {
	return gatedOrg{OrgStore: g.Store.Org(orgID), g: g}
}

type gatedOrg struct {
	store.OrgStore
	g gatedStore
}

func (o gatedOrg) ServiceLinks(ctx context.Context, databaseID string) ([]store.ServiceLink, error) {
	ls, err := o.OrgStore.ServiceLinks(ctx, databaseID)
	if databaseID == o.g.databaseID {
		o.g.b.wait()
	}
	return ls, err
}

// Concurrent links to one shared database: Redis consumers get distinct indexes, and two links
// of the same pair leave one dedicated Postgres database, the one the row and variables name.
func TestOrgSharedLinkConcurrent(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		kind     string
		samePair bool
	}{
		{"redis", false},
		{"postgres", true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := setup(t)
			iso := &fakeIsolator{}
			f.m.Isolator, f.m.Push = iso, &pushes{}
			db := f.newDB(t, tc.kind, f.app.ID)
			db.Source.DatabasePoolMode = "session"
			if err := f.os.UpdateService(ctx, db); err != nil {
				t.Fatal(err)
			}
			bProd, _, api := f.otherProject(t)
			second := api
			if !tc.samePair {
				second = &core.Service{ID: ids.New(ids.Service), ProjectID: api.ProjectID, Slug: "worker", Name: "worker", Source: core.Source{Type: core.SourceImage, Image: "w:1"}}
				if err := f.os.CreateService(ctx, second); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.m.Share(ctx, f.org, db.ID, ""); err != nil {
				t.Fatal(err)
			}
			f.m.Store = gatedStore{Store: f.ms, databaseID: db.ID, b: newBarrier(2)}

			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, svc := range []*core.Service{api, second} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = f.m.Link(ctx, f.org, db.ID, svc.ID, "")
				}()
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}

			links, err := f.os.ServiceLinks(ctx, db.ID)
			if err != nil {
				t.Fatal(err)
			}
			byService := map[string]store.ServiceLink{}
			for _, l := range links {
				byService[l.ServiceID] = l
			}
			switch tc.kind {
			case "redis":
				a, b := byService[api.ID], byService[second.ID]
				if a.RedisDB < 1 || b.RedisDB < 1 || a.RedisDB == b.RedisDB {
					t.Fatalf("redis indexes %d and %d", a.RedisDB, b.RedisDB)
				}
				for _, l := range []store.ServiceLink{a, b} {
					url := vars(t, f.os, bProd.ID, l.ServiceID)["REDIS_URL"]
					if !strings.HasSuffix(url, "/"+strconv.Itoa(l.RedisDB)) {
						t.Fatalf("%s url %q, link index %d", l.ServiceID, url, l.RedisDB)
					}
				}
			case "postgres":
				l, ok := byService[api.ID]
				if !ok || l.IsolatedDB == "" {
					t.Fatalf("links %+v", links)
				}
				live := map[string]int{}
				for _, p := range iso.provisioned {
					live[strings.Join(strings.Split(p, "/")[:2], "/")]++
				}
				for _, d := range iso.deprovisioned {
					live[d]--
				}
				want := f.prod.ID + "/" + l.IsolatedDB
				for name, n := range live {
					if name == want && n != 1 || name != want && n != 0 {
						t.Fatalf("dedicated databases left %v, link names %s", live, l.IsolatedDB)
					}
				}
				if url := vars(t, f.os, bProd.ID, api.ID)["POSTGRES_URL"]; !strings.Contains(url, "//"+l.IsolatedDB+":") {
					t.Fatalf("url %q does not use the linked database %s", url, l.IsolatedDB)
				}
			}
		})
	}
}
