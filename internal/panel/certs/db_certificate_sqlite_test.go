package certs

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// The memstore keeps whole structs, so the db_certificate tests built on it could not see the
// SQLite store dropping Purpose. These run the same flow against a real database file.

func dbSQLiteManager(t *testing.T, db *sqlite.DB, now func() time.Time, hook func(context.Context, core.Certificate) error) (*Manager, *fakeIssuer) {
	t.Helper()
	iss := &fakeIssuer{dns: true, fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: now}
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com", Now: now, OnDBCertificate: hook}, db, fakeKeys{}, &countRoutes{}, iss)
	return m, iss
}

func platformDBRequestID(t *testing.T, db *sqlite.DB) string {
	t.Helper()
	cfg, err := db.System().PlatformHTTPS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cfg.Requests {
		if r.Name == "*.db.apps.example.com" {
			return r.ID
		}
	}
	t.Fatalf("no *.db request: %+v", cfg.Requests)
	return ""
}

// Issuance -> SQLite -> DBCertificate, across a panel restart and a renewal.
func TestDBCertificateIssuedThroughSQLite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "berth.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	clock := func() time.Time { return now }
	m, _ := dbSQLiteManager(t, db, clock, nil)
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "fixture-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	if err := m.SetDBCertificate(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cert, key, err := m.DBCertificate(ctx)
	if err != nil || len(key) == 0 || cert.ID != platformDBRequestID(t, db) {
		t.Fatalf("DBCertificate() after issuance = %+v, %v", cert, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, iss2 := dbSQLiteManager(t, db, clock, nil)
	if _, _, err := m.DBCertificate(ctx); err != nil {
		t.Fatalf("DBCertificate() after reopen: %v", err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := iss2.takeCalls(); len(calls) != 0 {
		t.Fatalf("a valid certificate was ordered again: %v", calls)
	}

	now = now.Add(70 * 24 * time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	renewed, _, err := m.DBCertificate(ctx)
	if err != nil || !renewed.NotAfter.After(cert.NotAfter) {
		t.Fatalf("renewal lost the purpose: %+v, %v", renewed, err)
	}
}

// Certificates saved before the fix have purpose ”. Sync restores it from the platform's own
// *.db request (same id, platform owner, the one name), without a new order, and leaves a
// tenant certificate and a routing certificate for the same name untouched.
func TestDBCertificateLegacyPurposeRepair(t *testing.T) {
	ctx := context.Background()
	db := openSharedNameTestDB(t)
	now := time.Now()
	clock := func() time.Time { return now }
	var hooks []core.Certificate
	m, iss := dbSQLiteManager(t, db, clock, func(_ context.Context, c core.Certificate) error {
		hooks = append(hooks, c)
		return nil
	})
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "fixture-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	if err := m.SetDBCertificate(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	id := platformDBRequestID(t, db)
	iss.takeCalls()
	hooks = nil

	owner := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	org := &core.Org{Slug: "tenant", Name: "Tenant"}
	if err := db.System().CreateOrg(ctx, org, owner.ID, &core.OrgKey{WrappedDEK: []byte("w"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}

	cs, err := db.System().Certificates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var issued core.Certificate
	for _, c := range cs {
		if c.ID == id {
			issued = c
		}
	}
	// What a pre-fix panel left behind: the issued platform row with an empty purpose, plus
	// a tenant certificate and a legacy routing certificate carrying the same name.
	legacy := issued
	legacy.Purpose = ""
	tenant := issued
	tenant.ID, tenant.OrgID, tenant.Purpose = "crtproj_tenant", org.ID, ""
	routing := issued
	routing.ID, routing.Purpose, routing.DNSManaged = CertID("*.db.apps.example.com"), "", false
	for _, c := range []core.Certificate{legacy, tenant, routing} {
		c := c
		if err := db.System().UpsertCertificate(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := m.DBCertificate(ctx); err == nil {
		t.Fatal("fixture: legacy row must not be usable before the repair")
	}

	for i := 0; i < 2; i++ { // idempotent
		if err := m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := m.DBCertificate(ctx)
	if err != nil || got.ID != id {
		t.Fatalf("DBCertificate() after repair = %+v, %v", got, err)
	}
	if calls := iss.takeCalls(); len(calls) != 0 {
		t.Fatalf("repair ordered a new certificate: %v", calls)
	}
	if len(hooks) != 1 || hooks[0].ID != id {
		t.Fatalf("OnDBCertificate after repair: %+v", hooks)
	}
	cs, err = db.System().Certificates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		want := ""
		if c.ID == id {
			want = "db-external"
		}
		if c.Purpose != want {
			t.Fatalf("certificate %s (org %q) purpose = %q, want %q", c.ID, c.OrgID, c.Purpose, want)
		}
	}
}

// A row that carries the request id but not the platform owner (or not exactly its name) is
// not the platform's certificate and stays as it is.
func TestDBCertificateRepairRequiresOwnership(t *testing.T) {
	ctx := context.Background()
	db := openSharedNameTestDB(t)
	now := time.Now()
	m, iss := dbSQLiteManager(t, db, func() time.Time { return now }, nil)
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "fixture-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	if err := m.SetDBCertificate(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	id := platformDBRequestID(t, db)
	cs, _ := db.System().Certificates(ctx)
	for _, mutate := range []func(*core.Certificate){
		func(c *core.Certificate) { c.ProjectID = "prj_other" },
		func(c *core.Certificate) { c.Domains = []string{"*.db.apps.example.com", "evil.example.net"} },
	} {
		for _, c := range cs {
			if c.ID != id {
				continue
			}
			c.Purpose = ""
			mutate(&c)
			if err := db.System().UpsertCertificate(ctx, &c); err != nil {
				t.Fatal(err)
			}
		}
		iss.takeCalls()
		m.repairPurposes(ctx, m.mustPlans(t, ctx), certsByID(t, db))
		if _, _, err := m.DBCertificate(ctx); err == nil {
			t.Fatal("a row with the wrong owner or names was promoted")
		}
	}
}

func (m *Manager) mustPlans(t *testing.T, ctx context.Context) []plan {
	t.Helper()
	cs, err := m.st.System().Certificates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ps, _, err := m.orgPlans(ctx, nil, cs)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func certsByID(t *testing.T, db *sqlite.DB) map[string]core.Certificate {
	t.Helper()
	cs, err := db.System().Certificates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]core.Certificate{}
	for _, c := range cs {
		out[c.ID] = c
	}
	return out
}
