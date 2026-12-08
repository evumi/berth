package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/panelurl"
)

type mapResolver map[string][]string

func (m mapResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	ips, ok := m[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var out []netip.Addr
	for _, ip := range ips {
		out = append(out, netip.MustParseAddr(ip))
	}
	return out, nil
}

func panelDomainHarness(t *testing.T) (*harness, *world, *panelurl.Provider, *paneldomain.Service) {
	t.Helper()
	pu := panelurl.New(panelurl.State{Local: "http://203.0.113.7:7000"})
	var pd *paneldomain.Service
	h := newHarness(t, func(d *Deps) {
		pd = paneldomain.New(paneldomain.Config{
			Store: d.Store.System(), Provider: pu, Local: "http://203.0.113.7:7000", ACME: true,
			ReservedHosts: []string{"mesh.example.com"}, GRPCAddress: "203.0.113.7:7001",
			Resolver: mapResolver{"berth.example.com": {"203.0.113.7"}, "elsewhere.example.com": {"198.51.100.1"},
				"next.example.com": {"203.0.113.7"}},
		})
		d.PanelURL, d.PanelDomain = pu, pd
		d.ReservedHosts = []string{"mesh.example.com"}
	})
	w := setupWorld(t, h)
	must(t, h.db.System().UpsertNode(context.Background(), &core.Node{ID: "nod_in", Name: "edge-1", Status: core.NodeOnline, Ingress: true, PublicIP: "203.0.113.7"}))
	return h, w, pu, pd
}

// Only platform admins (owners of the first org) reach the panel domain; a member of that org
// and the owner of another org get 403 on every route.
func TestPanelDomainPlatformAdminOnly(t *testing.T) {
	h, w, _, _ := panelDomainHarness(t)
	member := h.login("member@example.com", "member password")
	h.createUser("other@example.com", "other password")
	other := h.login("other@example.com", "other password")
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, nil)
	routes := []struct{ method, path string }{
		{"GET", "/platform/panel-domain"},
		{"PUT", "/platform/panel-domain"},
		{"DELETE", "/platform/panel-domain"},
		{"POST", "/platform/panel-domain/switch"},
		{"POST", "/platform/panel-domain/dns-check"},
	}
	for _, c := range []*client{member, other} {
		for _, r := range routes {
			c.must(403, r.method, r.path, map[string]string{"domain": "berth.example.com"}, nil)
		}
	}
	anon := h.client()
	if r := anon.do("GET", "/platform/panel-domain", nil); r.status != 401 {
		t.Fatalf("anonymous: %d", r.status)
	}
	w.owner.must(200, "GET", "/platform/panel-domain", nil, nil)
}

