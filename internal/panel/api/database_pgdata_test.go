package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestPGDATAVariable(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var db databaseView
	w.owner.must(201, "POST", base, map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres",
		"database_data_dir": "/elsewhere"}}, &db)
	if db.Source.DatabaseDataDir != "/var/lib/postgresql/data" {
		t.Fatalf("data dir %q", db.Source.DatabaseDataDir)
	}
	// PATCH cannot move it: it is server-owned.
	var patched core.Service
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+db.ID, map[string]any{"source": map[string]any{"database_data_dir": "/x"}}, &patched)
	if patched.Source.DatabaseDataDir != "/var/lib/postgresql/data" {
		t.Fatalf("patched data dir %q", patched.Source.DatabaseDataDir)
	}
	vars := "/orgs/" + w.orgA + "/environments/" + w.prod + "/variables"
	put := func(status int, serviceID, value string) string {
		t.Helper()
		item := map[string]any{"key": "PGDATA", "value": value}
		if serviceID != "" {
			item["service_id"] = serviceID
		}
		return string(w.owner.must(status, "PUT", vars, map[string]any{"items": []any{item}}, nil).body)
	}
	// A catalog database: never a variable, service-scoped or environment-wide.
	if body := put(422, db.ID, "/var/lib/postgresql/data/pgdata"); !strings.Contains(body, "Berth sets PGDATA") {
		t.Fatal(body)
	}
	put(422, "", "/var/lib/postgresql/data/pgdata")
	// Another service of the project may still have one (it is only the database's).
	put(200, w.svc, "/srv/pg")

	// A database from before the catalog: under its mount is allowed (its data may be there),
	// outside is refused.
	legacy, err := h.db.Org(w.orgA).Service(ctx, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Source.DatabaseDataDir = ""
	if err := h.db.Org(w.orgA).UpdateService(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	put(200, db.ID, "/var/lib/postgresql/data/pgdata")
	if body := put(422, db.ID, "/pgdata"); !strings.Contains(body, "must stay on its volume") {
		t.Fatal(body)
	}
	put(422, db.ID, "/var/lib/postgresql/data/../escape")
}
