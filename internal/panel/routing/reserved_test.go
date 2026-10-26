package routing

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// Tenant domains equal to the panel host or a passthrough host are never routed, and the panel
// router has an explicit top priority.
func TestReservedHostsNotRouted(t *testing.T) {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true}
	in := Input{
		Instances: []core.Instance{inst("i1", "svc_web", "env_p", "dep1", "127.0.0.1:32001", 100)},
		Services:  map[string]core.Service{web.ID: web},
		Domains: []core.Domain{
			{ID: "dom_panel", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "panel.example.com"},
			{ID: "dom_mesh", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "mesh.example.com"},
			{ID: "dom_ok", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "app.example.org"},
		},
		Now: now,
	}
	r, err := Render(in, Options{PanelHost: "panel.example.com", Passthrough: []Passthrough{{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"}}})
	if err != nil {
		t.Fatal(err)
	}
	y := string(r.YAML)
	if strings.Contains(y, "dom-dom_panel") || strings.Contains(y, "dom-dom_mesh") || !strings.Contains(y, "dom-dom_ok") {
		t.Fatalf("yaml:\n%s", y)
	}
	if !strings.Contains(y, "rule: Host(`panel.example.com`)\n      priority: 1073741824") {
		t.Fatalf("panel router without priority:\n%s", y)
	}
}
