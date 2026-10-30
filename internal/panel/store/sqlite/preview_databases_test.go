package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func newDBService(t *testing.T, os store.OrgStore, projectID, slug string) *core.Service {
	t.Helper()
	s := &core.Service{ProjectID: projectID, Slug: slug, Name: slug, Stateful: true,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
	s.Defaults()
	must(t, os.CreateService(context.Background(), s))
	return s
}

func previewDatabaseCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(t *testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	pg := newDBService(t, sa, a.project.ID, "xt-pg")
	must(t, sa.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: a.project.ID, Mode: store.PreviewDatabaseShared}))
	return map[string]func(t *testing.T){
		"PreviewDatabase": func(t *testing.T) {
			if _, err := sb.PreviewDatabase(ctx, pg.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B reads A's preview database mode: %v", err)
			}
		},
		"PreviewDatabases": func(t *testing.T) {
			l, err := sb.PreviewDatabases(ctx, a.project.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B lists A's preview databases: %+v", l)
			}
		},
		"SetPreviewDatabase": func(t *testing.T) {
			err := sb.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: a.project.ID, Mode: store.PreviewDatabaseEnvironment})
			if !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B switched A's database: %v", err)
			}
			// B's project id with A's service: still A's service, still not found.
			err = sb.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: b.project.ID, Mode: store.PreviewDatabaseEnvironment})
			if !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("B switched A's database through its own project: %v", err)
			}
			p, err := sa.PreviewDatabase(ctx, pg.ID)
			must(t, err)
			if p.Mode != store.PreviewDatabaseShared {
				t.Fatalf("A's mode changed: %+v", p)
			}
		},
	}
}

func TestPreviewDatabases(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	pg := newDBService(t, os, g.project.ID, "pg")
	other := newDBService(t, os, g.project.ID, "pg2")

	// No row: the per-environment mode existing databases keep.
	if _, err := os.PreviewDatabase(ctx, pg.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("legacy database has a mode: %v", err)
	}
	p := &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}
	must(t, os.SetPreviewDatabase(ctx, p))
	if p.GatewayPort != store.PreviewGatewayPortFirst {
		t.Fatalf("first port %d", p.GatewayPort)
	}
	q := &store.PreviewDatabase{ServiceID: other.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}
	must(t, os.SetPreviewDatabase(ctx, q))
	if q.GatewayPort != store.PreviewGatewayPortFirst+1 {
		t.Fatalf("second port %d", q.GatewayPort)
	}
	// Switching back and forth keeps the port (published URLs name it).
	p2 := &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseEnvironment, GatewayPort: 7373}
	must(t, os.SetPreviewDatabase(ctx, p2))
	got, err := os.PreviewDatabase(ctx, pg.ID)
	must(t, err)
	if got.Mode != store.PreviewDatabaseEnvironment || got.GatewayPort != store.PreviewGatewayPortFirst || got.OrgID != g.org.ID {
		t.Fatalf("switched: %+v", got)
	}
	l, err := os.PreviewDatabases(ctx, g.project.ID)
	must(t, err)
	if len(l) != 2 || l[0].ServiceID != pg.ID || l[1].ServiceID != other.ID {
		t.Fatalf("list %+v", l)
	}
	// Only database services, only known modes, and the project is the service's.
	if err := os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: g.service.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}); err == nil {
		t.Fatal("an application got a preview database mode")
	}
	if err := os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: g.project.ID, Mode: "merged"}); err == nil {
		t.Fatal("unknown mode accepted")
	}
	// The project's ports run out at 64 shared databases.
	for i := 2; i < store.PreviewGatewayPorts; i++ {
		s := newDBService(t, os, g.project.ID, "fill"+string(rune('a'+i/26))+string(rune('a'+i%26)))
		must(t, os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: s.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}))
	}
	last := newDBService(t, os, g.project.ID, "one-too-many")
	if err := os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: last.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("65th gateway port: %v", err)
	}
	// Deleting the service frees its row (and port).
	must(t, os.DeleteService(ctx, other.ID))
	if _, err := os.PreviewDatabase(ctx, other.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("row survived its service: %v", err)
	}
	must(t, os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: last.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}))
}

// Ports published in the gateway range before it was reserved, by any org, are listed (enabled,
// disabled or only requested) and skipped by a new assignment.
func TestExternalPortsBetween(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a, b := buildGraph(t, db, "alpha", 111), buildGraph(t, db, "bravo", 222)
	oa, ob := db.Org(a.org.ID), db.Org(b.org.ID)
	x := newDBService(t, ob, b.project.ID, "x")
	must(t, ob.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: x.ID, Enabled: false, RequestedPort: 7310, Port: 7310}))
	y := newDBService(t, ob, b.project.ID, "y")
	must(t, ob.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: y.ID, Enabled: true, Port: 7312, NodeID: b.instance.NodeID}))
	z := newDBService(t, ob, b.project.ID, "z")
	must(t, ob.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: z.ID, Enabled: true, Port: 25000, NodeID: b.instance.NodeID}))
	got, err := db.System().ExternalPortsBetween(ctx, store.PreviewGatewayPortFirst, store.PreviewGatewayPortFirst+store.PreviewGatewayPorts-1)
	must(t, err)
	if len(got) != 2 || got[0] != 7310 || got[1] != 7312 {
		t.Fatalf("ports %v", got)
	}
	pg := newDBService(t, oa, a.project.ID, "pg")
	p := &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: a.project.ID, Mode: store.PreviewDatabaseShared, Avoid: got}
	must(t, oa.SetPreviewDatabase(ctx, p))
	if p.GatewayPort != 7311 {
		t.Fatalf("assigned %d", p.GatewayPort)
	}
}

