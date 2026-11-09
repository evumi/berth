package api

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
)

// fakeDNSChecker stands in for certs.DomainDNSChecker.Check: no resolver, no network.
type fakeDNSChecker struct {
	mu    sync.Mutex
	calls []string
	next  core.DomainDNS
}

func (f *fakeDNSChecker) check(_ context.Context, host string) core.DomainDNS {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, host)
	r := f.next
	r.Expected = slices.Clone(r.Expected)
	r.Found = slices.Clone(r.Found)
	return r
}

func (f *fakeDNSChecker) answer(st core.DomainDNS) {
	f.mu.Lock()
	f.next = st
	f.mu.Unlock()
}

func (f *fakeDNSChecker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// dnsClock moves past the 5 s Refresh dedupe between checks.
type dnsClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *dnsClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *dnsClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// noNetResolver keeps certs.New's real checker off the network: ingress addresses in these
// tests are IP literals, which are never resolved.
type noNetResolver struct{}

func (noNetResolver) Resolve(context.Context, string, string) (certs.DNSAnswer, error) {
	return certs.DNSAnswer{}, errors.New("no network in tests")
}

// fakeDNSManager is a certificate manager whose DNS verifier runs fake checks.
func fakeDNSManager(h *harness) (*certs.Manager, *fakeDNSChecker, *dnsClock) {
	f := &fakeDNSChecker{}
	clk := &dnsClock{t: time.Now()}
	m := certs.NewWithIssuer(certs.Config{DomainDNS: f.check, Now: clk.now}, h.db, h.box, h.routes, nil)
	return m, f, clk
}

func seedIngressNodes(t *testing.T, h *harness) {
	t.Helper()
	ctx := context.Background()
	for _, n := range []*core.Node{
		{ID: "node_entry", Name: "entry", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.1"},
		{ID: "node_entry2", Name: "entry-2", Ingress: true, Status: core.NodeOffline, PublicIP: "2001:db8::10"},
		{ID: "node_worker", Name: "worker", Status: core.NodeOnline, PublicIP: "198.51.100.9"}, // not an ingress
	} {
		must(t, h.db.System().UpsertNode(ctx, n))
	}
}

func domainsOf(t *testing.T, c *client, org, svc string) map[string]domainView {
	t.Helper()
	var l list[domainView]
	c.must(200, "GET", "/orgs/"+org+"/services/"+svc+"/domains", nil, &l)
	out := map[string]domainView{}
	for _, d := range l.Items {
		out[d.ID] = d
	}
	return out
}

func generatedDomainOf(t *testing.T, c *client, org, svc string) domainView {
	t.Helper()
	for _, d := range domainsOf(t, c, org, svc) {
		if d.Generated {
			return d
		}
	}
	t.Fatal("no generated domain")
	return domainView{}
}

func TestCreateCustomDomainStartsVerifyingWithExpectedRecords(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	seedIngressNodes(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir(), DNSResolver: noNetResolver{}, CNAMETarget: "ingress.berth.test"}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m
	base := "/orgs/" + w.orgA + "/services/" + w.svc

	for _, tc := range []struct {
		host string
		apex bool
		want []core.DomainDNSRecord
	}{
		{"App.Customer.net", false, []core.DomainDNSRecord{
			{Type: "CNAME", Name: "app", Value: "ingress.berth.test"},
			{Type: "A", Name: "app", Value: "203.0.113.1", Node: "entry"},
			{Type: "AAAA", Name: "app", Value: "2001:db8::10", Node: "entry-2"}, // offline ingress still counts
		}},
		{"customer.org", true, []core.DomainDNSRecord{ // no CNAME at the apex
			{Type: "A", Name: "@", Value: "203.0.113.1", Node: "entry"},
			{Type: "AAAA", Name: "@", Value: "2001:db8::10", Node: "entry-2"},
		}},
	} {
		t.Run(tc.host, func(t *testing.T) {
			var v domainView
			w.owner.must(201, "POST", base+"/domains", map[string]string{"environment_id": w.prod, "hostname": tc.host}, &v)
			if v.CertStatus != "waiting_dns" || v.State != "verifying" || v.Generated {
				t.Fatalf("created %+v", v)
			}
			if v.DNS == nil || v.DNS.Status != core.DomainDNSVerifying || v.DNS.Apex != tc.apex || !slices.Equal(v.DNS.Expected, tc.want) || v.DNS.Found == nil {
				t.Fatalf("dns %+v", v.DNS)
			}
			// The list shows the stored state until the first check.
			got := domainsOf(t, w.owner, w.orgA, w.svc)[v.ID]
			if got.State != "verifying" || got.DNS == nil || !slices.Equal(got.DNS.Expected, tc.want) {
				t.Fatalf("listed %+v", got)
			}
		})
	}

	// Generated names never get DNS state; their state follows the certificate.
	gen := generatedDomainOf(t, w.owner, w.orgA, w.svc)
	ctx := context.Background()
	for _, tc := range []struct{ cert, state string }{
		{"pending", "issuing_certificate"}, {"issuing", "issuing_certificate"}, {"issued", "certificate_active"}, {"failed", "error"},
	} {
		must(t, h.db.Org(w.orgA).UpdateDomain(ctx, &core.Domain{ID: gen.ID, CertStatus: tc.cert}))
		got := domainsOf(t, w.owner, w.orgA, w.svc)[gen.ID]
		if got.DNS != nil || got.State != tc.state {
			t.Fatalf("generated %s: state %s dns %+v", tc.cert, got.State, got.DNS)
		}
	}
}

func TestDomainDNSCheckReturnsAndPersistsResult(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, f, clk := fakeDNSManager(h)
	h.s.d.Certs = m
	member := h.login("member@example.com", "member password")
	base := "/orgs/" + w.orgA + "/services/" + w.svc
	var d domainView
	w.owner.must(201, "POST", base+"/domains", map[string]string{"environment_id": w.prod, "hostname": "shop.customer.net"}, &d)
	if d.DNS == nil || d.DNS.Status != core.DomainDNSVerifying || d.State != "verifying" {
		t.Fatalf("created %+v", d)
	}
	route := base + "/domains/" + d.ID + "/dns-check"
	expected := []core.DomainDNSRecord{{Type: "A", Name: "shop", Value: "203.0.113.1", Node: "entry"}}
	ctx := context.Background()

	for i, tc := range []struct {
		name  string
		cert  string
		dns   core.DomainDNS
		state string
	}{
		{"nxdomain", "waiting_dns", core.DomainDNS{Status: core.DomainDNSNotFound, Reason: "nxdomain", Message: "No record found."}, "pending_dns"},
		{"mismatch", "waiting_dns", core.DomainDNS{Status: core.DomainDNSInvalid, Reason: "mismatch", Message: "Points elsewhere.",
			Found: []core.DomainDNSRecord{{Type: "A", Name: "shop", Value: "198.51.100.7"}}}, "invalid_configuration"},
		{"proxy blocked", "waiting_dns", core.DomainDNS{Status: core.DomainDNSProxyBlocked, Reason: "challenge_blocked", Message: "Proxy blocks the path."}, "invalid_configuration"},
		{"lookup failed", "waiting_dns", core.DomainDNS{Status: core.DomainDNSError, Reason: "lookup_failed", Message: "Timeout."}, "error"},
		{"valid waits for the queue", "waiting_dns", core.DomainDNS{Status: core.DomainDNSValid, Verification: "direct", Message: "Reaches Berth.",
			Found: []core.DomainDNSRecord{{Type: "A", Name: "shop", Value: "203.0.113.1"}}}, "issuing_certificate"},
		{"proxied", "pending", core.DomainDNS{Status: core.DomainDNSProxied, Verification: "proxy", Message: "Behind Cloudflare."}, "issuing_certificate"},
		{"issued wins over failing dns", "issued", core.DomainDNS{Status: core.DomainDNSInvalid, Reason: "mismatch", Message: "Points elsewhere."}, "certificate_active"},
		{"failed certificate", "failed", core.DomainDNS{Status: core.DomainDNSValid, Verification: "direct", Message: "Reaches Berth."}, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must(t, h.db.Org(w.orgA).UpdateDomain(ctx, &core.Domain{ID: d.ID, CertStatus: tc.cert}))
			tc.dns.Expected = expected
			f.answer(tc.dns)
			clk.advance(10 * time.Second)
			var v domainView
			r := member.must(200, "POST", route, nil, &v)
			if f.count() != i+1 {
				t.Fatalf("checker calls %d, want %d", f.count(), i+1)
			}
			if cc := r.header.Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control %q", cc)
			}
			if v.ID != d.ID || v.Hostname != "shop.customer.net" || v.CertStatus != tc.cert || v.State != tc.state {
				t.Fatalf("view %+v", v)
			}
			if v.DNS == nil || v.DNS.Status != tc.dns.Status || v.DNS.Reason != tc.dns.Reason || v.DNS.Message != tc.dns.Message ||
				!slices.Equal(v.DNS.Expected, expected) || v.DNS.CheckedAt.IsZero() || !v.DNS.NextCheckAt.After(v.DNS.CheckedAt) {
				t.Fatalf("dns %+v", v.DNS)
			}
			// Persisted on the row, and what the list shows.
			rows, err := h.db.Org(w.orgA).Domains(ctx, w.svc, w.prod)
			must(t, err)
			var row *core.Domain
			for i := range rows {
				if rows[i].ID == d.ID {
					row = &rows[i]
				}
			}
			if row == nil || row.DNS == nil || row.DNS.Status != tc.dns.Status || row.DNS.Reason != tc.dns.Reason || row.CertStatus != tc.cert {
				t.Fatalf("stored %+v", row)
			}
			got := domainsOf(t, w.owner, w.orgA, w.svc)[d.ID]
			if got.State != tc.state || got.DNS == nil || got.DNS.Status != tc.dns.Status {
				t.Fatalf("listed %+v", got)
			}
		})
	}

	// A Refresh within 5 s of the last check returns that check instead of probing again.
	n := f.count()
	member.must(200, "POST", route, nil, nil)
	if f.count() != n {
		t.Fatalf("repeated refresh checked again (%d calls)", f.count())
	}

	// A restarted panel (fresh verifier) still lists the persisted result.
	fresh, _, _ := fakeDNSManager(h)
	h.s.d.Certs = fresh
	if got := domainsOf(t, w.owner, w.orgA, w.svc)[d.ID]; got.DNS == nil || got.DNS.Status != core.DomainDNSValid {
		t.Fatalf("after restart %+v", got.DNS)
	}

	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	checks := 0
	for _, e := range audit.Items {
		if e.Action != "domain.dns_check" {
			continue
		}
		checks++
		if e.Target != "domain:"+d.ID || e.ActorID != w.member {
			t.Fatalf("audit entry %+v", e)
		}
		var meta map[string]any
		must(t, json.Unmarshal([]byte(e.Meta), &meta))
		keys := make([]string, 0, len(meta))
		for k := range meta {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"hostname", "reason", "status"}) || meta["hostname"] != "shop.customer.net" {
			t.Fatalf("audit meta %s", e.Meta)
		}
		if strings.Contains(e.Meta, "198.51.100.7") || strings.Contains(e.Meta, "Points elsewhere") {
			t.Fatalf("audit meta carries check details: %s", e.Meta)
		}
	}
	if checks != n+1 {
		t.Fatalf("%d domain.dns_check entries, want %d", checks, n+1)
	}
}

