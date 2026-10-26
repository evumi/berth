package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A member must not reveal an app's write-only variables by turning the app into a "database"
// whose credential keys happen to match (AGENTS.md rule 3): PATCH refuses the source change in
// either direction and an engine change, and the reveal only opens services created as the
// database they are.
func TestRevealRefusedAfterSourceChange(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.Credentials = h.box
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	const pgSecret, redisSecret = "owner-only-rds-secret-123456", "owner-only-redis-secret-98765"
	w.owner.must(200, "PUT", o+"/environments/"+w.prod+"/variables",
		map[string]any{"items": []map[string]any{
			{"service_id": w.svc, "key": "POSTGRES_PASSWORD", "value": pgSecret},
			{"service_id": w.svc, "key": "REDIS_PASSWORD", "value": redisSecret},
		}}, nil)
	leaks := func(r resp) bool {
		return strings.Contains(string(r.body), pgSecret) || strings.Contains(string(r.body), redisSecret)
	}

	member := h.login("member@example.com", "member password")
	member.must(422, "POST", o+"/services/"+w.svc+"/connection/reveal", nil, nil) // not a database

	// The attack path: app -> database (postgres, then redis) -> reveal -> back.
	for _, kind := range []string{"postgres", "redis"} {
		r := member.do("PATCH", o+"/services/"+w.svc, map[string]any{"source": map[string]any{"type": "database", "database_kind": kind}})
		if r.status != 422 || !strings.Contains(string(r.body), `"field":"source.type"`) {
			t.Fatalf("PATCH app -> %s database: %d %s", kind, r.status, r.body)
		}
		if r := member.do("POST", o+"/services/"+w.svc+"/connection/reveal", nil); r.status != 422 || leaks(r) {
			t.Fatalf("reveal after PATCH to %s: %d %s", kind, r.status, r.body)
		}
	}
	svc, err := h.db.Org(w.orgA).Service(ctx, w.svc)
	must(t, err)
	if svc.Source.Type == core.SourceDatabase {
		t.Fatalf("the app became a database: %+v", svc.Source)
	}
	member.must(200, "PATCH", o+"/services/"+w.svc, map[string]any{"source": map[string]any{"type": "image", "image": "nginx:1.27"}}, nil)

	// A real database: its engine and its type are fixed.
	var db databaseView
	w.owner.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "pg",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	r := member.do("PATCH", o+"/services/"+db.ID, map[string]any{"source": map[string]any{"type": "database", "database_kind": "redis"}})
	if r.status != 422 || !strings.Contains(string(r.body), `"field":"source.database_kind"`) {
		t.Fatalf("PATCH engine: %d %s", r.status, r.body)
	}
	member.must(422, "PATCH", o+"/services/"+db.ID, map[string]any{"source": map[string]any{"type": "image", "image": "nginx:1.27"}}, nil)

	// Defense in depth: even if the stored source were changed behind the API's back, a service
	// not created as this database reveals nothing, and neither does a database whose engine
	// was changed.
	os := h.db.Org(w.orgA)
	app, err := os.Service(ctx, w.svc)
	must(t, err)
	app.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}
	must(t, os.UpdateService(ctx, app))
	if r := member.do("POST", o+"/services/"+w.svc+"/connection/reveal", nil); r.status != 422 || leaks(r) {
		t.Fatalf("reveal of a converted app: %d %s", r.status, r.body)
	}
	if _, err := h.box.RevealDatabaseCredentials(ctx, os, w.prod, w.svc); err == nil {
		t.Fatal("secrets revealed the variables of a service created as an app")
	}
	pg, err := os.Service(ctx, db.ID)
	must(t, err)
	if pg.CreatedDatabaseKind != "postgres" {
		t.Fatalf("marker %q", pg.CreatedDatabaseKind)
	}
	pg.Source.DatabaseKind = "redis"
	must(t, os.UpdateService(ctx, pg))
	if got, _ := os.Service(ctx, db.ID); got.CreatedDatabaseKind != "postgres" {
		t.Fatalf("UpdateService changed the marker: %q", got.CreatedDatabaseKind)
	}
	member.must(422, "POST", o+"/services/"+db.ID+"/connection/reveal", nil, nil)
}
