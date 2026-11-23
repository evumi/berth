package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// 0066 renames duckdb.handoff to the generic writer protocols and keeps instance addresses for
// the services that had them implicitly.
func TestDuckDBWriterMigration(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "duck", 1)
	os := db.Org(g.org.ID)
	const (
		v023   = "ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2"
		v023os = "ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af"
		v012os = "ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b"
	)
	for _, tc := range []struct{ slug, integration, volumes, duck, image string }{
		{"handoff", "", `[{"name":"a","mount_path":"/data/analytics"}]`, `{"mount_path":"/data/analytics","storage":"local","handoff":"evumi-v1"}`, v012os},
		{"lease", "", `[]`, `{"mount_path":"/data/duckdb","storage":"r2","r2":{"bucket":"b","endpoint":"e.example.com","region":"auto","prefix":"p"},"handoff":"evumi-lease-v1"}`, v023os},
		{"single", "", `[{"name":"duckdb","mount_path":"/data/duckdb"}]`, `{"mount_path":"/data/duckdb","storage":"local"}`, "x:1"},
		{"empty", "", `[]`, `{"mount_path":"/data/duckdb","storage":"local","handoff":""}`, "x:1"},
		{"app", "evumi", `[]`, `null`, v023},
		{"app-old", "evumi", `[]`, `null`, v012os},
		{"app-volume", "evumi", `[{"name":"c","mount_path":"/data/control"}]`, `null`, v023},
		{"plain-evumi", "", `[]`, `null`, v023},
		{"web", "", `[]`, `null`, "x:1"},
	} {
		sv := &core.Service{ProjectID: g.project.ID, Slug: "m-" + tc.slug, Name: tc.slug, Integration: tc.integration, Source: core.Source{Type: core.SourceImage, Image: tc.image}}
		sv.Defaults()
		must(t, os.CreateService(ctx, sv))
		_, err := db.db.ExecContext(ctx, `UPDATE services SET duckdb = ?, volumes = ? WHERE id = ?`, tc.duck, tc.volumes, sv.ID)
		must(t, err)
	}
	dep := g.deployment
	ids := map[string]string{}
	for _, tc := range []struct{ slug, image string }{{"handoff", v012os}, {"lease", v023os}, {"plain-evumi", v023}} {
		var id string
		must(t, db.db.QueryRow(`SELECT id FROM services WHERE slug = ?`, "m-"+tc.slug).Scan(&id))
		d := &core.Deployment{ServiceID: id, EnvironmentID: g.prod.ID, Status: core.DeployLive, Image: tc.image}
		must(t, os.CreateDeployment(ctx, d))
		ids[tc.slug] = d.ID
	}

	_, err := db.db.Exec(`ALTER TABLE services DROP COLUMN instance_addressing; ALTER TABLE deployments DROP COLUMN writer; DELETE FROM schema_migrations WHERE version = '0066_duckdb_writer'`)
	must(t, err)
	must(t, db.migrate(ctx))

	svcs, err := os.Services(ctx, g.project.ID)
	must(t, err)
	got := map[string]core.Service{}
	for _, s := range svcs {
		got[strings.TrimPrefix(s.Slug, "m-")] = s
	}
	for slug, want := range map[string]struct {
		writer    string
		addressed bool
	}{"handoff": {"handoff-v1", false}, "lease": {"lease-v1", true}, "single": {"", false}, "empty": {"", false},
		"app": {"", true}, "app-old": {"", false}, "app-volume": {"", false}, "plain-evumi": {"", false}, "web": {"", false}} {
		s := got[slug]
		w := ""
		if s.DuckDB != nil {
			w = s.DuckDB.Writer
		}
		if w != want.writer || s.InstanceAddressing != want.addressed {
			t.Errorf("%s: writer %q addressed %v, want %q %v", slug, w, s.InstanceAddressing, want.writer, want.addressed)
		}
	}
	var raw string
	must(t, db.db.QueryRow(`SELECT duckdb FROM services WHERE id = ?`, got["empty"].ID).Scan(&raw))
	if raw != `{"mount_path":"/data/duckdb","storage":"local"}` {
		t.Errorf("empty handoff left behind: %s", raw)
	}
	// Deployments the panel checked by digest before the label keep handing over.
	for slug, want := range map[string]string{"handoff": "handoff-v1", "lease": "lease-v1", "plain-evumi": ""} {
		d, err := os.Deployment(ctx, ids[slug])
		must(t, err)
		if d.Writer != want {
			t.Errorf("%s deployment writer %q, want %q", slug, d.Writer, want)
		}
	}
	d, err := os.Deployment(ctx, dep.ID)
	must(t, err)
	if d.Writer != "" {
		t.Fatalf("an old deployment claims a verified writer: %q", d.Writer)
	}
	must(t, os.SetDeploymentWriter(ctx, dep.ID, "handoff-v1"))
	if d, _ = os.Deployment(ctx, dep.ID); d.Writer != "handoff-v1" {
		t.Fatalf("writer %q", d.Writer)
	}
}