func TestPanelDomainFlow(t *testing.T) {
	h, w, pu, pd := panelDomainHarness(t)
	c := w.owner
	ctx := context.Background()

	var dns paneldomain.DNSResult
	c.must(200, "POST", "/platform/panel-domain/dns-check", map[string]string{"domain": "elsewhere.example.com"}, &dns)
	if dns.Status != paneldomain.DNSMismatch || dns.Resolved[0] != "198.51.100.1" || dns.Expected[0].IP != "203.0.113.7" || dns.Expected[0].Node != "edge-1" {
		t.Fatalf("dns = %+v", dns)
	}
	for _, bad := range []string{"*.example.com", "203.0.113.7", "berth", "https://berth.example.com", "berth.example.com:443", "localhost", "-x.example.com", "mesh.example.com"} {
		if r := c.do("PUT", "/platform/panel-domain", map[string]string{"domain": bad}); r.status != 422 || !strings.Contains(string(r.body), `"field":"domain"`) {
			t.Errorf("%q: %d %s", bad, r.status, r.body)
		}
	}
	// A service's domain (setupWorld created shop.example.com) cannot become the panel's.
	if r := c.do("PUT", "/platform/panel-domain", map[string]any{"domain": "shop.example.com", "skip_dns_check": true}); r.status != 409 {
		t.Fatalf("tenant domain: %d %s", r.status, r.body)
	}
	// DNS must match unless skipped.
	if r := c.do("PUT", "/platform/panel-domain", map[string]string{"domain": "elsewhere.example.com"}); r.status != 422 || !strings.Contains(string(r.body), "198.51.100.1") {
		t.Fatalf("mismatch: %d %s", r.status, r.body)
	}
	if r := c.do("PUT", "/platform/panel-domain", map[string]any{"domain": "berth.example.com", "https_only": true}); r.status != 422 || !strings.Contains(string(r.body), "https_only") {
		t.Fatalf("https_only before switch: %d %s", r.status, r.body)
	}

	var v paneldomain.View
	c.must(200, "GET", "/platform/panel-domain", nil, &v)
	if v.Domain != "" || v.Cert.Status != "none" || v.PanelURL != "http://203.0.113.7:7000" {
		t.Fatalf("initial: %+v", v)
	}
	c.must(200, "PUT", "/platform/panel-domain", map[string]string{"domain": "Berth.Example.com."}, &v)
	if v.Domain != "berth.example.com" || v.Active != "" || v.Cert.Status != "pending" || v.PanelURL != "http://203.0.113.7:7000" || v.GRPCAddress != "203.0.113.7:7001" || v.UpdatedAt.IsZero() {
		t.Fatalf("after put: %+v", v)
	}
	// Routed and reserved at once, the URL unchanged until the switch.
	if got := pu.Hosts(); len(got) != 1 || got[0] != "berth.example.com" || pu.URL() != "http://203.0.113.7:7000" {
		t.Fatalf("provider: %v %s", got, pu.URL())
	}
	if r := c.do("POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": "berth.example.com"}); r.status != 422 {
		t.Fatalf("tenant took the panel domain: %d %s", r.status, r.body)
	}
	// No certificate yet: no switch.
	if r := c.do("POST", "/platform/panel-domain/switch", nil); r.status != 409 {
		t.Fatalf("switch without cert: %d %s", r.status, r.body)
	}
	pd.ReportCert("berth.example.com", certs.HostStatus{Status: "failed", Error: "acme: 403 unauthorized", RetryAt: time.Now().Add(5 * time.Minute)})
	c.must(200, "GET", "/platform/panel-domain", nil, &v)
	if v.Cert.Status != "failed" || v.Cert.Error == "" || v.Cert.RetryAt.IsZero() {
		t.Fatalf("failed cert: %+v", v.Cert)
	}
	issue(t, h, "berth.example.com")
	c.must(200, "GET", "/platform/panel-domain", nil, &v)
	if v.Cert.Status != "issued" || v.Cert.NotAfter.IsZero() {
		t.Fatalf("issued cert: %+v", v.Cert)
	}
	c.must(200, "POST", "/platform/panel-domain/switch", nil, &v)
	if v.Active != "berth.example.com" || v.PanelURL != "https://berth.example.com" || pu.URL() != "https://berth.example.com" {
		t.Fatalf("after switch: %+v", v)
	}
	c.must(409, "POST", "/platform/panel-domain/switch", nil, nil)
	c.must(200, "PUT", "/platform/panel-domain", map[string]any{"domain": "berth.example.com", "https_only": true}, &v)
	if !v.HTTPSOnly {
		t.Fatalf("https_only: %+v", v)
	}

	// A new domain waits for its own certificate; the panel stays on the active one and both
	// names are routed.
	c.must(200, "PUT", "/platform/panel-domain", map[string]string{"domain": "next.example.com"}, &v)
	if v.Domain != "next.example.com" || v.Active != "berth.example.com" || v.ActiveCert == nil || v.ActiveCert.Status != "issued" || pu.URL() != "https://berth.example.com" {
		t.Fatalf("pending change: %+v", v)
	}
	if got := pu.Hosts(); len(got) != 2 {
		t.Fatalf("hosts during change: %v", got)
	}

	// Removing it goes back to the listener URL and frees the names.
	c.must(204, "DELETE", "/platform/panel-domain", nil, nil)
	if pu.URL() != "http://203.0.113.7:7000" || len(pu.Hosts()) != 0 {
		t.Fatalf("after delete: %s %v", pu.URL(), pu.Hosts())
	}
	if _, err := h.db.System().SystemSetting(ctx, paneldomain.SettingKey); err == nil {
		t.Fatal("setting still stored")
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": "berth.example.com"}, nil)

	// Every change is audited in the platform org.
	var log list[core.AuditEntry]
	c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &log)
	seen := map[string]int{}
	for _, e := range log.Items {
		seen[e.Action]++
	}
	if seen["platform.panel_domain.set"] != 3 || seen["platform.panel_domain.switch"] != 1 || seen["platform.panel_domain.delete"] != 1 {
		t.Fatalf("audit: %v", seen)
	}
}

func issue(t *testing.T, h *harness, host string) {
	t.Helper()
	must(t, h.db.System().UpsertCertificate(context.Background(), &core.Certificate{ID: certs.CertID(host), Domains: []string{host},
		CertPEM: []byte("pem"), KeyCipher: []byte{1}, KeyNonce: []byte{1}, NotAfter: time.Now().Add(90 * 24 * time.Hour), RenewAfter: time.Now().Add(60 * 24 * time.Hour)}))
}

