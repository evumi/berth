package sqlite

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The backfill is migration 0063. Re-running its SQL on fixture data checks the matching; the
// migration itself already ran once when openTest created the database.
func TestEvumiIntegrationBackfill(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	orgs := []store.OrgStore{
		db.Org(buildGraph(t, db, "backfill-a", 1).org.ID),
		db.Org(buildGraph(t, db, "backfill-b", 2).org.ID),
	}
	const (
		app       = "ghcr.io/evumi/evumi@sha256:5dc4266800b73c5f8622591b82c5e80ebb673fa782c8a7a7969527381b07d302"
		analytics = "ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b"
		objectTag = "ghcr.io/evumi/evumi:0.2.12-object-storage"
		web       = "ghcr.io/example/web:1"
	)
	handoff := &core.DuckDB{MountPath: "/data/analytics", Storage: core.DuckDBStorageLocal, Handoff: "evumi-v1"}
	other := &core.DuckDB{MountPath: "/data/x", Storage: core.DuckDBStorageLocal, Handoff: "other"}
	type svc struct {
		slug, image, integration string
		duck                     *core.DuckDB
	}
	cases := []struct {
		name     string
		org      int
		services []svc
		want     map[string]string
	}{
		{"one match", 0, []svc{{"analytics", analytics, "", handoff}, {"app", app, "", nil}, {"web", web, "", nil}},
			map[string]string{"analytics": "", "app": "evumi", "web": ""}},
		{"object-storage tag matches", 0, []svc{{"analytics", analytics, "", handoff}, {"app", objectTag, "", nil}},
			map[string]string{"analytics": "", "app": "evumi"}},
		{"zero matches", 0, []svc{{"analytics", analytics, "", handoff}, {"web", web, "", nil}},
			map[string]string{"analytics": "", "web": ""}},
		{"two matches", 0, []svc{{"analytics", analytics, "", handoff}, {"app", app, "", nil}, {"app2", objectTag, "", nil}},
			map[string]string{"analytics": "", "app": "", "app2": ""}},
		{"already set", 0, []svc{{"analytics", analytics, "", handoff}, {"app", app, "evumi", nil}},
			map[string]string{"analytics": "", "app": "evumi"}},
		{"no handoff service", 0, []svc{{"app", app, "", nil}, {"web", web, "", nil}},
			map[string]string{"app": "", "web": ""}},
		{"handoff of another protocol", 0, []svc{{"analytics", analytics, "", other}, {"app", app, "", nil}},
			map[string]string{"analytics": "", "app": ""}},
		{"same shape in another org", 1, []svc{{"analytics", analytics, "", handoff}, {"app", app, "", nil}},
			map[string]string{"analytics": "", "app": "evumi"}},
	}
	projects := make([]*core.Project, len(cases))
	for i, tc := range cases {
		p := &core.Project{Slug: "p" + string(rune('a'+i)), Name: tc.name}
		if _, err := orgs[tc.org].CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		projects[i] = p
		for _, s := range tc.services {
			sv := &core.Service{ProjectID: p.ID, Slug: s.slug, Name: s.slug, Integration: s.integration,
				Source: core.Source{Type: core.SourceImage, Image: s.image}, DuckDB: s.duck}
			sv.Defaults()
			if err := orgs[tc.org].CreateService(ctx, sv); err != nil {
				t.Fatal(err)
			}
		}
	}
	for run := 0; run < 2; run++ {
		body, err := migrationFS.ReadFile("migrations/0063_evumi_integration_backfill.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.ExecContext(ctx, string(body)); err != nil {
			t.Fatal(err)
		}
		for i, tc := range cases {
			got := map[string]string{}
			svcs, err := orgs[tc.org].Services(ctx, projects[i].ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range svcs {
				got[s.Slug] = s.Integration
			}
			for slug, want := range tc.want {
				if got[slug] != want {
					t.Fatalf("run %d, %s: service %s integration %q, want %q", run+1, tc.name, slug, got[slug], want)
				}
			}
		}
	}
}
