package certs

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
	"strings"
	"testing"
	"time"
)

func (k fakeKeys) SealOrgSecret(ctx context.Context, org, purpose, id string, b []byte) ([]byte, []byte, error) {
	return k.SealCertKey(org+purpose+id, b)
}
func (k fakeKeys) OpenOrgSecret(ctx context.Context, org, purpose, id string, b, n []byte) ([]byte, error) {
	return k.OpenCertKey(org+purpose+id, b, n)
}
func (f *fakeIssuer) ObtainDNS(ctx context.Context, names []string, creds DNSCredentials) ([]byte, []byte, error) {
	return f.Obtain(ctx, names, true)
}

type failingRoutes struct{ fail bool }

func (r *failingRoutes) RefreshRoutes(context.Context) error {
	if r.fail {
		return errors.New("ingress offline")
	}
	return nil
}
func TestProjectWildcardLifecycle(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	p := &core.Project{ID: "p", Name: "App", Slug: "app"}
	env, err := st.Org("org1").CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "s", ProjectID: p.ID}
	if err = st.Org("org1").CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	d := &core.Domain{ID: "d", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "web.evumi.example.com", CertStatus: "pending"}
	if err = st.Org("org1").CreateDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	iss := &fakeIssuer{now: func() time.Time { return now }, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	routes := &failingRoutes{fail: true}
	m := NewWithIssuer(Config{Now: func() time.Time { return now }}, st, fakeKeys{}, routes, iss)
	id, err := m.SaveDNSProvider(ctx, "org1", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "secret-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificatesWithProject(ctx, "org1", p.ID, id, []string{"*.evumi.example.com", "*.evumi.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err = m.Sync(ctx); err == nil {
		t.Fatal("expected route confirmation failure")
	}
	c, _ := st.Org("org1").OrgHTTPS(ctx)
	if len(c.Requests) != 1 || c.Requests[0].Status != "deploying" {
		t.Fatalf("%+v", c.Requests)
	}
	calls := iss.takeCalls()
	if len(calls) != 1 || calls[0] != "*.evumi.example.com|dns" {
		t.Fatalf("redundant leaf order: %v", calls)
	}
	routes.fail = false
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ = st.Org("org1").OrgHTTPS(ctx)
	if c.Requests[0].Status != "issued" {
		t.Fatalf("%+v", c.Requests)
	}
	ds, _ := st.Org("org1").Domains(ctx, svc.ID, env.ID)
	if ds[0].CertStatus != "issued" {
		t.Fatal(ds)
	}
	// A renewal failure preserves the still-valid certificate and remains visible after reload.
	now = now.Add(70 * 24 * time.Hour)
	iss.fail["*.evumi.example.com"] = errors.New("provider echoed secret-test-token")
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ = st.Org("org1").OrgHTTPS(ctx)
	if c.Requests[0].Status != "failed" || strings.Contains(c.Requests[0].Error, "secret-test-token") {
		t.Fatalf("%+v", c.Requests)
	}
	certs, _ := st.System().Certificates(ctx)
	if core.SelectCertificate(certs, "org1", p.ID, d.Hostname, now) == nil {
		t.Fatal("valid renewal fallback lost")
	}
	if _, err = m.SaveDNSProvider(ctx, "other", id, "DNS", DNSCredentials{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross-org provider update")
	}
}
func TestCertificateNameValidation(t *testing.T) {
	for _, s := range []string{"*.com", "localhost", "*.*.example.com", "https://example.com", "a/b.example.com", "example.com:443"} {
		if _, err := NormalizeCertificateName(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{"*.Evumi.Example.com.", "example.com"} {
		if _, err := NormalizeCertificateName(s); err != nil {
			t.Errorf("rejected %q: %v", s, err)
		}
	}
}

func TestCustomStorageEndpointUsesProjectCertificateRequest(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	p := &core.Project{ID: "storage-project", Name: "Storage", Slug: "storage"}
	env, err := st.Org("org").CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "storage-service", ProjectID: p.ID}
	if err := st.Org("org").CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	d := core.Domain{ID: "custom-storage", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID,
		Hostname: "s3.customer.example.net", StorageEndpoint: true, StorageCustom: true}
	now := time.Now()
	iss := &fakeIssuer{now: func() time.Time { return now }, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com", Now: func() time.Time { return now }}, st, fakeKeys{}, &failingRoutes{}, iss)
	provider, err := m.SaveDNSProvider(ctx, "org", "", "Project DNS", DNSCredentials{Kind: "cloudflare", Token: "fixture-project-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificatesWithProject(ctx, "org", p.ID, provider, []string{"*.customer.example.net"}); err != nil {
		t.Fatal(err)
	}
	plans, remaining, err := m.orgPlans(ctx, []core.Domain{d}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || len(plans[0].domains) != 1 || len(remaining) != 0 || plans[0].orgID != "org" {
		t.Fatalf("custom endpoint did not join org order: plans=%+v remaining=%+v", plans, remaining)
	}
	d.StorageCustom = false
	plans, remaining, err = m.orgPlans(ctx, []core.Domain{d}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || len(plans[0].domains) != 0 || len(remaining) != 1 {
		t.Fatalf("legacy endpoint joined project order: plans=%+v remaining=%+v", plans, remaining)
	}
}

// A shared platform provider's token proves platform control of the zone, not tenant control
// of the name: an org may only request a certificate through it for a name it already owns
// (checkSharedNameOwned existed but was never called - a fix). The org's own provider keeps
// no such restriction.
func TestSharedProviderRequiresOwnedName(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com"}, st, fakeKeys{}, nil, &fakeIssuer{})
	platformProvider, err := m.SaveDNSProvider(ctx, "", "", "Shared", DNSCredentials{Kind: "cloudflare", Token: "platform-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.SetProviderShares(ctx, platformProvider, []string{"org1"}); err != nil {
		t.Fatal(err)
	}
	// org1 does not own custom.example.net; the shared provider must not sign it.
	var notOwned ErrSharedNameNotOwned
	if err = m.RequestCertificates(ctx, "org1", platformProvider, []string{"custom.example.net"}); !errors.As(err, &notOwned) {
		t.Fatalf("unowned name accepted via shared provider: %v", err)
	}
	// A different org cannot use a provider that was never shared to it, at all.
	if err = m.RequestCertificates(ctx, "org2", platformProvider, []string{"custom.example.net"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("provider usable by an org it was not shared to: %v", err)
	}
	// Once org1 owns the domain (a real, non-generated domain row), the shared provider works.
	if err = st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d", ServiceID: "s", EnvironmentID: "e", Hostname: "custom.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "org1", platformProvider, []string{"custom.example.net"}); err != nil {
		t.Fatalf("owned name rejected via shared provider: %v", err)
	}
	cfg, _ := st.Org("org1").OrgHTTPS(ctx)
	if len(cfg.Requests) != 1 || cfg.Requests[0].ProviderID != platformProvider {
		t.Fatalf("shared provider request not recorded: %+v", cfg.Requests)
	}
	// A one-level wildcard parent of an owned domain is also accepted.
	if err = m.RequestCertificates(ctx, "org1", platformProvider, []string{"*.example.net"}); err != nil {
		t.Fatalf("wildcard parent of owned domain rejected via shared provider: %v", err)
	}
}

// MergeLegacyProviders must not clear LegacyProjectID on the provider it keeps: the ciphertext
// is still sealed under the old AAD, and this pass has no way to re-seal it (no secrets.Box at
// migration time, per the design doc). Clearing the marker without re-sealing permanently
// orphans the credential - a bug the previous implementation had (it cleared it
// unconditionally after every pass).
func TestMergeLegacyProvidersKeepsCredentialsDecryptable(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	keys := fakeKeys{}
	raw, err := json.Marshal(DNSCredentials{Kind: "cloudflare", Token: "dup-token"})
	if err != nil {
		t.Fatal(err)
	}
	seal := func(legacyProjectID, id string) ([]byte, []byte) {
		c, n, err := keys.SealOrgSecret(ctx, "org1", "dns-provider", legacyProjectID+"/"+id, raw)
		if err != nil {
			t.Fatal(err)
		}
		return c, n
	}
	c1, n1 := seal("proj_a", "dns_old")
	c2, n2 := seal("proj_b", "dns_new")
	cfg := &store.HTTPSConfig{OrgID: "org1", Providers: []store.DNSProvider{
		{ID: "dns_old", Name: "Old", Kind: "cloudflare", Cipher: c1, Nonce: n1, LegacyProjectID: "proj_a", UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "dns_new", Name: "New", Kind: "cloudflare", Cipher: c2, Nonce: n2, LegacyProjectID: "proj_b", UpdatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)},
	}, Requests: []store.CertificateRequest{{ID: "crtproj_x", ProviderID: "dns_new", Name: "x.example.com"}}}
	if err := st.Org("org1").PutOrgHTTPS(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	m := NewWithIssuer(Config{}, st, keys, nil, &fakeIssuer{})
	if err := m.MergeLegacyProviders(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := st.Org("org1").OrgHTTPS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Providers) != 1 || got.Providers[0].ID != "dns_old" {
		t.Fatalf("merge did not keep the earliest provider: %+v", got.Providers)
	}
	if got.Requests[0].ProviderID != "dns_old" {
		t.Fatalf("request not redirected to the kept provider: %+v", got.Requests)
	}
	creds, err := m.providerCredentials(ctx, "org1", "dns_old")
	if err != nil || creds.Token != "dup-token" {
		t.Fatalf("surviving provider undecryptable after merge: %v %+v", err, creds)
	}
	// Idempotent: a second pass makes no further changes.
	if err := m.MergeLegacyProviders(ctx); err != nil {
		t.Fatal(err)
	}
	got2, err := st.Org("org1").OrgHTTPS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got2.Providers) != 1 || got2.Providers[0].ID != "dns_old" {
		t.Fatalf("second merge changed state: %+v", got2.Providers)
	}
	creds2, err := m.providerCredentials(ctx, "org1", "dns_old")
	if err != nil || creds2.Token != "dup-token" {
		t.Fatalf("credentials broke on the second pass: %v %+v", err, creds2)
	}
}

// MergeLegacyProviders must keep the provider with the earlier UpdatedAt and delete the newer
// duplicate (docs/DNS-PROVIDERS-AND-DB-TLS.md §3.1: "保留 UpdatedAt 最早的"), regardless of
// which one it happens to encounter first while scanning c.Providers - the grouping loop's
// comment used to claim the opposite of what the comparison actually did (it was always
// correct; only the comment was backwards). Put the newer provider first in the stored list, so
// a comparison that kept "whichever comes first" or "whichever is newer" would both keep the
// wrong one here and this test would catch it.
func TestMergeLegacyProvidersKeepsEarliestRegardlessOfOrder(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	keys := fakeKeys{}
	raw, err := json.Marshal(DNSCredentials{Kind: "cloudflare", Token: "dup-token-2"})
	if err != nil {
		t.Fatal(err)
	}
	seal := func(id string) ([]byte, []byte) {
		c, n, err := keys.SealOrgSecret(ctx, "org2", "dns-provider", "projx/"+id, raw)
		if err != nil {
			t.Fatal(err)
		}
		return c, n
	}
	cNew, nNew := seal("dns_newer")
	cOld, nOld := seal("dns_earlier")
	cfg := &store.HTTPSConfig{OrgID: "org2", Providers: []store.DNSProvider{
		// The newer one listed first: a naive "first one wins" or "keep the later UpdatedAt"
		// comparison would wrongly keep this one.
		{ID: "dns_newer", Name: "Newer", Kind: "cloudflare", Cipher: cNew, Nonce: nNew, LegacyProjectID: "projx", UpdatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "dns_earlier", Name: "Earlier", Kind: "cloudflare", Cipher: cOld, Nonce: nOld, LegacyProjectID: "projx", UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	}, Requests: []store.CertificateRequest{{ID: "crtprojx_y", ProviderID: "dns_newer", Name: "y.example.com"}}}
	if err := st.Org("org2").PutOrgHTTPS(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	m := NewWithIssuer(Config{}, st, keys, nil, &fakeIssuer{})
	if err := m.MergeLegacyProviders(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := st.Org("org2").OrgHTTPS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Providers) != 1 || got.Providers[0].ID != "dns_earlier" {
		t.Fatalf("merge kept the newer duplicate instead of the earlier one: %+v", got.Providers)
	}
	if got.Requests[0].ProviderID != "dns_earlier" {
		t.Fatalf("request not redirected to the kept (earlier) provider: %+v", got.Requests)
	}
}

// §3.2: revoking a shared platform provider must not silently let an org's already-issued
// certificate expire. New requests (and explicit retries) still require the provider to be
// shared; Sync's own renewal keeps using the platform provider's credentials directly and
// marks the request shared_revoked - even on success, since success is exactly when the
// normal flow would otherwise clear the error field. Re-sharing clears the marker again.
func TestSharedProviderRevokedKeepsRenewing(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Now()
	clk := func() time.Time { return now }
	iss := &fakeIssuer{now: clk, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	m := NewWithIssuer(Config{Now: clk}, st, fakeKeys{}, &countRoutes{}, iss)

	platformProvider, err := m.SaveDNSProvider(ctx, "", "", "Shared", DNSCredentials{Kind: "cloudflare", Token: "platform-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.SetProviderShares(ctx, platformProvider, []string{"org1"}); err != nil {
		t.Fatal(err)
	}
	if err = st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d1", ServiceID: "s", EnvironmentID: "e", Hostname: "custom.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "org1", platformProvider, []string{"custom.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	reqByName := func() map[string]store.CertificateRequest {
		cfg, _ := st.Org("org1").OrgHTTPS(ctx)
		out := map[string]store.CertificateRequest{}
		for _, r := range cfg.Requests {
			out[r.Name] = r
		}
		return out
	}
	if r := reqByName()["custom.example.net"]; r.Status != "issued" || r.Error != "" {
		t.Fatalf("first issuance = %+v", r)
	}
	firstCert, _ := m.st.System().Certificates(ctx)
	firstNotAfter := time.Time{}
	for _, c := range firstCert {
		if c.ID == CertID("custom.example.net") {
			firstNotAfter = c.NotAfter
		}
	}
	if firstNotAfter.IsZero() {
		t.Fatal("first certificate not stored")
	}

	// Revoke sharing.
	if err = m.SetProviderShares(ctx, platformProvider, []string{}); err != nil {
		t.Fatal(err)
	}

	// A brand new request now follows the strict (new-request) rule and is rejected, even
	// though org1 owns the name.
	if err = st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d2", ServiceID: "s", EnvironmentID: "e", Hostname: "other.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "org1", platformProvider, []string{"other.example.net"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("new request after revoke = %v, want core.ErrNotFound", err)
	}
	// An explicit retry of the (still issued, not failed) existing request would also be
	// rejected by the same strict rule - force it into "failed" first to exercise that path.
	cfg, _ := st.Org("org1").OrgHTTPS(ctx)
	var reqID string
	for _, r := range cfg.Requests {
		if r.Name == "custom.example.net" {
			reqID = r.ID
		}
	}
	if err = m.requestState(ctx, "org1", reqID, "failed", "forced for test", time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	if err = m.RetryCertificate(ctx, "org1", reqID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("retry after revoke = %v, want core.ErrNotFound", err)
	}
	// Put it back so Sync's own renewal (not a user retry) is what we observe below.
	if err = m.requestState(ctx, "org1", reqID, "issued", "", time.Time{}, false); err != nil {
		t.Fatal(err)
	}

	// Advance past RenewAfter (2/3 of 90 days) and Sync again: the renewal must still succeed,
	// using the platform provider's own credentials, and the request is marked shared_revoked
	// even though it just renewed successfully.
	now = now.Add(61 * 24 * time.Hour)
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	r := reqByName()["custom.example.net"]
	if r.Status != "issued" || r.Error != sharedRevokedError {
		t.Fatalf("renewal after revoke = %+v, want issued/shared_revoked", r)
	}
	certsAfter, _ := st.System().Certificates(ctx)
	for _, c := range certsAfter {
		if c.ID == CertID("custom.example.net") && !c.NotAfter.After(firstNotAfter) {
			t.Fatalf("certificate did not actually renew: %+v", c)
		}
	}

	// Re-sharing clears the marker immediately, without waiting for another renewal.
	if err = m.SetProviderShares(ctx, platformProvider, []string{"org1"}); err != nil {
		t.Fatal(err)
	}
	if r := reqByName()["custom.example.net"]; r.Error != "" {
		t.Fatalf("shared_revoked not cleared after re-share: %+v", r)
	}
}
