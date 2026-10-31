package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Regression: UpsertCertificate and Certificates dropped the purpose column, so the platform's
// *.db.<base> certificate read back as an ordinary routing certificate and DBCertificate never
// found it. Insert, conflict update and a reopened database must all keep Purpose.
func TestCertificatePurposeSurvivesUpsertAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "berth.db")
	db, err := Open(path)
	must(t, err)
	at := time.Now().UTC().Truncate(time.Second)
	dbCert := &core.Certificate{ID: "crtproj_db", Domains: []string{"*.db.example.com"}, CertPEM: []byte("C1"), KeyCipher: []byte("k"), KeyNonce: []byte("n"), NotAfter: at.Add(time.Hour), RenewAfter: at.Add(time.Minute), DNSManaged: true, Purpose: "db-external"}
	routing := &core.Certificate{ID: "crt_web", Domains: []string{"web.example.com"}, CertPEM: []byte("W"), KeyCipher: []byte("k"), KeyNonce: []byte("n"), NotAfter: at.Add(time.Hour)}
	must(t, db.System().UpsertCertificate(ctx, dbCert))
	must(t, db.System().UpsertCertificate(ctx, routing))

	purposes := func(db *DB) map[string]string {
		t.Helper()
		cs, err := db.System().Certificates(ctx)
		must(t, err)
		out := map[string]string{}
		for _, c := range cs {
			out[c.ID] = c.Purpose
		}
		return out
	}
	if got := purposes(db); got["crtproj_db"] != "db-external" || got["crt_web"] != "" {
		t.Fatalf("after insert: %v", got)
	}

	// A renewal goes through ON CONFLICT: the new purpose must be written, not kept stale.
	renewed := *dbCert
	renewed.CertPEM, renewed.NotAfter = []byte("C2"), at.Add(2*time.Hour)
	must(t, db.System().UpsertCertificate(ctx, &renewed))
	cleared := *routing
	cleared.Purpose = ""
	must(t, db.System().UpsertCertificate(ctx, &cleared))
	if got := purposes(db); got["crtproj_db"] != "db-external" || got["crt_web"] != "" {
		t.Fatalf("after update: %v", got)
	}
	must(t, db.Close())

	db, err = Open(path)
	must(t, err)
	defer db.Close()
	if got := purposes(db); got["crtproj_db"] != "db-external" || got["crt_web"] != "" {
		t.Fatalf("after reopen: %v", got)
	}
	cs, err := db.System().Certificates(ctx)
	must(t, err)
	for _, c := range cs {
		if c.ID == "crtproj_db" && (string(c.CertPEM) != "C2" || !c.DNSManaged || !c.NotAfter.Equal(at.Add(2*time.Hour))) {
			t.Fatalf("renewal not persisted: %+v", c)
		}
	}
}
