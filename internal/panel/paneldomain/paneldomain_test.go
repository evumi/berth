package paneldomain

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/panelurl"
)

type fakeResolver struct {
	answers map[string][]string
	fail    map[string]bool
}

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if f.fail[host] {
		return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
	}
	ips, ok := f.answers[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var out []netip.Addr
	for _, ip := range ips {
		out = append(out, netip.MustParseAddr(ip))
	}
	return out, nil
}

func newService(t *testing.T, nodes []core.Node, res fakeResolver, publicIP string) (*Service, *memstore.Store, *panelurl.Provider) {
	t.Helper()
	st := memstore.New()
	for i := range nodes {
		if err := st.System().UpsertNode(context.Background(), &nodes[i]); err != nil {
			t.Fatal(err)
		}
	}
	pu := panelurl.New(panelurl.State{Bootstrap: "", Local: "http://10.0.0.5:7000"})
	s := New(Config{Store: st.System(), Provider: pu, Local: "http://10.0.0.5:7000", PublicIP: publicIP, ACME: true,
		ReservedHosts: []string{"derp.example.com"}, Resolver: res})
	if err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, st, pu
}

func TestCheckDNS(t *testing.T) {
	nodes := []core.Node{
		{ID: "n1", Name: "edge-a", Status: core.NodeOnline, Ingress: true, PublicIP: "203.0.113.10"},
		{ID: "n2", Name: "edge-b", Status: core.NodeOnline, Ingress: true, PublicIP: "203.0.113.20", PublicAddress: "lb.example.net"},
		{ID: "n3", Name: "edge-down", Status: core.NodeOffline, Ingress: true, PublicIP: "203.0.113.30"},
		{ID: "n4", Name: "worker", Status: core.NodeOnline, Worker: true, PublicIP: "203.0.113.40"},
		{ID: "n5", Name: "edge-v6", Status: core.NodeOnline, Ingress: true, PublicAddress: "2001:db8::1"},
	}
	res := fakeResolver{answers: map[string][]string{
		"a.example.com":       {"203.0.113.10"},
		"b.example.com":       {"198.51.100.1", "203.0.113.20"}, // one of several answers is enough
		"lb.example.net":      {"192.0.2.50"},
		"viadns.example.com":  {"192.0.2.50"}, // the override's own resolution counts
		"offline.example.com": {"203.0.113.30"},
		"worker.example.com":  {"203.0.113.40"},
		"v6.example.com":      {"2001:db8::1"},
		"proxied.example.com": {"104.16.0.1"},
		"flag.example.com":    {"198.51.100.77"},
		"empty.example.com":   {},
	}, fail: map[string]bool{"servfail.example.com": true}}
	s, _, _ := newService(t, nodes, res, "198.51.100.77")
	for _, tc := range []struct {
		domain, status string
	}{
		{"a.example.com", DNSOK},
		{"B.Example.com.", DNSOK},
		{"viadns.example.com", DNSOK},
		{"v6.example.com", DNSOK},
		{"flag.example.com", DNSOK},
		{"offline.example.com", DNSMismatch},
		{"worker.example.com", DNSMismatch},
		{"proxied.example.com", DNSMismatch},
		{"nxdomain.example.com", DNSNotFound},
		{"empty.example.com", DNSNotFound},
		{"servfail.example.com", DNSError},
	} {
		r, err := s.CheckDNS(context.Background(), tc.domain)
		if err != nil {
			t.Fatalf("%s: %v", tc.domain, err)
		}
		if r.Status != tc.status || r.Message == "" {
			t.Errorf("%s: %+v, want %s", tc.domain, r, tc.status)
		}
	}
	r, _ := s.CheckDNS(context.Background(), "proxied.example.com")
	if !strings.Contains(r.Message, "104.16.0.1") || !strings.Contains(r.Message, "203.0.113.10") {
		t.Fatalf("mismatch message: %s", r.Message)
	}
	want := map[string]string{"203.0.113.10": "edge-a", "192.0.2.50": "edge-b", "203.0.113.20": "edge-b", "2001:db8::1": "edge-v6", "198.51.100.77": ""}
	if len(r.Expected) != len(want) {
		t.Fatalf("expected = %+v", r.Expected)
	}
	for _, e := range r.Expected {
		if n, ok := want[e.IP]; !ok || n != e.Node {
			t.Errorf("expected %+v", e)
		}
	}

	// No ingress node and no usable --public-ip: nothing to compare with.
	s2, _, _ := newService(t, nil, res, "0.0.0.0")
	if r, _ := s2.CheckDNS(context.Background(), "a.example.com"); r.Status != DNSNoNodes {
		t.Fatalf("no ingress: %+v", r)
	}
	if _, err := s2.CheckDNS(context.Background(), "*.example.com"); err == nil {
		t.Fatal("wildcard accepted")
	}
}

