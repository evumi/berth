package certs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// dbTestManager wires a platform default DNS provider and a DNS-01 capable fake issuer, the
// minimum ensurePlatformRequests needs to ever consider the *.db.<BaseDomain> certificate.
func dbTestManager(t *testing.T, cfg Config) (*Manager, *fakeIssuer, *memstore.Store, string) {
	t.Helper()
	st := memstore.New()
	cfg.BaseDomain = "apps.example.com"
	if cfg.Now == nil {
		now := time.Now()
		cfg.Now = func() time.Time { return now }
	}
	iss := &fakeIssuer{dns: true, fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: cfg.Now}
	m := NewWithIssuer(cfg, st, fakeKeys{}, &countRoutes{}, iss)
	provider, err := m.SaveDNSProvider(context.Background(), "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "fixture-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(context.Background(), provider); err != nil {
		t.Fatal(err)
	}
	return m, iss, st, provider
}

// ensurePlatformRequests creates the *.db.<base> request when either the admin's explicit
// toggle or DBCertificateNeeded says so, using the default provider; neither being true never
// creates one, and an existing request is never removed when both later turn false.
func TestEnsurePlatformRequestsForDB(t *testing.T) {
	ctx := context.Background()
	name := "*.db.apps.example.com"

	t.Run("explicit toggle", func(t *testing.T) {
		m, _, st, provider := dbTestManager(t, Config{})
		if err := m.SetDBCertificate(ctx, true); err != nil {
			t.Fatal(err)
		}
		if err := m.ensurePlatformRequests(ctx, nil); err != nil {
			t.Fatal(err)
		}
		cfg, _ := st.System().PlatformHTTPS(ctx)
		if len(cfg.Requests) != 1 || cfg.Requests[0].Name != name || cfg.Requests[0].ProviderID != provider {
			t.Fatalf("requests = %+v", cfg.Requests)
		}
	})

	t.Run("DBCertificateNeeded callback", func(t *testing.T) {
		needed := true
		m, _, st, provider := dbTestManager(t, Config{DBCertificateNeeded: func(context.Context) bool { return needed }})
		if err := m.ensurePlatformRequests(ctx, nil); err != nil {
			t.Fatal(err)
		}
		cfg, _ := st.System().PlatformHTTPS(ctx)
		if len(cfg.Requests) != 1 || cfg.Requests[0].Name != name || cfg.Requests[0].ProviderID != provider {
			t.Fatalf("requests = %+v", cfg.Requests)
		}
		// Once issued, turning the callback off never removes the existing request.
		needed = false
		if err := m.ensurePlatformRequests(ctx, nil); err != nil {
			t.Fatal(err)
		}
		cfg, _ = st.System().PlatformHTTPS(ctx)
		if len(cfg.Requests) != 1 {
			t.Fatalf("existing *.db request removed: %+v", cfg.Requests)
		}
	})

	t.Run("neither set", func(t *testing.T) {
		m, _, st, _ := dbTestManager(t, Config{})
		if err := m.ensurePlatformRequests(ctx, nil); err != nil {
			t.Fatal(err)
		}
		cfg, _ := st.System().PlatformHTTPS(ctx)
		if len(cfg.Requests) != 0 {
			t.Fatalf("requests created without any toggle: %+v", cfg.Requests)
		}
	})
}

// Issuing the *.db.<base> certificate stamps Purpose == "db-external" and calls
// Config.OnDBCertificate; a renewal calls it again. DBCertificate() returns the latest valid
// one and ErrNotFound when none is valid.
func TestDBCertificatePurposeHookAndAccessor(t *testing.T) {
	ctx := context.Background()
	var hookCalls []core.Certificate
	hookErr := error(nil)
	m, iss, st, _ := dbTestManager(t, Config{OnDBCertificate: func(_ context.Context, c core.Certificate) error {
		hookCalls = append(hookCalls, c)
		return hookErr
	}})
	if err := m.SetDBCertificate(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(hookCalls) != 1 || hookCalls[0].Purpose != "db-external" {
		t.Fatalf("hook calls = %+v", hookCalls)
	}
	cs, _ := st.System().Certificates(ctx)
	var dbCert *core.Certificate
	for i := range cs {
		if cs[i].Purpose == "db-external" {
			dbCert = &cs[i]
		}
	}
	if dbCert == nil || len(dbCert.Domains) != 1 || dbCert.Domains[0] != "*.db.apps.example.com" {
		t.Fatalf("db certificate = %+v", dbCert)
	}
	cert, key, err := m.DBCertificate(ctx)
	if err != nil || cert.ID != dbCert.ID || len(key) == 0 {
		t.Fatalf("DBCertificate() = %v %v %v", cert, key, err)
	}

	// A hook failure is only logged; issuance still succeeds.
	hookErr = errors.New("proxy unreachable")
	clk := iss.now
	iss.now = func() time.Time { return clk().Add(70 * 24 * time.Hour) }
	m.cfg.Now = iss.now
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(hookCalls) != 2 {
		t.Fatalf("hook not called again on renewal: %d calls", len(hookCalls))
	}
	if _, _, err := m.DBCertificate(ctx); err != nil {
		t.Fatalf("renewed certificate not retrievable: %v", err)
	}
}

// DBCertificate() picks the certificate with the latest NotAfter among any carrying
// Purpose == "db-external", ignores an expired one, and reports core.ErrNotFound when none is
// current.
func TestDBCertificateAccessorPicksLatestValid(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Now()
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com", Now: func() time.Time { return now }}, st, fakeKeys{}, nil, &fakeIssuer{})
	if _, _, err := m.DBCertificate(ctx); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("no certificate: got %v", err)
	}
	expired := &core.Certificate{ID: "crt_db_old", Purpose: "db-external", Domains: []string{"*.db.apps.example.com"}, CertPEM: []byte("OLD"), KeyCipher: []byte("sealed:crt_db_old:key-old"), KeyNonce: []byte("n"), NotAfter: now.Add(-time.Hour)}
	older := &core.Certificate{ID: "crt_db_mid", Purpose: "db-external", Domains: []string{"*.db.apps.example.com"}, CertPEM: []byte("MID"), KeyCipher: []byte("sealed:crt_db_mid:key-mid"), KeyNonce: []byte("n"), NotAfter: now.Add(time.Hour)}
	latest := &core.Certificate{ID: "crt_db_new", Purpose: "db-external", Domains: []string{"*.db.apps.example.com"}, CertPEM: []byte("NEW"), KeyCipher: []byte("sealed:crt_db_new:key-new"), KeyNonce: []byte("n"), NotAfter: now.Add(2 * time.Hour)}
	routing := &core.Certificate{ID: "crt_routing", Domains: []string{"web.example.com"}, CertPEM: []byte("R"), KeyCipher: []byte("sealed:crt_routing:key-r"), KeyNonce: []byte("n"), NotAfter: now.Add(time.Hour)}
	for _, c := range []*core.Certificate{expired, older, latest, routing} {
		if err := st.System().UpsertCertificate(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	cert, key, err := m.DBCertificate(ctx)
	if err != nil || cert.ID != latest.ID || string(key) != "key-new" {
		t.Fatalf("DBCertificate() = %+v %q %v, want crt_db_new", cert, key, err)
	}
}