// A shared database deploys to the capability scope and production, never into a pull request
// preview; a per-environment (or legacy) database still deploys into previews.
func TestCreateDeploymentSharedPreviewDatabase(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	pg := newDBService(t, os, g.project.ID, "pg")
	scope := &core.Environment{ID: "env_resources_" + g.project.ID, ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "resources",
		Status: core.EnvActive, CapabilityScope: true}
	must(t, os.CreateEnvironment(ctx, scope))

	// Legacy: per preview, never in the scope.
	must(t, os.CreateDeployment(ctx, &core.Deployment{ServiceID: pg.ID, EnvironmentID: g.preview.ID, Status: core.DeployQueued}))
	if err := os.CreateDeployment(ctx, &core.Deployment{ServiceID: pg.ID, EnvironmentID: scope.ID, Status: core.DeployQueued}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("legacy database deployed to the scope: %v", err)
	}
	must(t, os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}))
	must(t, os.CreateDeployment(ctx, &core.Deployment{ServiceID: pg.ID, EnvironmentID: scope.ID, Status: core.DeployQueued}))
	must(t, os.CreateDeployment(ctx, &core.Deployment{ServiceID: pg.ID, EnvironmentID: g.prod.ID, Status: core.DeployQueued}))
	if err := os.CreateDeployment(ctx, &core.Deployment{ServiceID: pg.ID, EnvironmentID: g.preview.ID, Status: core.DeployQueued}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("shared database deployed into a pull request: %v", err)
	}
	// An application still deploys into the preview and never into the scope.
	must(t, os.CreateDeployment(ctx, &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.preview.ID, Status: core.DeployQueued}))
	if err := os.CreateDeployment(ctx, &core.Deployment{ServiceID: g.service.ID, EnvironmentID: scope.ID, Status: core.DeployQueued}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("application deployed to the scope: %v", err)
	}
}

// 0045 adds a table only: databases, previews, their variables and deployments are untouched,
// and existing databases keep the per-environment mode (no row). Dropping the table again
// (rollback) leaves the same data.
func TestPreviewDatabaseMigrationKeepsLegacyPreviews(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(1)")
	must(t, err)
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	db := &DB{db: raw, q: raw}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	must(t, err)
	sort.Strings(names)
	for _, name := range names {
		// Skip only the migration under test; current store helpers require later columns.
		if name == "migrations/0045_preview_databases.sql" {
			continue
		}
		body, err := migrationFS.ReadFile(name)
		must(t, err)
		_, err = raw.Exec(string(body))
		must(t, err)
	}
	g := buildGraph(t, db, "upgrade", 1)
	os := db.Org(g.org.ID)
	pg := newDBService(t, os, g.project.ID, "pg")
	// Written by the previous binary: a preview's own database and its credentials.
	_, err = raw.Exec(`INSERT INTO deployments (id, org_id, project_id, service_id, environment_id, status, image, trigger, created_at)
		VALUES ('dep_legacy', ?, ?, ?, ?, 'live', 'postgres:17', 'pr', 1)`, g.org.ID, g.project.ID, pg.ID, g.preview.ID)
	must(t, err)
	dep := &core.Deployment{ID: "dep_legacy"}
	v := &core.Variable{ProjectID: g.project.ID, EnvironmentID: g.preview.ID, ServiceID: pg.ID, Key: "POSTGRES_PASSWORD",
		Ciphertext: []byte("legacy-cipher"), Nonce: []byte("n"), Last4: "abcd"}
	must(t, os.SetVariable(ctx, v))
	before, err := os.Variables(ctx, g.preview.ID)
	must(t, err)

	body, err := migrationFS.ReadFile("migrations/0045_preview_databases.sql")
	must(t, err)
	_, err = raw.Exec(string(body))
	must(t, err)
	if _, err := os.PreviewDatabase(ctx, pg.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("an existing database changed mode: %v", err)
	}
	after, err := os.Variables(ctx, g.preview.ID)
	must(t, err)
	if len(after) != len(before) {
		t.Fatalf("variables changed: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i].ID != after[i].ID || string(before[i].Ciphertext) != string(after[i].Ciphertext) {
			t.Fatalf("variable changed: %+v -> %+v", before[i], after[i])
		}
	}
	got, err := os.Deployment(ctx, dep.ID)
	must(t, err)
	if got.Status != core.DeployLive || got.EnvironmentID != g.preview.ID {
		t.Fatalf("deployment changed: %+v", got)
	}
	must(t, os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: pg.ID, ProjectID: g.project.ID, Mode: store.PreviewDatabaseShared}))
	// Rollback: the previous binary does not read the table; dropping it loses only the mode.
	_, err = raw.Exec(`DROP TABLE preview_databases`)
	must(t, err)
	still, err := os.Variables(ctx, g.preview.ID)
	must(t, err)
	if len(still) != len(before) {
		t.Fatal("rollback lost variables")
	}
}
