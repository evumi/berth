package certs

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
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
	id, err := m.SaveDNSProvider(ctx, "org1", p.ID, "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "secret-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "org1", p.ID, id, []string{"*.evumi.example.com", "*.evumi.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err = m.Sync(ctx); err == nil {
		t.Fatal("expected route confirmation failure")
	}
	c, _ := st.Org("org1").ProjectHTTPS(ctx, p.ID)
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
	c, _ = st.Org("org1").ProjectHTTPS(ctx, p.ID)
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
	c, _ = st.Org("org1").ProjectHTTPS(ctx, p.ID)
	if c.Requests[0].Status != "failed" || strings.Contains(c.Requests[0].Error, "secret-test-token") {
		t.Fatalf("%+v", c.Requests)
	}
	certs, _ := st.System().Certificates(ctx)
	if core.SelectCertificate(certs, "org1", p.ID, d.Hostname, now) == nil {
		t.Fatal("valid renewal fallback lost")
	}
	if _, err = m.SaveDNSProvider(ctx, "other", p.ID, id, "DNS", DNSCredentials{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross-tenant provider update")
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
	provider, err := m.SaveDNSProvider(ctx, "org", p.ID, "", "Project DNS", DNSCredentials{Kind: "cloudflare", Token: "fixture-project-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "org", p.ID, provider, []string{"*.customer.example.net"}); err != nil {
		t.Fatal(err)
	}
	plans, remaining, err := m.projectPlans(ctx, []core.Domain{d}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || len(plans[0].domains) != 1 || len(remaining) != 0 || plans[0].orgID != "org" || plans[0].projectID != p.ID {
		t.Fatalf("custom endpoint did not join project order: plans=%+v remaining=%+v", plans, remaining)
	}
	d.StorageCustom = false
	plans, remaining, err = m.projectPlans(ctx, []core.Domain{d}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || len(plans[0].domains) != 0 || len(remaining) != 1 {
		t.Fatalf("legacy endpoint joined project order: plans=%+v remaining=%+v", plans, remaining)
	}
}
