package edge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	workerShared = "2a06:98c0:3600::103" // CF-Connecting-IP of every cross-zone Worker request
	cfPeer       = "173.245.48.5"        // in Cloudflare's published ranges
	guest        = "198.51.100.23"
)

var gwKey = core.WAFEventKey{ID: "wgk_1", Secret: "0123456789abcdef0123456789abcdef"}

func gatewayMod(eh *agentpb.EdgeHost) {
	eh.WafGatewayJson, _ = json.Marshal(core.WAFGatewayProfile{Keys: []core.WAFEventKey{gwKey}})
}

func (f *detFixture) sign(nonce, ip, method, host, target string) string {
	return core.SignWAFGateway(gwKey, f.clk.Now(), nonce, ip, method, host, target)
}

// seen records what the application was told.
type seen struct{ ip, gateway string }

func (s *seen) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.ip, s.gateway = r.Header.Get("X-Berth-Client-IP"), ""
	for k, v := range r.Header {
		if strings.EqualFold(strings.ReplaceAll(k, "_", "-"), "X-Berth-Gateway") {
			s.gateway = strings.Join(v, "|")
		}
	}
	w.WriteHeader(http.StatusOK)
}

func gatewayResult(f *detFixture) string {
	for i, n := range gatewayResultNames {
		if f.srv.gateways.results[i].Swap(0) > 0 {
			return n
		}
	}
	return ""
}

func TestGatewayAddressNeedsAValidSignature(t *testing.T) {
	app := &seen{}
	f := newDetFixture(t, Config{Transport: handlerTransport{app}}, detHost{rateHost: hostA, project: "prj_a", mod: gatewayMod}, detHost{rateHost: hostB, project: "prj_b"})
	n := 0
	nonce := func() string { n++; return fmt.Sprintf("nonce-%016d", n) }
	get := func(host, path, h string) {
		t.Helper()
		if w := f.send(call{host: host, path: path, client: cfPeer, hdr: map[string]string{"CF-Connecting-IP": workerShared, core.WAFGatewayHeader: h}}); w.Code != 200 {
			t.Fatalf("code %d", w.Code)
		}
		if app.gateway != "" {
			t.Fatalf("the application got the signature: %q", app.gateway)
		}
	}
	f.clk.Advance(time.Minute)
	first := f.sign(nonce(), guest, "GET", hostA.host, "/a?x=1")
	get(hostA.host, "/a?x=1", first)
	if app.ip != guest || gatewayResult(f) != "verified" {
		t.Fatalf("client %q", app.ip)
	}
	other := core.WAFEventKey{ID: gwKey.ID, Secret: strings.Repeat("z", 32)}
	for _, c := range []struct{ name, header, want string }{
		{"the same again", first, "replayed"},
		{"another path", f.sign(nonce(), guest, "GET", hostA.host, "/b"), "bad_signature"},
		{"another query", f.sign(nonce(), guest, "GET", hostA.host, "/a?x=2"), "bad_signature"},
		{"another method", f.sign(nonce(), guest, "POST", hostA.host, "/a?x=1"), "bad_signature"},
		{"another host", f.sign(nonce(), guest, "GET", hostB.host, "/a?x=1"), "bad_signature"},
		{"another address", strings.Replace(f.sign(nonce(), guest, "GET", hostA.host, "/a?x=1"), guest, "198.51.100.99", 1), "bad_signature"},
		{"another secret", core.SignWAFGateway(other, f.clk.Now(), nonce(), guest, "GET", hostA.host, "/a?x=1"), "bad_signature"},
		{"old", core.SignWAFGateway(gwKey, f.clk.Now().Add(-61*time.Second), nonce(), guest, "GET", hostA.host, "/a?x=1"), "stale"},
		{"from the future", core.SignWAFGateway(gwKey, f.clk.Now().Add(61*time.Second), nonce(), guest, "GET", hostA.host, "/a?x=1"), "stale"},
		{"unknown key", core.SignWAFGateway(core.WAFEventKey{ID: "wgk_x", Secret: gwKey.Secret}, f.clk.Now(), nonce(), guest, "GET", hostA.host, "/a?x=1"), "unknown_key"},
		{"no signature", "ip=" + guest, "malformed"},
		{"bare address", guest, "malformed"},
	} {
		get(hostA.host, "/a?x=1", c.header)
		if got := gatewayResult(f); app.ip == guest || got != c.want {
			t.Errorf("%s: client %q, result %q, want %q", c.name, app.ip, got, c.want)
		}
	}
	// A host without keys believes nobody, and passes the header on to nobody.
	get(hostB.host, "/a?x=1", f.sign(nonce(), guest, "GET", hostB.host, "/a?x=1"))
	if app.ip == guest {
		t.Fatal("a host without a gateway took its word")
	}
}

