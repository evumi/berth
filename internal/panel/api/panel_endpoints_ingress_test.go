package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/agentsrv"
)

// ingressEndpoints is an endpoint list that, like agentsrv.Server, knows its ingress hosts.
type ingressEndpoints struct{ fakeEndpoints }

func (f *ingressEndpoints) IngressHosts() []string { return agentsrv.IngressHosts(f.eps) }

// An endpoint of the form name:443 becomes a TLS passthrough route on every ingress node,
// ahead of any HTTP route for that name. It may not be a name something else is served on,
// and once set no tenant may take it.
func TestPanelEndpointsIngressHost(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	f := &ingressEndpoints{fakeEndpoints{eps: []string{"100.64.0.4:7001"}}}
	h.s.d.PanelEndpoints = f
	h.s.d.PanelHost = "panel.example.com"
	h.s.d.ReservedHosts = []string{"mesh.example.com"}
	domains := "/orgs/" + w.orgA + "/services/" + w.svc + "/domains"
	c.must(201, "POST", domains, map[string]string{"environment_id": w.prod, "hostname": "taken.example.org"}, nil)

	for _, tc := range []struct{ name, host, why string }{
		{"the panel's own name", "Panel.example.com:443", "panel or the mesh"},
		{"a mesh name", "mesh.example.com:443", "panel or the mesh"},
		{"a tenant's domain", "taken.example.org:443", "domain of a service"},
	} {
		r := c.do("PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"100.64.0.4:7001", tc.host}})
		if r.status != 422 || r.errField() != "endpoints" || !strings.Contains(string(r.body), tc.why) {
			t.Errorf("%s: %d %s", tc.name, r.status, r.body)
		}
	}
	if !slices.Equal(f.eps, []string{"100.64.0.4:7001"}) {
		t.Fatalf("a refused list was stored: %v", f.eps)
	}
	// The same names on the gRPC port, or an address on 443, are ordinary endpoints: no route.
	var v panelEndpointsView
	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"panel.example.com:7001", "198.51.100.7:443"}}, &v)

	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"100.64.0.4:7001", "Agents.example.org:443"}}, &v)
	if !slices.Equal(v.Endpoints, []string{"100.64.0.4:7001", "agents.example.org:443"}) {
		t.Fatalf("endpoints %v", v.Endpoints)
	}
	// From now on the name is the platform's.
	if r := c.do("POST", domains, map[string]string{"environment_id": w.prod, "hostname": "agents.example.org"}); r.status != 422 || r.errField() != "hostname" {
		t.Fatalf("a tenant took the agents' name: %d %s", r.status, r.body)
	}
	// A retired-only change does not look at the live list again.
	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"100.64.0.4:7001", "agents.example.org:443"}}, &v)
}
