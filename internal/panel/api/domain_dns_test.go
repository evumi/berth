package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
)

func TestDomainDNSRecheckScopedAndMemberOnly(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	calls := 0
	h.s.d.Certs = certs.NewWithIssuer(certs.Config{CheckDomainDNS: func(context.Context, string) (*certs.DomainDNSResult, error) {
		calls++
		return &certs.DomainDNSResult{Status: "not_found", Expected: []certs.DNSTarget{}, Resolved: []string{}}, nil
	}}, h.db, h.box, nil, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	base := "/orgs/" + w.orgA + "/services/" + w.svc
	var d core.Domain
	w.owner.must(201, "POST", base+"/domains", map[string]string{"environment_id": w.prod, "hostname": "unconfigured.example.net"}, &d)
	if d.CertStatus != "waiting_dns" {
		t.Fatalf("new domain status %s", d.CertStatus)
	}
	route := base + "/domains/" + d.ID + "/dns-check"
	var result certs.DomainDNSResult
	w.owner.must(200, "POST", route, nil, &result)
	if result.Status != "not_found" || calls != 1 {
		t.Fatalf("%+v calls %d", result, calls)
	}
	w.owner.must(404, "POST", base+"/domains/missing/dns-check", nil, nil)
	w.owner.must(404, "POST", "/orgs/"+w.orgA+"/services/"+w.svc2+"/domains/"+d.ID+"/dns-check", nil, nil)
	w.owner.must(404, "POST", "/orgs/"+other.ID+"/services/"+w.svc+"/domains/"+d.ID+"/dns-check", nil, nil)
	h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")
	viewer.must(403, "POST", route, nil, nil)
	if calls != 1 {
		t.Fatalf("unscoped/forbidden lookup: %d", calls)
	}
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "node_dns", Name: "entry", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.1"}))
	w.owner.must(200, "GET", base+"/domain-dns-targets", nil, nil)
	w.owner.must(404, "GET", "/orgs/"+other.ID+"/services/"+w.svc+"/domain-dns-targets", nil, nil)
}
