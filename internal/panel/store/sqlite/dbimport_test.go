package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func newImport(g *graph) *store.DatabaseImport {
	return &store.DatabaseImport{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Status: store.ImportUploading, Source: "upload",
		Filename: "dump-" + g.org.Slug + ".sql.gz", SizeBytes: 42, Options: store.ImportOptions{Database: "app"},
		Preflight: store.ImportPreflight{DetectedFormat: "pg_plain", Notes: []string{"creates_database"}}}
}

// addDatabaseImportCrossTenantCases adds the import history methods to TestCrossTenant.
func addDatabaseImportCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(t *testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	ia := newImport(a)
	must(t, sa.CreateDatabaseImport(ctx, ia))
	ib := newImport(b)
	must(t, sb.CreateDatabaseImport(ctx, ib))
	isNotFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	intact := func(t *testing.T) {
		t.Helper()
		got, err := sa.DatabaseImport(ctx, ia.ID)
		must(t, err)
		if got.Status != store.ImportUploading || got.Error != "" || got.OrgID != a.org.ID {
			t.Fatalf("A's import changed: %+v", got)
		}
	}
	cases["CreateDatabaseImport"] = func(t *testing.T) {
		// A's service, or B's service with A's environment.
		isNotFound(t, sb.CreateDatabaseImport(ctx, &store.DatabaseImport{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Status: store.ImportReady, Source: "upload"}))
		isNotFound(t, sb.CreateDatabaseImport(ctx, &store.DatabaseImport{ServiceID: b.service.ID, EnvironmentID: a.prod.ID, Status: store.ImportReady, Source: "upload"}))
		// A caller-supplied org is ignored.
		im := newImport(b)
		im.OrgID, im.Status = a.org.ID, store.ImportCanceled // B already has a pending import
		must(t, sb.CreateDatabaseImport(ctx, im))
		if im.OrgID != b.org.ID {
			t.Fatal("import kept the caller's org")
		}
		l, err := sa.DatabaseImports(ctx, b.service.ID, 10)
		must(t, err)
		if len(l) != 0 {
			t.Fatal("A lists B's imports")
		}
	}
	cases["UpdateDatabaseImport"] = func(t *testing.T) {
		evil := *ia
		evil.Status, evil.Error = store.ImportFailed, "evil"
		isNotFound(t, sb.UpdateDatabaseImport(ctx, &evil))
		intact(t)
	}
	cases["DatabaseImport"] = func(t *testing.T) {
		_, err := sb.DatabaseImport(ctx, ia.ID)
		isNotFound(t, err)
	}
	cases["DatabaseImports"] = func(t *testing.T) {
		l, err := sb.DatabaseImports(ctx, a.service.ID, 10)
		must(t, err)
		if len(l) != 0 {
			t.Fatal("listed A's imports")
		}
		l, err = sb.DatabaseImports(ctx, b.service.ID, 10)
		must(t, err)
		for _, im := range l {
			if im.OrgID != b.org.ID {
				t.Fatalf("listed another org's import %+v", im)
			}
		}
	}
}

func TestDatabaseImportRoundTrip(t *testing.T) {
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	ctx := context.Background()
	os := db.Org(g.org.ID)
	im := newImport(g)
	must(t, os.CreateDatabaseImport(ctx, im))
	im.Status, im.Format, im.AppliedBytes, im.Log, im.BackupID = store.ImportSucceeded, "pg_plain", 40, "done\n", "bak_1"
	im.Options.Clean = true
	im.Preflight.Warnings = []string{"newer_major"}
	im.FinishedAt = im.CreatedAt.Add(1)
	must(t, os.UpdateDatabaseImport(ctx, im))
	got, err := os.DatabaseImport(ctx, im.ID)
	must(t, err)
	if got.Status != store.ImportSucceeded || got.Format != "pg_plain" || got.AppliedBytes != 40 || got.Log != "done\n" || got.BackupID != "bak_1" ||
		!got.Options.Clean || got.Options.Database != "app" || len(got.Preflight.Warnings) != 1 || len(got.Preflight.Notes) != 1 ||
		got.Filename != im.Filename || got.FinishedAt.IsZero() {
		t.Fatalf("round trip = %+v", got)
	}
	second := newImport(g)
	second.Source = "url"
	second.SourceURL = "https://example.com/d.sql"
	must(t, os.CreateDatabaseImport(ctx, second))
	l, err := os.DatabaseImports(ctx, g.service.ID, 10)
	must(t, err)
	if len(l) != 2 {
		t.Fatalf("listed %d", len(l))
	}
	// A second unfinished import of the same database is refused by the database itself.
	if err := os.CreateDatabaseImport(ctx, newImport(g)); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second pending import: %v", err)
	}
	second.Status = store.ImportCanceled
	must(t, os.UpdateDatabaseImport(ctx, second))
	must(t, os.CreateDatabaseImport(ctx, newImport(g)))
	if err := os.CreateDatabaseImport(ctx, &store.DatabaseImport{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Status: store.ImportReady, Source: "ftp"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("bad source: %v", err)
	}
}
