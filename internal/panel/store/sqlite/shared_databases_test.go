package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func sharedDatabaseCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(t *testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	pg := newDBService(t, sa, a.project.ID, "xt-shared")
	must(t, sa.ShareDatabase(ctx, &store.SharedDatabase{ServiceID: pg.ID}))
	other := &core.Project{Slug: "other", Name: "Other"}
	_, err := sa.CreateProject(ctx, other)
	must(t, err)
	consumer := &core.Service{ProjectID: other.ID, Slug: "api", Name: "api", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
	consumer.Defaults()
	must(t, sa.CreateService(ctx, consumer))
	must(t, linkErr(sa.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: pg.ID, ServiceID: consumer.ID, RedisDB: -1})))
	return map[string]func(t *testing.T){
		"SharedDatabase": func(t *testing.T) {
			if _, err := sb.SharedDatabase(ctx, pg.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B reads A's share: %v", err)
			}
		},
		"SharedDatabases": func(t *testing.T) {
			l, err := sb.SharedDatabases(ctx)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B lists A's shared databases: %+v", l)
			}
		},
		"ShareDatabase": func(t *testing.T) {
			if err := sb.ShareDatabase(ctx, &store.SharedDatabase{ServiceID: pg.ID}); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B shared A's database: %v", err)
			}
		},
		"UnshareDatabase": func(t *testing.T) {
			if err := sb.UnshareDatabase(ctx, pg.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B unshared A's database: %v", err)
			}
			if _, err := sa.SharedDatabase(ctx, pg.ID); err != nil {
				t.Fatalf("A's share is gone: %v", err)
			}
		},
		"ProjectSharedLinks": func(t *testing.T) {
			for _, p := range []string{other.ID, a.project.ID, b.project.ID} {
				l, err := sb.ProjectSharedLinks(ctx, p)
				must(t, err)
				if len(l) != 0 {
					t.Fatalf("B lists A's shared links of %s: %+v", p, l)
				}
			}
			// B's own service cannot link to A's shared database.
			err := linkErr(sb.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: pg.ID, ServiceID: b.service.ID, RedisDB: -1}))
			if !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B linked to A's shared database: %v", err)
			}
		},
	}
}

func TestSharedDatabases(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	pg := newDBService(t, os, g.project.ID, "pg")
	pg2 := newDBService(t, os, g.project.ID, "pg2")
	other := &core.Project{Slug: "other", Name: "Other"}
	_, err := os.CreateProject(ctx, other)
	must(t, err)
	api := &core.Service{ProjectID: other.ID, Slug: "api", Name: "api", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
	api.Defaults()
	must(t, os.CreateService(ctx, api))

	// Not shared: another project's service is "not found".
	if err := linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: pg.ID, ServiceID: api.ID, RedisDB: -1})); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("linked an unshared database across projects: %v", err)
	}
	if err := os.ShareDatabase(ctx, &store.SharedDatabase{ServiceID: g.service.ID}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("shared an application: %v", err)
	}
	d := &store.SharedDatabase{ServiceID: pg.ID, SharedBy: g.user.ID, Avoid: []int{store.PreviewGatewayPortFirst}}
	must(t, os.ShareDatabase(ctx, d))
	if d.GatewayPort != store.PreviewGatewayPortFirst+1 || d.ProjectID != g.project.ID {
		t.Fatalf("share %+v", d)
	}
	again := &store.SharedDatabase{ServiceID: pg.ID}
	must(t, os.ShareDatabase(ctx, again))
	if again.GatewayPort != d.GatewayPort {
		t.Fatalf("port moved: %d", again.GatewayPort)
	}
	d2 := &store.SharedDatabase{ServiceID: pg2.ID}
	must(t, os.ShareDatabase(ctx, d2))
	if d2.GatewayPort != store.PreviewGatewayPortFirst {
		t.Fatalf("second port %d", d2.GatewayPort)
	}

	if added, err := os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: pg.ID, ServiceID: api.ID, RedisDB: -1, IsolatedDB: "first"}); err != nil || !added {
		t.Fatalf("first link: %v %v", added, err)
	}
	// A second link of the pair keeps the first row and says so: its caller drops what it made.
	if added, err := os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: pg.ID, ServiceID: api.ID, RedisDB: -1, IsolatedDB: "second"}); err != nil || added {
		t.Fatalf("second link: %v %v", added, err)
	}
	if ls, _ := os.ServiceLinks(ctx, pg.ID); len(ls) != 1 || ls[0].IsolatedDB != "first" {
		t.Fatalf("kept link %+v", ls)
	}
	must(t, linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: pg2.ID, ServiceID: g.service.ID, RedisDB: -1})))
	l, err := os.ProjectSharedLinks(ctx, other.ID)
	must(t, err)
	if len(l) != 1 || l[0].DatabaseID != pg.ID || l[0].ServiceID != api.ID {
		t.Fatalf("shared links %+v", l)
	}
	// A same-project link to a shared database is not a cross-project one.
	if l, _ := os.ProjectSharedLinks(ctx, g.project.ID); len(l) != 0 {
		t.Fatalf("own project's links listed: %+v", l)
	}
	if err := os.UnshareDatabase(ctx, pg.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("unshared while linked: %v", err)
	}
	must(t, os.UnshareDatabase(ctx, pg2.ID)) // only its own project links to it
	must(t, os.DeleteServiceLink(ctx, pg.ID, api.ID))
	must(t, os.UnshareDatabase(ctx, pg.ID))
	if list, _ := os.SharedDatabases(ctx); len(list) != 0 {
		t.Fatalf("still shared: %+v", list)
	}
}

