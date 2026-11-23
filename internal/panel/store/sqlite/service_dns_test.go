package sqlite

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"strings"
	"testing"
)

func TestServiceDNSIdentityScopedImmutableAndMigrated(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a, b := buildGraph(t, db, "alpha", 111), buildGraph(t, db, "bravo", 222)
	os := db.Org(a.org.ID)
	old := &core.Service{ID: "svc_ud2u7yn4makp4fonugfu", ProjectID: a.project.ID, Name: "old", Slug: "old", DNSLabel: "svc-forged-abc234"}
	old.Defaults()
	must(t, os.CreateService(ctx, old))
	if !core.ValidServiceDNSLabel(old.DNSLabel) || !strings.HasPrefix(old.DNSLabel, "svc-"+a.org.Slug+"-") {
		t.Fatalf("wrong org slug: %q", old.DNSLabel)
	}
	original := old.DNSLabel
	old.Name, old.DNSLabel = "new", "svc-bravo-abc234"
	must(t, os.UpdateService(ctx, old))
	got, err := os.Service(ctx, old.ID)
	must(t, err)
	if got.DNSLabel != original {
		t.Fatal("service update replaced DNS identity")
	}
	if _, err := db.Org(b.org.ID).Service(ctx, old.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross-tenant read")
	}
	if err := db.Org(b.org.ID).UpdateService(ctx, old); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross-tenant update")
	}
	_, err = db.db.Exec(`UPDATE services SET dns_label='svc-other-abc234' WHERE org_id=? AND id=?`, a.org.ID, old.ID)
	if err == nil {
		t.Fatal("database allowed mutation")
	}
	if db.pg {
		return // the legacy-migration half rewrites the SQLite schema
	}
	// Re-run a real migration over old services and keep every identifier/reference unchanged.
	_, err = db.db.Exec(`DROP TRIGGER services_dns_label_immutable; DROP INDEX services_dns_label; ALTER TABLE services DROP COLUMN dns_label; ALTER TABLE instances DROP COLUMN service_dns_label; ALTER TABLE nodes DROP COLUMN short_service_dns; DELETE FROM schema_migrations WHERE version='0046_service_dns'`)
	must(t, err)
	must(t, db.migrate(ctx))
	got, err = os.Service(ctx, old.ID)
	must(t, err)
	if got.ID != old.ID || got.ProjectID != old.ProjectID || !strings.HasPrefix(got.DNSLabel, "svc-"+a.org.Slug+"-") {
		t.Fatalf("bad legacy migration: %+v", got)
	}
	label := got.DNSLabel
	must(t, db.migrate(ctx))
	got, err = os.Service(ctx, old.ID)
	must(t, err)
	if got.DNSLabel != label {
		t.Fatal("reopen changed identity")
	}
	for _, g := range []*graph{a, b} {
		s, err := db.Org(g.org.ID).Service(ctx, g.service.ID)
		must(t, err)
		if !strings.HasPrefix(s.DNSLabel, "svc-"+g.org.Slug+"-") {
			t.Fatalf("organization slug not used: %s", s.DNSLabel)
		}
	}
	rows, err := db.db.Query(`PRAGMA foreign_key_check`)
	must(t, err)
	defer rows.Close()
	if rows.Next() {
		t.Fatal("migration broke references")
	}
}
