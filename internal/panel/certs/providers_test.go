package certs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestProviderCredentialRotation(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"cloudflare", "alidns", "tencentcloud"} {
		t.Run(kind, func(t *testing.T) {
			st := memstore.New()
			p := &core.Project{ID: "p", Name: "P", Slug: "p"}
			if _, err := st.Org("o").CreateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
			m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
			input := DNSCredentials{Kind: kind, KeyID: "test-key-id", KeySecret: "test-key-secret"}
			if kind == "cloudflare" {
				input.KeyID = ""
				input.KeySecret = ""
				input.Token = "test-token"
			}
			id, err := m.SaveDNSProvider(ctx, "o", "p", "", "DNS", input)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = m.SaveDNSProvider(ctx, "o", "p", id, "Renamed", DNSCredentials{Kind: kind}); err != nil {
				t.Fatal(err)
			}
			got, err := m.providerCredentials(ctx, "o", "p", id)
			if err != nil || got != input {
				t.Fatal("blank edit changed credentials", err)
			}
			if _, _, err := newDNSProvider(ctx, got); err != nil {
				t.Fatal(err)
			}
			if _, err = m.SaveDNSProvider(ctx, "o", "p", id, "DNS", DNSCredentials{Kind: kind, KeyID: "partial"}); !errors.Is(err, core.ErrInvalid) {
				t.Fatal("partial rotation accepted")
			}
			if _, err = m.providerCredentials(ctx, "other", "p", id); !errors.Is(err, core.ErrNotFound) {
				t.Fatal("foreign credentials accessible")
			}
		})
	}
}

func TestPendingWildcardKeepsLeafRenewal(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("o")
	env, err := os.CreateProject(ctx, &core.Project{ID: "p", Name: "P", Slug: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.CreateService(ctx, &core.Service{ID: "s", ProjectID: "p"}); err != nil {
		t.Fatal(err)
	}
	if err = os.CreateDomain(ctx, &core.Domain{ID: "d", ServiceID: "s", EnvironmentID: env.ID, Hostname: "web.example.com"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	iss := &fakeIssuer{now: func() time.Time { return now }, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	m := NewWithIssuer(Config{Now: func() time.Time { return now }}, st, fakeKeys{}, nil, iss)
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	iss.takeCalls()
	id, err := m.SaveDNSProvider(ctx, "o", "p", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "fake-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "o", "p", id, []string{"*.example.com"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(70 * 24 * time.Hour)
	iss.fail["*.example.com"] = errors.New("bad DNS")
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(iss.takeCalls(), ",")
	if !strings.Contains(calls, "web.example.com") || !strings.Contains(calls, "*.example.com|dns") {
		t.Fatal(calls)
	}
	ds, _ := os.Domains(ctx, "s", env.ID)
	if ds[0].CertStatus != "issued" {
		t.Fatal(ds)
	}
	cfg, _ := os.ProjectHTTPS(ctx, "p")
	delete(iss.fail, "*.example.com")
	if err = m.RetryCertificate(ctx, "o", "p", cfg.Requests[0].ID); err != nil {
		t.Fatal(err)
	}
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cs, _ := st.System().Certificates(ctx)
	selected := core.SelectCertificate(cs, "o", "p", "web.example.com", now)
	if selected == nil || selected.ProjectID != "p" {
		t.Fatal("project wildcard did not take over")
	}
	// A later failed exact-name request must not replace the valid wildcard's state.
	if err = m.RequestCertificates(ctx, "o", "p", id, []string{"web.example.com"}); err != nil {
		t.Fatal(err)
	}
	iss.fail["web.example.com"] = errors.New("bad DNS")
	if err = m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	ds, _ = os.Domains(ctx, "s", env.ID)
	if ds[0].CertStatus != "issued" {
		t.Fatal(ds)
	}
}

func TestRecoverInterruptedProjectIssuance(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("o")
	_, err := os.CreateProject(ctx, &core.Project{ID: "p", Slug: "p"})
	if err != nil {
		t.Fatal(err)
	}
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	id, err := m.SaveDNSProvider(ctx, "o", "p", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "fake-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificates(ctx, "o", "p", id, []string{"*.example.com"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := os.ProjectHTTPS(ctx, "p")
	lease := time.Now().Add(15 * time.Minute)
	if err = m.requestState(ctx, "o", "p", cfg.Requests[0].ID, "issuing", "", lease, true); err != nil {
		t.Fatal(err)
	}
	if err = m.recoverProjectIssuance(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, _ = os.ProjectHTTPS(ctx, "p")
	if cfg.Requests[0].Status != "failed" || !cfg.Requests[0].RetryAt.Equal(lease) {
		t.Fatal(cfg.Requests)
	}
}
