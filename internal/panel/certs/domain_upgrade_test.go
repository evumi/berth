package certs

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// sqliteDomainFixture is one org with one service and its custom domains in a real SQLite
// store, as the previous release left them.
type sqliteDomainFixture struct {
	db  *sqlite.DB
	org string
}

func newSQLiteDomainFixture(t *testing.T, domains ...*core.Domain) sqliteDomainFixture {
	t.Helper()
	ctx := context.Background()
	db := openSharedNameTestDB(t)
	owner := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	org := &core.Org{Slug: "org1", Name: "Org One"}
	if err := db.System().CreateOrg(ctx, org, owner.ID, &core.OrgKey{WrappedDEK: []byte("wrapped"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	os := db.Org(org.ID)
	project := &core.Project{Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ProjectID: project.ID, Slug: "web", Name: "web", Port: 8080}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	for _, d := range domains {
		d.ServiceID, d.EnvironmentID = svc.ID, env.ID
		if err := os.CreateDomain(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	return sqliteDomainFixture{db: db, org: org.ID}
}

// putCert stores a certificate for host as the previous release would have.
func (f sqliteDomainFixture) putCert(t *testing.T, host string, issued, renewAfter, notAfter time.Time) {
	t.Helper()
	iss := &fakeIssuer{now: func() time.Time { return issued }, validity: notAfter.Sub(issued)}
	certPEM, keyPEM, err := iss.Obtain(context.Background(), []string{host}, false)
	if err != nil {
		t.Fatal(err)
	}
	id := CertID(host)
	cipher, nonce, _ := fakeKeys{}.SealCertKey(id, keyPEM)
	if err := f.db.System().UpsertCertificate(context.Background(), &core.Certificate{ID: id, Domains: []string{host}, CertPEM: certPEM,
		KeyCipher: cipher, KeyNonce: nonce, NotAfter: notAfter, RenewAfter: renewAfter, UpdatedAt: issued}); err != nil {
		t.Fatal(err)
	}
}

func (f sqliteDomainFixture) domain(t *testing.T, host string) core.Domain {
	t.Helper()
	ds, err := f.db.System().AllDomains(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Hostname == host {
			return d
		}
	}
	t.Fatalf("no domain %s", host)
	return core.Domain{}
}

// TestUpgradeFromPreviousRelease starts the new manager on rows the previous release wrote:
// issued certificates must keep working and never be reordered because of the new DNS gate,
// and rows left waiting get their first check right away.
func TestUpgradeFromPreviousRelease(t *testing.T) {
	const host = "shop.example.org"
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		status   string          // cert_status left by the previous release
		cert     string          // "", "valid" (renewal not due) or "due" (renewal due, still valid)
		dns      *core.DomainDNS // persisted dns_state
		check    string          // what DNS says now
		verify   bool            // the verifier runs before the first sync after the restart
		first    []string        // orders by the first sync after the restart
		after    []string        // orders once the verifier has run
		status1  string          // cert_status after the first sync
		final    string          // cert_status at the end
		warnings int
	}{
		{name: "issued, renewal not due, DNS now fails", status: "issued", cert: "valid", check: core.DomainDNSInvalid, verify: true,
			status1: "issued", final: "issued"},
		{name: "issued, renewal not due, DNS passes", status: "issued", cert: "valid", check: core.DomainDNSValid,
			status1: "issued", final: "issued"},
		{name: "issued, renewal due, DNS fails", status: "issued", cert: "due", check: core.DomainDNSInvalid, verify: true,
			first: []string{host}, status1: "issued", final: "issued", warnings: 1},
		{name: "issued, renewal due, before the first check", status: "issued", cert: "due", check: core.DomainDNSInvalid,
			first: []string{host}, status1: "issued", final: "issued"},
		{name: "left waiting_dns without a state", status: "waiting_dns", check: core.DomainDNSValid,
			after: []string{host}, status1: "waiting_dns", final: "issued"},
		{name: "left pending without a state, DNS fails", status: "pending", check: core.DomainDNSNotFound,
			status1: "waiting_dns", final: "waiting_dns"},
		{name: "fresh persisted pass orders before the verifier runs", status: "waiting_dns",
			dns: &core.DomainDNS{Status: core.DomainDNSValid, CheckedAt: now.Add(-time.Hour)}, check: core.DomainDNSInvalid,
			first: []string{host}, status1: "issued", final: "issued"},
		{name: "stale persisted pass waits for a new check", status: "waiting_dns",
			dns: &core.DomainDNS{Status: core.DomainDNSValid, CheckedAt: now.Add(-3 * time.Hour)}, check: core.DomainDNSInvalid,
			status1: "waiting_dns", final: "waiting_dns"},
		{name: "fresh persisted failure waits", status: "waiting_dns",
			dns: &core.DomainDNS{Status: core.DomainDNSNotFound, CheckedAt: now.Add(-time.Minute)}, check: core.DomainDNSValid,
			after: []string{host}, status1: "waiting_dns", final: "issued"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSQLiteDomainFixture(t, &core.Domain{Hostname: host, CertStatus: tt.status, DNS: tt.dns})
			switch tt.cert {
			case "valid":
				f.putCert(t, host, now.Add(-10*24*time.Hour), now.Add(50*24*time.Hour), now.Add(80*24*time.Hour))
			case "due":
				f.putCert(t, host, now.Add(-85*24*time.Hour), now.Add(-25*24*time.Hour), now.Add(5*24*time.Hour))
			}
			clk := &clock{t: now}
			iss := &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}
			chk := newScriptedDNS()
			chk.set(host, tt.check)
			m := NewWithIssuer(Config{Now: clk.now, DomainDNS: chk.check}, f.db, fakeKeys{}, nil, iss)
			if tt.verify {
				m.verifier.setExempt(map[string]bool{}) // what the first sync would set
				verify(t, m)
			}
			sync1(t, m)
			if got := iss.takeCalls(); !slices.Equal(got, tt.first) {
				t.Fatalf("first sync ordered %v, want %v", got, tt.first)
			}
			if s := f.domain(t, host).CertStatus; s != tt.status1 {
				t.Fatalf("after the first sync: %s, want %s", s, tt.status1)
			}
			verify(t, m)
			if d := f.domain(t, host); d.DNS == nil || d.DNS.Status != tt.check || d.DNS.CheckedAt.IsZero() {
				t.Fatalf("persisted dns_state = %+v", d.DNS)
			}
			sync1(t, m)
			if got := iss.takeCalls(); !slices.Equal(got, tt.after) {
				t.Fatalf("sync after the check ordered %v, want %v", got, tt.after)
			}
			// Redeploys and route changes resync many times; nothing is ordered again.
			for range 5 {
				m.DomainsChanged()
				kicked(m)
				clk.t = clk.t.Add(10 * time.Minute)
				verify(t, m)
				sync1(t, m)
			}
			if got := iss.takeCalls(); len(got) != 0 {
				t.Fatalf("resyncs ordered %v", got)
			}
			if s := f.domain(t, host).CertStatus; s != tt.final {
				t.Fatalf("final status %s, want %s", s, tt.final)
			}
			if n := len(dnsAudit(t, f.db, f.org, "domain.certificate_renewal_dns_warning")); n != tt.warnings {
				t.Fatalf("renewal warnings = %d, want %d", n, tt.warnings)
			}
			for _, e := range dnsAudit(t, f.db, f.org, "domain.dns_status") {
				if e["hostname"] != host || strings.Contains(e["to"].(string), " ") {
					t.Fatalf("audit %v", e)
				}
			}
		})
	}
}

// The panel's own name (set in the UI) and a custom domain on the main node, whose address is
// the panel's --public-ip, keep working after the upgrade with the production checker.
func TestUpgradePanelAndMainNode(t *testing.T) {
	const host = "app.example.org"
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	f := newSQLiteDomainFixture(t, &core.Domain{Hostname: host, CertStatus: "pending"})
	clk := &clock{t: now}
	iss := &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}
	checker := DomainDNSChecker{
		// The main node is the only ingress; its address is also passed as --public-ip.
		Nodes:          dnsTestNodes{{Name: "main", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.10"}},
		Resolver:       fakeResolver{answers: map[string]DNSAnswer{host + "|A": {Addrs: addrs("203.0.113.10")}}},
		Prober:         &fakeProber{v4: refused, v6: refused},
		ExtraAddresses: []string{"203.0.113.10"},
	}
	m := NewWithIssuer(Config{Now: clk.now, DomainDNS: checker.Check, ExtraHostsFunc: func() []string { return []string{"panel.example.org"} }},
		f.db, fakeKeys{}, nil, iss)
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{"panel.example.org"}) {
		t.Fatalf("first sync ordered %v", got)
	}
	verify(t, m)
	d := f.domain(t, host)
	if d.DNS == nil || d.DNS.Status != core.DomainDNSValid || d.DNS.Verification != "direct" ||
		!slices.Equal(d.DNS.Expected, []core.DomainDNSRecord{{Type: "A", Name: "app", Value: "203.0.113.10", Node: "main"}}) {
		t.Fatalf("dns_state = %+v", d.DNS)
	}
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{host}) {
		t.Fatalf("orders = %v", got)
	}
	for range 3 {
		clk.t = clk.t.Add(time.Hour)
		verify(t, m)
		sync1(t, m)
	}
	if got := iss.takeCalls(); len(got) != 0 {
		t.Fatalf("resyncs ordered %v", got)
	}
	if s := f.domain(t, host).CertStatus; s != "issued" {
		t.Fatalf("status %s", s)
	}
}
