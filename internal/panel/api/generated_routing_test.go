package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type fakeHostDNS struct{ published map[string][]string }

func (fakeHostDNS) Enabled(core.Org) bool { return true }
func (f fakeHostDNS) Published(host string) ([]string, bool) {
	return f.published[host], true
}

// A generated hostname on the organization wildcard reaches every ingress node: the domain
// list says which ones are in another region than the service, and that it is served
// nearest once its own records exist.
func TestGeneratedRoutingCrossRegion(t *testing.T) {
	ctx := context.Background()
	hdns := fakeHostDNS{published: map[string][]string{}}
	h := newHarness(t, func(d *Deps) { d.BaseDomain = "berth.example.com"; d.HostDNS = hdns })
	w := setupWorld(t, h)
	regionNodes(t, h)
	for id, ip := range map[string]string{"nod_hk1": "203.0.113.2", "nod_us1": "203.0.113.1"} {
		n, err := h.db.System().Node(ctx, id)
		must(t, err)
		n.Ingress, n.PublicIP = true, ip
		must(t, h.db.System().UpsertNode(ctx, n))
	}
	os := h.db.Org(w.orgA)
	ds, err := os.Domains(ctx, w.svc, w.prod)
	must(t, err)
	host := ""
	for _, d := range ds {
		if d.Generated {
			host = d.Hostname
		}
	}
	if host == "" {
		t.Fatal("no generated domain")
	}
	must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: w.dep, ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "nod_us1", State: core.InstanceHealthy, Weight: 1, BackendAddr: "100.64.0.1:32768"}))

	routing := func() (*generatedRouting, *generatedRouting) {
		var l list[domainView]
		w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/domains", nil, &l)
		var gen, custom *generatedRouting
		for _, d := range l.Items {
			if d.Hostname == host {
				gen = d.Routing
			} else {
				custom = d.Routing
			}
		}
		return gen, custom
	}
	gen, custom := routing()
	if custom != nil {
		t.Fatalf("custom domain got routing %+v", custom)
	}
	if gen == nil || gen.Mode != "wildcard" || !gen.CrossRegion || len(gen.RemoteIngress) != 1 || gen.RemoteIngress[0] != "hk-1" || !gen.PlacementDNS {
		t.Fatalf("wildcard routing %+v", gen)
	}
	hdns.published[host] = []string{"203.0.113.1"}
	if gen, _ = routing(); gen.Mode != "nearest" || gen.CrossRegion || len(gen.Addresses) != 1 {
		t.Fatalf("published routing %+v", gen)
	}
}