func TestDomainDNSCheckScopedAndMemberOnly(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, f, _ := fakeDNSManager(h)
	h.s.d.Certs = m
	f.answer(core.DomainDNS{Status: core.DomainDNSNotFound, Reason: "nxdomain"})

	// Org B, also owned by the same user, with its own service and custom domain.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	var proj struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects", map[string]string{"name": "Other shop"}, &proj)
	var otherSvc core.Service
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects/"+proj.Project.ID+"/services", map[string]any{
		"name": "web", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80, "public": true,
	}, &otherSvc)
	var otherDom domainView
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/services/"+otherSvc.ID+"/domains", map[string]string{"environment_id": proj.Env.ID, "hostname": "other.customer.net"}, &otherDom)

	base := "/orgs/" + w.orgA + "/services/" + w.svc
	var d domainView
	w.owner.must(201, "POST", base+"/domains", map[string]string{"environment_id": w.prod, "hostname": "unconfigured.example.net"}, &d)
	gen := generatedDomainOf(t, w.owner, w.orgA, w.svc)

	h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")

	for _, tc := range []struct {
		name   string
		c      *client
		path   string
		status int
	}{
		{"viewer", viewer, base + "/domains/" + d.ID + "/dns-check", 403},
		{"unknown domain", w.owner, base + "/domains/dom_missing/dns-check", 404},
		{"domain of another service", w.owner, "/orgs/" + w.orgA + "/services/" + w.svc2 + "/domains/" + d.ID + "/dns-check", 404},
		{"service of another org", w.owner, "/orgs/" + other.ID + "/services/" + w.svc + "/domains/" + d.ID + "/dns-check", 404},
		{"another org's domain id", w.owner, base + "/domains/" + otherDom.ID + "/dns-check", 404},
		{"another org's domain in its own org path from org A", w.owner, "/orgs/" + w.orgA + "/services/" + otherSvc.ID + "/domains/" + otherDom.ID + "/dns-check", 404},
		{"generated domain", w.owner, base + "/domains/" + gen.ID + "/dns-check", 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.c.do("POST", tc.path, nil)
			if r.status != tc.status {
				t.Fatalf("status %d, want %d: %s", r.status, tc.status, r.body)
			}
			if strings.Contains(string(r.body), "other.customer.net") && tc.status == 404 {
				t.Fatalf("404 leaks the other org's hostname: %s", r.body)
			}
		})
	}
	if f.count() != 0 {
		t.Fatalf("checker ran for forbidden/not-found requests: %v", f.calls)
	}
	// The other org's row is untouched.
	rows, err := h.db.Org(other.ID).Domains(context.Background(), otherSvc.ID, "")
	must(t, err)
	if len(rows) != 1 || rows[0].DNS == nil || rows[0].DNS.Status != core.DomainDNSVerifying {
		t.Fatalf("other org's domain changed: %+v", rows)
	}

	// Lists and targets are org-scoped too.
	w.owner.must(404, "GET", "/orgs/"+other.ID+"/services/"+w.svc+"/domains", nil, nil)
	w.owner.must(404, "GET", "/orgs/"+w.orgA+"/services/"+otherSvc.ID+"/domains", nil, nil)
	w.owner.must(404, "GET", "/orgs/"+other.ID+"/services/"+w.svc+"/domain-dns-targets", nil, nil)

	// The owner of the right org does run the check.
	w.owner.must(200, "POST", base+"/domains/"+d.ID+"/dns-check", nil, nil)
	if f.count() != 1 || f.calls[0] != "unconfigured.example.net" {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestDomainDNSCheckWithoutVerifier(t *testing.T) {
	for _, tc := range []struct {
		name  string
		certs func(h *harness) core.CertRequester
	}{
		{"manager without DNS checks", func(h *harness) core.CertRequester {
			return certs.NewWithIssuer(certs.Config{}, h.db, h.box, h.routes, nil)
		}},
		{"no certificate manager", func(*harness) core.CertRequester { return nil }},
		{"requester that is not a manager", func(h *harness) core.CertRequester { return h.routes }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := setupWorld(t, h)
			h.s.d.Certs = tc.certs(h)
			base := "/orgs/" + w.orgA + "/services/" + w.svc
			var d domainView
			w.owner.must(201, "POST", base+"/domains", map[string]string{"environment_id": w.prod, "hostname": "app.customer.net"}, &d)
			// Without DNS verification nothing would ever leave waiting_dns: start pending as
			// before the DNS flow existed.
			if d.CertStatus != "pending" || d.State != "issuing_certificate" || d.DNS != nil {
				t.Fatalf("created %+v", d)
			}
			r := w.owner.do("POST", base+"/domains/"+d.ID+"/dns-check", nil)
			if r.status != 503 || r.errCode() != "unavailable" {
				t.Fatalf("dns-check: %d %s", r.status, r.body)
			}
			// Generated names are refused before the manager is asked.
			gen := generatedDomainOf(t, w.owner, w.orgA, w.svc)
			w.owner.must(422, "POST", base+"/domains/"+gen.ID+"/dns-check", nil, nil)
			// Without a DNS gate the queue orders as before: the state follows the certificate.
			must(t, h.db.Org(w.orgA).UpdateDomain(context.Background(), &core.Domain{ID: d.ID, CertStatus: "issuing"}))
			if got := domainsOf(t, w.owner, w.orgA, w.svc)[d.ID]; got.State != "issuing_certificate" {
				t.Fatalf("issuing without a DNS gate: state %s", got.State)
			}
		})
	}
}