// The keys of a Redis index stay after unlinking, so its owner must outlive the link, the
// application and the share. An index of the database's own project is never recorded.
func TestForeignRedisIndexOutlivesTheLink(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	rd := newDBService(t, os, g.project.ID, "cache")
	other := &core.Project{Slug: "other", Name: "Other"}
	_, err := os.CreateProject(ctx, other)
	must(t, err)
	api := &core.Service{ProjectID: other.ID, Slug: "api", Name: "api", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
	api.Defaults()
	must(t, os.CreateService(ctx, api))
	must(t, os.ShareDatabase(ctx, &store.SharedDatabase{ServiceID: rd.ID}))
	must(t, linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: rd.ID, ServiceID: api.ID, RedisDB: 3})))
	must(t, linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: rd.ID, ServiceID: g.service.ID, RedisDB: 4})))
	must(t, os.DeleteServiceLink(ctx, rd.ID, api.ID))
	must(t, os.DeleteService(ctx, api.ID))
	must(t, os.UnshareDatabase(ctx, rd.ID))
	got, err := os.ForeignRedisIndexes(ctx, rd.ID)
	must(t, err)
	if len(got) != 1 || got[3] != other.ID {
		t.Fatalf("foreign indexes = %v", got)
	}
	// A copy restored from a backup holds the same keys.
	restored := newDBService(t, os, g.project.ID, "cache-restored")
	must(t, os.CopyForeignRedisIndexes(ctx, rd.ID, restored.ID))
	if got, err := os.ForeignRedisIndexes(ctx, restored.ID); err != nil || len(got) != 1 || got[3] != other.ID {
		t.Fatalf("copied indexes = %v %v", got, err)
	}
	// Given to this project's own application, the index stays this project's after unlinking.
	must(t, os.DeleteServiceLink(ctx, rd.ID, g.service.ID))
	must(t, linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: rd.ID, ServiceID: g.service.ID, RedisDB: 3})))
	must(t, os.DeleteServiceLink(ctx, rd.ID, g.service.ID))
	if got, err := os.ForeignRedisIndexes(ctx, rd.ID); err != nil || got[3] != g.project.ID {
		t.Fatalf("reassigned index = %v %v", got, err)
	}
}

// linkErr drops AddServiceLink's added result where a test checks only the error.
func linkErr(_ bool, err error) error { return err }