func TestGatewayHeaderTwiceOrSpelledOtherwise(t *testing.T) {
	app := &seen{}
	f := newDetFixture(t, Config{Transport: handlerTransport{app}}, detHost{rateHost: hostA, project: "prj_a", mod: gatewayMod})
	f.clk.Advance(time.Minute)
	r := httptest.NewRequest("GET", "http://"+hostA.host+"/", nil)
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", attacker)
	r.Header["X-Berth-Gateway"] = []string{f.sign("nonce-aaaaaaaaaaaa", guest, "GET", hostA.host, "/")}
	r.Header["X_berth_gateway"] = []string{"ip=203.0.113.1"}
	f.srv.ServeHTTP(httptest.NewRecorder(), r)
	if app.ip != attacker || app.gateway != "" || gatewayResult(f) != "malformed" {
		t.Fatalf("client %q, header %q", app.ip, app.gateway)
	}
}

// A replay is refused for as long as the signature is fresh, whatever generation its nonce is in.
func TestGatewayNonces(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var n gatewayNonces
	n.init(now)
	for i := range 20 {
		at := now.Add(time.Duration(i) * 20 * time.Second)
		if got := n.claim("k", fmt.Sprint(i), at); got != gatewayVerified {
			t.Fatalf("%d: %d", i, got)
		}
		for j := max(0, i-6); j <= i; j++ { // 2 minutes back: the widest a signature can be used
			if got := n.claim("k", fmt.Sprint(j), at); got != gatewayReplayed {
				t.Fatalf("nonce %d again at step %d: %d", j, i, got)
			}
		}
	}
	if held := len(n.cur) + len(n.old); held > 13 {
		t.Fatalf("%d nonces kept", held)
	}
	n.perKey["k"] = gatewayNonceKeyMax
	if n.claim("k", "new", now.Add(6*time.Minute+30*time.Second)) != gatewayFull {
		t.Fatal("no bound")
	}
}

func events(f *detFixture, w *fakeWAF) []core.WAFEvent { out := w.events; w.events = nil; return out }

// The requests of a cross-zone Worker all carry one address of Cloudflare's. It is inspected like
// any other, said to be shared, and never judged, however many requests and hits it has.
func TestWorkerAddressIsSharedNotAVisitor(t *testing.T) {
	waf := &fakeWAF{action: "log"} // every request hits a SQL injection rule
	profile := func(eh *agentpb.EdgeHost) {
		p := core.DefaultWAFPlatform()
		p.Enabled = true
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		p.ClientIP = cloudflareClientIP // as the panel fills it in
		eh.WafProfileJson, _ = json.Marshal(core.EffectiveWAF(p, s, core.EnvProduction, nil))
		gatewayMod(eh)
	}
	f := newDetFixture(t, Config{WAF: waf}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: profile})
	f.clk.Advance(time.Minute)
	hdr := func(extra ...string) map[string]string {
		h := map[string]string{"CF-Connecting-IP": workerShared, "Content-Type": "text/plain; charset=UTF-8", "X-Request-Id": "req-1",
			"Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
		for i := 0; i < len(extra); i += 2 {
			h[extra[i]] = extra[i+1]
		}
		return h
	}
	// What gets any one visitor banned (slowScan), at four times the pace.
	worker := func(i int, extra ...string) *httptest.ResponseRecorder {
		c := slowScan(i)
		c.client = cfPeer
		model := c.hdr["X-Model"]
		c.hdr = hdr(append(extra, "X-Model", model)...)
		return f.send(c)
	}
	f.send(call{host: hostA.host, path: "/admin/x", client: cfPeer, hdr: hdr()})
	for i := range 1000 {
		if w := worker(i); w.Header().Get("Retry-After") != "" {
			t.Fatalf("the shared address was refused: %d", w.Code)
		}
		f.clk.Advance(5 * time.Second)
	}
	if r := f.reports(); len(r) != 0 {
		t.Fatalf("judged: %+v", r)
	}
	if !waf.called {
		t.Fatal("the rules did not run")
	}
	e := events(f, waf)[0]
	if e.Source != core.WAFSourceShared || e.ClientIP != workerShared || e.PeerIP != cfPeer || e.Route != "/admin/x" || e.ContentType != "text/plain" || e.ClientRequestID != "req-1" || e.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("%+v", e)
	}
	// Headers anyone can send do not turn it into a guest, nor put hits on one.
	for range 200 {
		f.send(call{host: hostA.host, path: "/admin/x", client: cfPeer, hdr: hdr("X-Real-IP", guest, "X-Client-IP", guest, core.WAFGatewayHeader, "k=wgk_1,t=1,n=aaaaaaaaaaaaaaaaaaaa,ip="+guest+",v1="+strings.Repeat("0", 64))})
	}
	for _, e := range events(f, waf) {
		if e.ClientIP == guest || e.Source != core.WAFSourceShared {
			t.Fatalf("%+v", e)
		}
	}
	if r := f.reports(); len(r) != 0 {
		t.Fatalf("a forged header made a suspect: %+v", r)
	}
	// Signed by the gateway, the same traffic is the visitor's and counts against nobody else.
	for i := range 12 {
		c := slowScan(i)
		method := c.method
		if method == "" {
			method = "GET"
		}
		worker(i, core.WAFGatewayHeader, f.sign(fmt.Sprintf("visitor-%016d", i), guest, method, c.host, c.path))
		f.clk.Advance(5 * time.Second)
	}
	r := f.reports()
	if len(r) != 1 || r[0].Client != guest || r[0].Level == core.WAFLevelObserve {
		t.Fatalf("a verified visitor is not judged: %+v", r)
	}
	if e := events(f, waf); e[0].Source != core.WAFSourceGateway || e[0].ClientIP != guest || e[0].PeerIP != cfPeer {
		t.Fatalf("%+v", e[0])
	}
	// ... and alone: others behind the same Worker go on.
	sig := f.sign("somebody-else-0001", "198.51.100.77", "GET", hostA.host, "/healthz")
	if w := f.send(call{host: hostA.host, path: "/healthz", client: cfPeer, hdr: hdr(core.WAFGatewayHeader, sig)}); w.Code != 200 {
		t.Fatalf("another guest: %d", w.Code)
	}
}