func TestDomainDNSTargets(t *testing.T) {
	want := []core.DomainDNSRecord{
		{Type: "A", Value: "203.0.113.1", Node: "entry"},
		{Type: "AAAA", Value: "2001:db8::10", Node: "entry-2"},
	}
	for _, tc := range []struct {
		name  string
		certs func(t *testing.T, h *harness) core.CertRequester
		want  []core.DomainDNSRecord
	}{
		{"no certificate manager", func(*testing.T, *harness) core.CertRequester { return nil }, want},
		{"manager without a checker", func(_ *testing.T, h *harness) core.CertRequester {
			m, _, _ := fakeDNSManager(h)
			return m
		}, want},
		{"manager with a checker", func(t *testing.T, h *harness) core.CertRequester {
			m, err := certs.New(certs.Config{DataDir: t.TempDir(), DNSResolver: noNetResolver{}, CNAMETarget: "ingress.berth.test.",
				IngressAddresses: []string{"192.0.2.50"}}, h.db, h.box, h.routes)
			must(t, err)
			return m
		}, []core.DomainDNSRecord{
			{Type: "CNAME", Value: "ingress.berth.test"},
			{Type: "A", Value: "192.0.2.50"},
			{Type: "A", Value: "203.0.113.1", Node: "entry"},
			{Type: "AAAA", Value: "2001:db8::10", Node: "entry-2"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := setupWorld(t, h)
			seedIngressNodes(t, h)
			h.s.d.Certs = tc.certs(t, h)
			var got list[core.DomainDNSRecord]
			r := memberClient(h).must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/domain-dns-targets", nil, &got)
			if r.header.Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control %q", r.header.Get("Cache-Control"))
			}
			if !slices.Equal(got.Items, tc.want) {
				t.Fatalf("targets %+v, want %+v", got.Items, tc.want)
			}
			var other core.Org
			w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
			w.owner.must(404, "GET", "/orgs/"+other.ID+"/services/"+w.svc+"/domain-dns-targets", nil, nil)
			w.owner.must(404, "GET", "/orgs/"+w.orgA+"/services/svc_missing/domain-dns-targets", nil, nil)
		})
	}
}