// Cookies are Secure only on a request that reached the panel over TLS under a panel
// hostname; the IP:port recovery path keeps plain cookies (a browser drops Secure ones on
// http).
func TestPanelDomainCookieSecurePerHost(t *testing.T) {
	pu := panelurl.New(panelurl.State{Local: "http://203.0.113.7:7000", Active: "berth.example.com"})
	h := newHarness(t, func(d *Deps) { d.PanelURL = pu })
	setupWorld(t, h)
	login := func(host string) *http.Response {
		r := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"email":"owner@example.com","password":"correct horse battery"}`))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = "192.0.2.1:1234"
		rec := httptest.NewRecorder()
		h.s.routes().ServeHTTP(rec, r)
		return rec.Result()
	}
	for _, tc := range []struct {
		host   string
		secure bool
	}{{"berth.example.com", true}, {"BERTH.example.com:443", true}, {"berth.example.com:7000", false}, {"203.0.113.7:7000", false}, {"127.0.0.1:7000", false}} {
		res := login(tc.host)
		if res.StatusCode != 200 {
			t.Fatalf("%s: login %d", tc.host, res.StatusCode)
		}
		for _, ck := range res.Cookies() {
			if ck.Secure != tc.secure {
				t.Errorf("%s: cookie %s secure=%v", tc.host, ck.Name, ck.Secure)
			}
			hasHostPrefix := strings.HasPrefix(ck.Name, "__Host-")
			if hasHostPrefix != tc.secure {
				t.Errorf("%s: cookie %s __Host- prefix=%v, want %v", tc.host, ck.Name, hasHostPrefix, tc.secure)
			}
			if tc.secure && ck.Path != "/" {
				t.Errorf("%s: __Host- cookie %s path=%q, want /", tc.host, ck.Name, ck.Path)
			}
		}
	}

	// A tossed unprefixed berth_session cookie must be ignored on a secure panel host,
	// whereas the __Host-berth_session cookie authenticates normally.
	res := login("berth.example.com")
	var hostSess *http.Cookie
	for _, ck := range res.Cookies() {
		if ck.Name == "__Host-berth_session" {
			hostSess = ck
		}
	}
	if hostSess == nil {
		t.Fatal("expected __Host-berth_session on secure panel host")
	}
	tossed := httptest.NewRequest("GET", "/api/v1/me", nil)
	tossed.Host = "berth.example.com"
	tossed.AddCookie(&http.Cookie{Name: "berth_session", Value: hostSess.Value})
	rec := httptest.NewRecorder()
	h.s.routes().ServeHTTP(rec, tossed)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tossed plain cookie on secure host: status %d, want 401", rec.Code)
	}
	valid := httptest.NewRequest("GET", "/api/v1/me", nil)
	valid.Host = "berth.example.com"
	valid.AddCookie(&http.Cookie{Name: "berth_session", Value: "evil-tossed"})
	valid.AddCookie(hostSess)
	rec = httptest.NewRecorder()
	h.s.routes().ServeHTTP(rec, valid)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid __Host- cookie with tossed sibling cookie: status %d, want 200", rec.Code)
	}
}

// The terminal's Origin check accepts the old and the new panel origin while a switch is in
// progress, and the request's own host.
func TestPanelDomainOriginsDuringSwitch(t *testing.T) {
	pu := panelurl.New(panelurl.State{Bootstrap: "https://old.example.com", Active: "berth.example.com", Pending: "next.example.com"})
	s := newServer(Deps{PanelURL: pu, PanelOrigin: "https://flag.example.com"})
	for _, tc := range []struct {
		host, origin string
		ok           bool
	}{
		{"203.0.113.7:7000", "https://old.example.com", true},
		{"203.0.113.7:7000", "https://berth.example.com", true},
		{"203.0.113.7:7000", "https://next.example.com", true},
		{"203.0.113.7:7000", "https://flag.example.com", true},
		{"203.0.113.7:7000", "http://203.0.113.7:7000", true},
		{"203.0.113.7:7000", "https://evil.example.com", false},
		{"berth.example.com", "http://berth.example.com", false}, // https host, http origin
		{"berth.example.com", "https://berth.example.com", true},
	} {
		r := httptest.NewRequest("GET", "/x", nil)
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		if got := s.sameOrigin(r); got != tc.ok {
			t.Errorf("host %s origin %s: %v, want %v", tc.host, tc.origin, got, tc.ok)
		}
	}
}
