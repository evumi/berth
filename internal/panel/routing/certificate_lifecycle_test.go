package routing

import (
	"context"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestRegisteredDomainCertificateDoesNotRequireLiveBackend(t *testing.T) {
	in := Input{Now: now,
		Services: map[string]core.Service{"app": {ID: "app", Public: true, Port: 3000}},
		Domains: []core.Domain{
			{ID: "custom", ServiceID: "app", EnvironmentID: "env", Hostname: "app.example.com"},
			{ID: "preview", ServiceID: "app", EnvironmentID: "env", Hostname: "app-prod.team.preview.example.com", Generated: true},
		},
		Certs: []core.Certificate{
			{ID: "custom", Domains: []string{"app.example.com"}, CertPEM: []byte("CUSTOM"), NotAfter: now.Add(time.Hour)},
			{ID: "wildcard", Domains: []string{"*.team.preview.example.com"}, CertPEM: []byte("WILDCARD"), NotAfter: now.Add(time.Hour)},
			{ID: "expired", Domains: []string{"app.example.com"}, CertPEM: []byte("EXPIRED"), NotAfter: now.Add(-time.Hour)},
			{ID: "deleted", Domains: []string{"deleted.example.com"}, CertPEM: []byte("DELETED"), NotAfter: now.Add(time.Hour)},
		}}
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range r.Certs {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids, []string{"custom", "wildcard"}) {
		t.Fatalf("inactive service certificates = %v", ids)
	}
	if strings.Contains(string(r.YAML), "dom-custom:") || strings.Contains(string(r.YAML), "dom-preview:") {
		t.Fatal("certificate distribution created a route to an absent backend")
	}
	if !slices.Equal(r.ExpectServices, []string{configMarkerPrefix + r.Hash}) {
		t.Fatal("certificate-only document must require its exact content marker")
	}
	// Removing the registered domains removes their otherwise-valid certificates.
	in.Domains = nil
	r, err = Render(in, Options{})
	if err != nil || len(r.Certs) != 0 {
		t.Fatalf("deleted domain certificate retained: %v", err)
	}
}

func TestProjectCertificateWithoutInstances(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("a")
	if err := os.CreateService(ctx, &core.Service{ID: "s", ProjectID: "p", Public: true, Port: 8080}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ID: "d", ServiceID: "s", EnvironmentID: "e", Hostname: "app.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertCertificate(ctx, &core.Certificate{ID: "managed", OrgID: "a", ProjectID: "p", Domains: []string{"*.example.com"}, CertPEM: []byte("certificate"), NotAfter: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r := NewRefresher(st, nil, nil, kek{}, Options{}, nil)
	in, err := r.input(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Render(in, Options{})
	if err != nil || len(out.Certs) != 1 || out.Certs[0].ID != "managed" {
		t.Fatalf("missing scoped certificate without instances: %+v %v", out, err)
	}
}
