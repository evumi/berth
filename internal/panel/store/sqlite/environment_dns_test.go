package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestEnvironmentDNSIdentity(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a, b := buildGraph(t, db, "alpha", 111), buildGraph(t, db, "bravo", 222)
	os := db.Org(a.org.ID)
	seen := map[string]bool{}
	for _, e := range []*core.Environment{a.prod, a.preview, b.prod, b.preview} {
		if !core.ValidEnvironmentDNSCode(e.DNSCode) || seen[e.DNSCode] {
			t.Fatalf("invalid or duplicate DNS code: %q", e.DNSCode)
		}
		seen[e.DNSCode] = true
	}
	original := a.preview.DNSCode
	a.preview.Name, a.preview.DNSCode = "renamed", b.prod.DNSCode
	must(t, os.UpdateEnvironment(ctx, a.preview))
	got, err := os.Environment(ctx, a.preview.ID)
	must(t, err)
	if got.DNSCode != original {
		t.Fatal("update changed DNS identity")
	}
	if _, err := db.Org(b.org.ID).Environment(ctx, got.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross tenant read: %v", err)
	}
	if err := db.Org(b.org.ID).UpdateEnvironment(ctx, got); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross tenant write: %v", err)
	}
	_, err = db.db.Exec(`UPDATE environments SET dns_code = 'abcdef' WHERE id = ?`, got.ID)
	if err == nil {
		t.Fatal("database allowed a DNS identity mutation")
	}
	clone := *got
	clone.ID, clone.Name, clone.PRRepoID, clone.PRNumber = "", "clone", 999, 999
	must(t, os.CreateEnvironment(ctx, &clone))
	if clone.DNSCode == original {
		t.Fatal("clone reused a DNS code")
	}
}

func TestEnvironmentDNSMigrationPreservesReferences(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	// Recreate the old schema without changing IDs, secret ciphertext or dependent rows.
	_, err := db.db.Exec(`DROP TRIGGER environments_dns_code_immutable; DROP INDEX environments_dns_code; ALTER TABLE environments DROP COLUMN dns_code; DELETE FROM schema_migrations WHERE version = '0044_environment_dns'`)
	must(t, err)
	must(t, db.migrate(ctx))
	os := db.Org(a.org.ID)
	got, err := os.Environment(ctx, a.prod.ID)
	must(t, err)
	if got.ID != a.prod.ID || got.ProjectID != a.project.ID || !core.ValidEnvironmentDNSCode(got.DNSCode) {
		t.Fatalf("bad migrated environment: %+v", got)
	}
	before := got.DNSCode
	must(t, db.migrate(ctx))
	got, err = os.Environment(ctx, got.ID)
	must(t, err)
	if got.DNSCode != before {
		t.Fatal("migration regenerated code")
	}
	vars, err := os.Variables(ctx, a.prod.ID)
	must(t, err)
	if len(vars) == 0 {
		t.Fatal("migration lost variable references")
	}
	var violations int
	rows, err := db.db.Query(`PRAGMA foreign_key_check`)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		violations++
	}
	if violations != 0 {
		t.Fatal("migration broke foreign keys")
	}
}
