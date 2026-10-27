package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestCustomStorageEndpointRoundTripAndScope(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a, b := buildGraph(t, db, "storage-a", 1), buildGraph(t, db, "storage-b", 2)
	os := db.Org(a.org.ID)
	domain := &core.Domain{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hostname: "s3.customer.example.com", StorageEndpoint: true, StorageCustom: true}
	must(t, os.CreateDomain(ctx, domain))
	domains, err := os.Domains(ctx, a.service.ID, a.prod.ID)
	must(t, err)
	var got *core.Domain
	for i := range domains {
		if domains[i].ID == domain.ID {
			got = &domains[i]
		}
	}
	if got == nil {
		t.Fatal("custom endpoint missing from domain list")
	}
	if !got.StorageEndpoint || !got.StorageCustom || got.UsesPlatformCertificate() {
		t.Fatalf("custom endpoint flags lost: %+v", got)
	}
	if others, err := db.Org(b.org.ID).Domains(ctx, a.service.ID, a.prod.ID); err != nil || len(others) != 0 {
		t.Fatalf("cross-tenant domain read: %v, %v", others, err)
	}
	if err = db.Org(b.org.ID).CreateDomain(ctx, &core.Domain{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hostname: "bad.example.com", StorageEndpoint: true, StorageCustom: true}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant domain create: %v", err)
	}
	// The database also rejects invalid updates made outside the scoped store.
	if _, err = db.db.Exec(`UPDATE domains SET storage_endpoint=0 WHERE id=?`, domain.ID); err == nil {
		t.Fatal("custom endpoint flag survived removal of the endpoint flag")
	}
	if err = os.CreateDomain(ctx, &core.Domain{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hostname: "invalid.example.com", StorageCustom: true}); err == nil {
		t.Fatal("custom flag accepted on an ordinary domain")
	}
}

func TestStorageCustomMigrationPreservesLegacyEndpoints(t *testing.T) {
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "legacy.db"))
	must(t, err)
	defer raw.Close()
	_, err = raw.Exec(`CREATE TABLE domains (id TEXT PRIMARY KEY, storage_endpoint INTEGER NOT NULL DEFAULT 0);
		INSERT INTO domains VALUES ('legacy-s3',1),('ordinary',0);`)
	must(t, err)
	body, err := migrationFS.ReadFile("migrations/0032_storage_custom.sql")
	must(t, err)
	_, err = raw.Exec(string(body))
	must(t, err)
	for _, id := range []string{"legacy-s3", "ordinary"} {
		var d core.Domain
		must(t, raw.QueryRow(`SELECT storage_endpoint, storage_custom FROM domains WHERE id=?`, id).Scan(&d.StorageEndpoint, &d.StorageCustom))
		if d.StorageCustom || d.UsesPlatformCertificate() != (id == "legacy-s3") {
			t.Fatalf("migration changed legacy certificate scope for %s: %+v", id, d)
		}
	}
	if _, err = raw.Exec(`INSERT INTO domains VALUES ('invalid',0,1)`); err == nil {
		t.Fatal("migration did not enforce storage_custom requires storage_endpoint")
	}
}
