package routing

import (
	"context"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestRenderStatusPageCustomDomains(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	in := Input{
		Now: now,
		Domains: []core.Domain{
			{ID: "dom_app", OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Hostname: "app.example.com"},
		},
		StatusPageHosts: []string{
			"status.acme.example.com",
			"panel.example.com", // reserved: must be ignored
			"app.example.com",   // already claimed by service domain: must be ignored
			"bad host!",         // invalid: must be ignored
		},
		Certs: []core.Certificate{
			{ID: "crt_status", Domains: []string{"status.acme.example.com"}, CertPEM: []byte("CERT"), NotAfter: now.Add(30 * 24 * time.Hour)},
		},
	}
	res, err := Render(in, Options{PanelHost: "panel.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	var parsed doc
	if err := yaml.Unmarshal(res.YAML, &parsed); err != nil {
		t.Fatal(err)
	}
	rt, ok := parsed.HTTP.Routers["berth-status-status_acme_example_com"]
	if !ok {
		t.Fatalf("missing status page router in %v", parsed.HTTP.Routers)
	}
	if rt.Service != panelService || rt.Rule != "Host(`status.acme.example.com`)" || rt.TLS == nil {
		t.Fatalf("unexpected status router: %+v", rt)
	}
	if _, bad := parsed.HTTP.Routers["berth-status-panel_example_com"]; bad {
		t.Fatal("reserved panel host should not get a status router")
	}
	if _, bad := parsed.HTTP.Routers["berth-status-app_example_com"]; bad {
		t.Fatal("service domain should not get a status router")
	}
	foundCert := false
	for _, c := range res.Certs {
		if c.ID == "crt_status" {
			foundCert = true
		}
	}
	if !foundCert {
		t.Fatalf("expected status page platform cert crt_status to be selected, got %+v", res.Certs)
	}
}

func TestRefresherIncludesEnabledStatusPageDomains(t *testing.T) {
	ctx := context.Background()
	ms := memstore.New()
	if err := ms.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	if err := ms.Org("org_1").CreateStatusPage(ctx, &store.StatusPage{
		Slug: "acme", Title: "Acme Status", CustomDomain: "status.acme.test", Enabled: true,
	}, 10); err != nil {
		t.Fatal(err)
	}
	if err := ms.Org("org_1").CreateStatusPage(ctx, &store.StatusPage{
		Slug: "acme-off", Title: "Acme Off", CustomDomain: "off.acme.test", Enabled: false,
	}, 10); err != nil {
		t.Fatal(err)
	}

	ref := NewRefresher(ms, nil, nil, nil, Options{PanelHost: "panel.test"}, nil)
	res, err := ref.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	y := string(res.YAML)
	if !strings.Contains(y, "Host(`status.acme.test`)") {
		t.Fatalf("expected enabled status page domain in YAML:\n%s", y)
	}
	if strings.Contains(y, "off.acme.test") {
		t.Fatalf("disabled status page domain must not be routed:\n%s", y)
	}
}