func memberClient(h *harness) *client { return h.login("member@example.com", "member password") }

func TestDomainState(t *testing.T) {
	dns := func(status string) *core.DomainDNS { return &core.DomainDNS{Status: status} }
	custom := func(cert string, st *core.DomainDNS) core.Domain {
		return core.Domain{Hostname: "app.customer.net", CertStatus: cert, DNS: st}
	}
	for _, tc := range []struct {
		name string
		d    core.Domain
		want string
	}{
		// Custom domains before their first check (new rows and rows from before dns_state).
		{"nil dns waiting", custom("waiting_dns", nil), "verifying"},
		{"nil dns pending (upgrade)", custom("pending", nil), "issuing_certificate"},
		{"nil dns issuing", custom("issuing", nil), "issuing_certificate"},
		{"nil dns deploying", custom("deploying", nil), "issuing_certificate"},
		{"nil dns issued", custom("issued", nil), "certificate_active"},
		{"nil dns failed", custom("failed", nil), "error"},
		{"verifying waiting", custom("waiting_dns", dns(core.DomainDNSVerifying)), "verifying"},
		// No DNS gate (manager without a verifier): the order runs while dns stays "verifying".
		{"verifying pending", custom("pending", dns(core.DomainDNSVerifying)), "issuing_certificate"},
		{"verifying issuing", custom("issuing", dns(core.DomainDNSVerifying)), "issuing_certificate"},
		{"verifying deploying", custom("deploying", dns(core.DomainDNSVerifying)), "issuing_certificate"},

		{"not found", custom("waiting_dns", dns(core.DomainDNSNotFound)), "pending_dns"},
		{"invalid", custom("waiting_dns", dns(core.DomainDNSInvalid)), "invalid_configuration"},
		{"proxy blocked", custom("waiting_dns", dns(core.DomainDNSProxyBlocked)), "invalid_configuration"},
		{"dns error", custom("waiting_dns", dns(core.DomainDNSError)), "error"},
		{"valid waiting", custom("waiting_dns", dns(core.DomainDNSValid)), "issuing_certificate"},
		{"proxied waiting", custom("waiting_dns", dns(core.DomainDNSProxied)), "issuing_certificate"},
		{"exempt waiting", custom("waiting_dns", dns(core.DomainDNSExempt)), "issuing_certificate"},
		{"valid pending", custom("pending", dns(core.DomainDNSValid)), "issuing_certificate"},
		{"valid issuing", custom("issuing", dns(core.DomainDNSValid)), "issuing_certificate"},
		{"valid deploying", custom("deploying", dns(core.DomainDNSValid)), "issuing_certificate"},
		{"unknown dns status", custom("waiting_dns", dns("something_new")), "verifying"},

		// The certificate decides once it exists or failed.
		{"issued valid", custom("issued", dns(core.DomainDNSValid)), "certificate_active"},
		{"issued invalid", custom("issued", dns(core.DomainDNSInvalid)), "certificate_active"},
		{"issued not found", custom("issued", dns(core.DomainDNSNotFound)), "certificate_active"},
		{"issued dns error", custom("issued", dns(core.DomainDNSError)), "certificate_active"},
		{"failed valid", custom("failed", dns(core.DomainDNSValid)), "error"},
		{"failed not found", custom("failed", dns(core.DomainDNSNotFound)), "error"},

		// Platform certificates: no DNS step, whatever a stray dns value says.
		{"generated pending", core.Domain{Generated: true, CertStatus: "pending"}, "issuing_certificate"},
		{"generated waiting", core.Domain{Generated: true, CertStatus: "waiting_dns"}, "issuing_certificate"},
		{"generated stray dns", core.Domain{Generated: true, CertStatus: "pending", DNS: dns(core.DomainDNSNotFound)}, "issuing_certificate"},
		{"generated issued", core.Domain{Generated: true, CertStatus: "issued"}, "certificate_active"},
		{"generated failed", core.Domain{Generated: true, CertStatus: "failed"}, "error"},
		{"platform S3 endpoint", core.Domain{StorageEndpoint: true, CertStatus: "issuing", DNS: dns(core.DomainDNSInvalid)}, "issuing_certificate"},
		{"platform S3 endpoint issued", core.Domain{StorageEndpoint: true, CertStatus: "issued"}, "certificate_active"},
		// A user-assigned S3 endpoint is a custom hostname.
		{"custom S3 endpoint", core.Domain{StorageEndpoint: true, StorageCustom: true, CertStatus: "waiting_dns", DNS: dns(core.DomainDNSNotFound)}, "pending_dns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domainState(tc.d); got != tc.want {
				t.Fatalf("domainState(cert %q, dns %+v) = %s, want %s", tc.d.CertStatus, tc.d.DNS, got, tc.want)
			}
		})
	}
}

// The DNS check is rate limited per user: each one queries public resolvers and probes the
// hostname from the panel, through a verifier every organization shares.
func TestDomainDNSCheckRateLimited(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, f, clk := fakeDNSManager(h)
	h.s.d.Certs = m
	h.s.reveals.limit, h.s.reveals.window = 2, time.Minute
	base := "/orgs/" + w.orgA + "/services/" + w.svc
	var d domainView
	w.owner.must(201, "POST", base+"/domains", map[string]string{"environment_id": w.prod, "hostname": "shop.customer.net"}, &d)
	f.answer(core.DomainDNS{Status: core.DomainDNSNotFound, Reason: "nxdomain", Message: "No record found."})
	route := base + "/domains/" + d.ID + "/dns-check"
	for range 2 {
		w.owner.must(200, "POST", route, nil, nil)
		clk.advance(10 * time.Second)
	}
	w.owner.must(429, "POST", route, nil, nil)
	if n := f.count(); n != 2 {
		t.Fatalf("%d checks, want 2", n)
	}
}
