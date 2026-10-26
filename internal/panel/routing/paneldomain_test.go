package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Panel hostnames read at render time (the panel domain set from the UI) are routed with the
// --panel-url host in one top-priority router, carry their certificate, and are reserved: a
// tenant domain with the same name is dropped. Once the name leaves the list, its router and
// certificate go too and the name can be a tenant's again.
func TestDynamicPanelHosts(t *testing.T) {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true}
	hosts := []string{"Berth.Example.com"}
	in := Input{
		Instances: []core.Instance{inst("i1", "svc_web", "env_p", "dep1", "127.0.0.1:32001", 100)},
		Services:  map[string]core.Service{web.ID: web},
		Domains: []core.Domain{
			{ID: "dom_taken", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "berth.example.com"},
			{ID: "dom_ok", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "app.example.org"},
		},
		Certs: []core.Certificate{{ID: "crt_panel", Domains: []string{"berth.example.com"}, CertPEM: []byte("x"), NotAfter: now.Add(time.Hour)}},
		Now:   now,
	}
	opt := Options{PanelHost: "old.example.com", PanelHosts: func() []string { return hosts }}
	if r := ReservedHosts(opt); !r["berth.example.com"] || !r["old.example.com"] {
		t.Fatalf("reserved = %v", r)
	}
	r, err := Render(in, opt)
	if err != nil {
		t.Fatal(err)
	}
	y := string(r.YAML)
	if !strings.Contains(y, "rule: Host(`berth.example.com`) || Host(`old.example.com`)\n      priority: 1073741824") {
		t.Fatalf("panel router:\n%s", y)
	}
	if strings.Contains(y, "dom-dom_taken") || !strings.Contains(y, "dom-dom_ok") || len(r.Certs) != 1 {
		t.Fatalf("yaml (certs %d):\n%s", len(r.Certs), y)
	}

	hosts = nil
	r, err = Render(in, opt)
	if err != nil {
		t.Fatal(err)
	}
	y = string(r.YAML)
	if !strings.Contains(y, "rule: Host(`old.example.com`)\n") || !strings.Contains(y, "dom-dom_taken") {
		t.Fatalf("after removal:\n%s", y)
	}
	// The certificate now serves the tenant's router (same name): that is the tenant's own
	// once its order replaces it; what matters is that the panel router is gone.
	if strings.Contains(y, "Host(`berth.example.com`) ||") {
		t.Fatalf("panel router kept the removed name:\n%s", y)
	}
}