func TestClientSources(t *testing.T) {
	forwarded := func(eh *agentpb.EdgeHost) {
		p := core.DefaultWAFPlatform()
		p.Enabled, p.ClientIP.Mode, p.ClientIP.Header, p.ClientIP.TrustedCIDRs = true, "custom", "X-Real-IP", []string{"192.0.2.0/24"}
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		eh.WafProfileJson, _ = json.Marshal(core.EffectiveWAF(p, s, core.EnvProduction, nil))
	}
	waf := &fakeWAF{action: "log"}
	f := newDetFixture(t, Config{WAF: waf}, detHost{rateHost: hostA, mod: forwarded})
	for _, c := range []struct {
		name, peer string
		hdr        map[string]string
		source, ip string
	}{
		{"direct", attacker, nil, core.WAFSourceDirect, attacker},
		{"direct with a forged header", attacker, map[string]string{"CF-Connecting-IP": guest}, core.WAFSourceDirect, attacker},
		{"cloudflare", cfPeer, map[string]string{"CF-Connecting-IP": guest}, core.WAFSourceProxy, cfPeer},
		{"cloudflare without a guest", cfPeer, nil, core.WAFSourceProxy, cfPeer},
		{"own proxy", "192.0.2.7", map[string]string{"X-Real-IP": guest}, core.WAFSourceForwarded, guest},
		{"own proxy without a guest", "192.0.2.7", nil, core.WAFSourceProxy, "192.0.2.7"},
	} {
		f.send(call{host: hostA.host, path: "/", client: c.peer, hdr: c.hdr})
		e := events(f, waf)[0]
		if e.Source != c.source || e.ClientIP != c.ip || e.PeerIP != c.peer {
			t.Errorf("%s: %s %s via %s, want %s %s", c.name, e.Source, e.ClientIP, e.PeerIP, c.source, c.ip)
		}
	}
}

func TestRouteTemplate(t *testing.T) {
	for in, want := range map[string]string{
		"/": "/", "/api/event": "/api/event", "/api/event/": "/api/event", "/v2/users/42/posts": "/v2/users/:id/posts", "/.env": "/.env", "/wp-login.php": "/wp-login.php",
		"/reset/eyJhbGciOiJIUzI1NiJ9": "/reset/:id", "/u/a@b.example": "/u/:id", "/files/550e8400-e29b-41d4-a716-446655440000": "/files/:id",
		"/t/aBcDeFgHiJ": "/t/:id", "/a/b/c/d/e/f/g/h": "/a/b/c/d/e/f/...", "//a//b": "/a/b",
		"/claim/QWJKZPLMXT": "/claim/:id", "/x/kxjqzmwpvbtrlsdf": "/x/:id", "/u/john.doe": "/u/:id", "/users/alice-smith/orders": "/users/:id/orders", "/share/hunter": "/share/:id", "/api/subscriptions": "/api/subscriptions", "/API/health": "/API/health", "/x/' OR 1=1": "/x/:id",
	} {
		if got := routeTemplate(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestGatewayMetricsHaveNoSecrets(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, mod: gatewayMod})
	f.send(call{host: hostA.host, path: "/", client: attacker, hdr: map[string]string{core.WAFGatewayHeader: f.sign("nonce-000000000000", guest, "GET", hostA.host, "/")}})
	var b strings.Builder
	f.srv.gateways.writeMetrics(io.Writer(&b))
	if s := b.String(); !strings.Contains(s, `result="verified"} 1`) || strings.Contains(s, gwKey.Secret) || strings.Contains(s, guest) {
		t.Fatal(s)
	}
}
