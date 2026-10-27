package certs

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"testing"
	"time"
)

func TestPlatformPreviewCertificatesAreSeparate(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	p := &core.Project{ID: "p", Slug: "app", Name: "App"}
	env, err := st.Org("org").CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	s := &core.Service{ID: "s", ProjectID: p.ID}
	if err = st.Org("org").CreateService(ctx, s); err != nil {
		t.Fatal(err)
	}
	d := &core.Domain{ID: "d", ServiceID: s.ID, EnvironmentID: env.ID, Generated: true, Hostname: "web-production.evumi.preview.example.com"}
	if err = st.Org("org").CreateDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	issuer := &fakeIssuer{now: func() time.Time { return now }, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	m := NewWithIssuer(Config{BaseDomain: "preview.example.com", Now: func() time.Time { return now }}, st, fakeKeys{}, &failingRoutes{}, issuer)
	projectProvider, err := m.SaveDNSProvider(ctx, "org", p.ID, "", "Project", DNSCredentials{Kind: "alidns", KeyID: "fixture", KeySecret: "project-key"})
	if err != nil {
		t.Fatal(err)
	}
	platformProvider, err := m.SaveDNSProvider(ctx, "", "", "", "Platform", DNSCredentials{Kind: "tencentcloud", KeyID: "fixture", KeySecret: "platform-key"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.providerCredentials(ctx, "org", p.ID, platformProvider); err == nil {
		t.Fatal("platform credentials reached project")
	}
	if _, err = m.providerCredentials(ctx, "", "", projectProvider); err == nil {
		t.Fatal("project credentials reached platform")
	}
	for _, name := range []string{"*.evumi.preview.example.com", "preview.example.com", "*.example.com"} {
		if err = m.RequestCertificates(ctx, "org", p.ID, projectProvider, []string{name}); err == nil {
			t.Fatalf("project accepted platform namespace: %s", name)
		}
	}
	if err = m.RequestCertificates(ctx, "", "", platformProvider, []string{"*.custom.example.net"}); err == nil {
		t.Fatal("platform accepted custom domain")
	}
	if err = m.SetPlatformDNSProvider(ctx, platformProvider); err != nil {
		t.Fatal(err)
	}
	// A working legacy leaf stays available until the wildcard has been issued.
	leaf, key, err := issuer.Obtain(ctx, []string{d.Hostname}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.saveCertificate(ctx, CertID(d.Hostname), "", "", []string{d.Hostname}, leaf, key); err != nil {
		t.Fatal(err)
	}
	issuer.takeCalls()
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	platform, err := st.System().PlatformHTTPS(ctx)
	if err != nil || len(platform.Requests) != 1 || platform.Requests[0].Name != "*.evumi.preview.example.com" || platform.Requests[0].Status != "issued" {
		t.Fatalf("platform requests: %+v %v", platform, err)
	}
	cs, _ := st.System().Certificates(ctx)
	chosen := core.SelectDomainCertificate(cs, *d, p.ID, now)
	if chosen == nil || chosen.ID != platform.Requests[0].ID || chosen.ProjectID != "" || !chosen.DNSManaged {
		t.Fatalf("wildcard did not take over: %+v", chosen)
	}
	project, _ := st.Org("org").ProjectHTTPS(ctx, p.ID)
	if len(project.Requests) != 0 || len(project.Providers) != 1 {
		t.Fatal("platform state mixed into project")
	}
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := issuer.takeCalls(); len(calls) != 1 || calls[0] != "*.evumi.preview.example.com|dns" {
		t.Fatal(calls)
	}
	// An old/mis-scoped tenant certificate must never replace a generated-domain cert.
	cs = append(cs, core.Certificate{ID: "tenant", OrgID: "org", ProjectID: p.ID, Domains: []string{d.Hostname}, CertPEM: leaf, NotAfter: now.Add(100 * 24 * time.Hour), DNSManaged: true})
	if c := core.SelectDomainCertificate(cs, *d, p.ID, now); c == nil || c.ID == "tenant" {
		t.Fatal("tenant certificate selected for platform domain")
	}
}

func TestPlatformAutoRequestsExcludeCustomStorageEndpoints(t *testing.T) {
	ctx := context.Background()
	m, _, st, _, _ := newTestManager(t, true, 0)
	provider, err := m.SaveDNSProvider(ctx, "", "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "fixture-platform-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	domains := []core.Domain{
		{Hostname: "s3-shop-production.acme.apps.example.com", StorageEndpoint: true},
		{Hostname: "s3.customer.apps.example.com", StorageEndpoint: true, StorageCustom: true},
	}
	if err = m.ensurePlatformRequests(ctx, domains); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.System().PlatformHTTPS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Requests) != 1 || cfg.Requests[0].Name != "*.acme.apps.example.com" {
		t.Fatalf("custom endpoint created a platform DNS order: %+v", cfg.Requests)
	}
}