func TestValidDomain(t *testing.T) {
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"berth.example.com", true},
		{"a-b.c.example.co.uk", true},
		{"xn--bcher-kva.example", true},
		{"panel.1.2.3.4.sslip.io", true},
		{"", false},
		{"berth", false},
		{"*.example.com", false},
		{"berth.*.com", false},
		{"203.0.113.1", false},
		{"[2001:db8::1]", false},
		{"2001:db8::1", false},
		{"berth.example.com:443", false},
		{"https://berth.example.com", false},
		{"berth.example.com/x", false},
		{"user@berth.example.com", false},
		{"localhost", false},
		{"app.localhost", false},
		{"-bad.example.com", false},
		{"bad-.example.com", false},
		{"under_score.example.com", false},
		{"berth.example.123", false},
		{"a..example.com", false},
		{strings.Repeat("a", 64) + ".example.com", false},
		{strings.Repeat("abcdefghi.", 26) + "com", false},
	} {
		if got := validDomain(NormalizeDomain(tc.in)) == ""; got != tc.ok {
			t.Errorf("%q: valid=%v, want %v", tc.in, got, tc.ok)
		}
	}
}

func TestPutSwitchDelete(t *testing.T) {
	ctx := context.Background()
	nodes := []core.Node{{ID: "n1", Name: "edge", Status: core.NodeOnline, Ingress: true, PublicIP: "203.0.113.10"}}
	res := fakeResolver{answers: map[string][]string{"one.example.com": {"203.0.113.10"}, "two.example.com": {"203.0.113.10"}, "far.example.com": {"192.0.2.1"}}}
	s, st, pu := newService(t, nodes, res, "")
	changes := 0
	pu.Subscribe(func() { changes++ })

	_, err := s.Put(ctx, PutRequest{Domain: "derp.example.com", SkipDNSCheck: true})
	var ie *InputError
	if !errors.As(err, &ie) || ie.Field != "domain" {
		t.Fatalf("reserved host: %v", err)
	}
	must(t, st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d1", ServiceID: "s", EnvironmentID: "e", Hostname: "taken.example.com"}))
	if _, err := s.Put(ctx, PutRequest{Domain: "taken.example.com", SkipDNSCheck: true}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("tenant domain: %v", err)
	}
	if _, err := s.Put(ctx, PutRequest{Domain: "far.example.com"}); !errors.As(err, &ie) || !strings.Contains(ie.Message, "192.0.2.1") {
		t.Fatalf("dns mismatch: %v", err)
	}
	if v, err := s.Put(ctx, PutRequest{Domain: "far.example.com", SkipDNSCheck: true}); err != nil || v.Domain != "far.example.com" {
		t.Fatalf("skip dns: %v %+v", err, v)
	}
	v, err := s.Put(ctx, PutRequest{Domain: "one.example.com"})
	if err != nil || v.Cert.Status != "pending" || v.PanelURL != "http://10.0.0.5:7000" {
		t.Fatalf("put: %v %+v", err, v)
	}
	if _, err := s.Switch(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("switch before issuance: %v", err)
	}
	must(t, st.System().UpsertCertificate(ctx, &core.Certificate{ID: certs.CertID("one.example.com"), Domains: []string{"one.example.com"},
		CertPEM: []byte("x"), NotAfter: time.Now().Add(time.Hour)}))
	v, err = s.Switch(ctx)
	if err != nil || v.Active != "one.example.com" || pu.URL() != "https://one.example.com" || pu.Public() != "https://one.example.com" {
		t.Fatalf("switch: %v %+v", err, v)
	}
	// An expired certificate does not count.
	if _, err := s.Put(ctx, PutRequest{Domain: "two.example.com"}); err != nil {
		t.Fatal(err)
	}
	must(t, st.System().UpsertCertificate(ctx, &core.Certificate{ID: certs.CertID("two.example.com"), Domains: []string{"two.example.com"},
		CertPEM: []byte("x"), NotAfter: time.Now().Add(-time.Hour)}))
	if _, err := s.Switch(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("switch with an expired cert: %v", err)
	}
	if got := pu.Hosts(); len(got) != 2 || pu.URL() != "https://one.example.com" {
		t.Fatalf("while two waits: %v %s", got, pu.URL())
	}
	// A restart restores the same state.
	s2 := New(Config{Store: st.System(), Provider: panelurl.New(panelurl.State{}), Local: "http://10.0.0.5:7000", ACME: true})
	must(t, s2.Load(ctx))
	if s2.c.Provider.URL() != "https://one.example.com" || len(s2.c.Provider.Hosts()) != 2 {
		t.Fatalf("reload: %s %v", s2.c.Provider.URL(), s2.c.Provider.Hosts())
	}
	must(t, s.Delete(ctx))
	if pu.URL() != "http://10.0.0.5:7000" || len(pu.Hosts()) != 0 {
		t.Fatalf("delete: %s %v", pu.URL(), pu.Hosts())
	}
	if changes < 4 {
		t.Fatalf("subscribers called %d times", changes)
	}
}

// A stored value that is not a valid name (edited by hand, older bug) is ignored, never put
// into routes or install commands.
func TestLoadIgnoresInvalidStoredNames(t *testing.T) {
	st := memstore.New()
	must(t, st.System().PutSystemSetting(context.Background(), SettingKey, []byte(`{"domain":"x.example.com; rm -rf /","active":"Evil.Example.com"}`)))
	pu := panelurl.New(panelurl.State{})
	s := New(Config{Store: st.System(), Provider: pu, Local: "http://127.0.0.1:7000"})
	must(t, s.Load(context.Background()))
	if pu.URL() != "http://127.0.0.1:7000" || len(pu.Hosts()) != 0 {
		t.Fatalf("loaded %s %v", pu.URL(), pu.Hosts())
	}
}

func TestCertViewStates(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	s := New(Config{Store: st.System(), Provider: panelurl.New(panelurl.State{}), ACME: true})
	all, _ := st.System().Certificates(ctx)
	if v := s.certView("p.example.com", all); v.Status != "pending" {
		t.Fatalf("%+v", v)
	}
	retry := time.Now().Add(10 * time.Minute)
	s.ReportCert("P.example.com.", certs.HostStatus{Status: "failed", Error: "rate limited", RetryAt: retry})
	if v := s.certView("p.example.com", all); v.Status != "failed" || v.Error != "rate limited" || !v.RetryAt.Equal(retry) {
		t.Fatalf("%+v", v)
	}
	must(t, st.System().UpsertCertificate(ctx, &core.Certificate{ID: certs.CertID("p.example.com"), CertPEM: []byte("x"), NotAfter: time.Now().Add(time.Hour)}))
	all, _ = st.System().Certificates(ctx)
	if v := s.certView("p.example.com", all); v.Status != "issued" || v.Error != "rate limited" {
		t.Fatalf("renewal failure keeps issued: %+v", v)
	}
	off := New(Config{Store: st.System(), Provider: panelurl.New(panelurl.State{})})
	if v := off.certView("q.example.com", all); v.Status != "disabled" {
		t.Fatalf("no acme: %+v", v)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
