package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// handlerTransport serves the edge's upstream requests from a handler, without a network.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	t.h.ServeHTTP(w, r)
	res := w.Result()
	res.Request = r
	return res, nil
}

// apiApp answers like an API with accounts: a few open routes, the rest behind a key or a plan.
var apiApp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := r.URL.Path
	switch {
	case p == "/healthz", p == "/v1/models", p == "/signup", strings.HasPrefix(p, "/hooks/"):
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(p, "/v1/chat/"):
		if r.Header.Get("X-Model") == "paid" {
			w.WriteHeader(http.StatusForbidden) // needs another plan
			return
		}
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(p, "/admin"), strings.HasPrefix(p, "/v1/orgs"), strings.HasPrefix(p, "/v1/plugins"), strings.HasPrefix(p, "/v1/keys"):
		w.WriteHeader(http.StatusUnauthorized)
	case p == "/v1/readonly" && r.Method != http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
})

type detHost struct {
	rateHost
	project string
	policy  func(*core.WAFDetectionPolicy)
	mod     func(*agentpb.EdgeHost)
}

type detFixture struct {
	t   *testing.T
	srv *Server
	clk *fakeClock
	n   int
}

func newDetFixture(t *testing.T, cfg Config, hosts ...detHost) *detFixture {
	t.Helper()
	f := &detFixture{t: t, clk: newFakeClock()}
	cfg.Now = f.clk.Now
	if cfg.Transport == nil {
		cfg.Transport = handlerTransport{apiApp}
	}
	f.srv = New(cfg)
	f.apply(hosts...)
	return f
}

func (f *detFixture) apply(hosts ...detHost) {
	f.t.Helper()
	f.n++
	ae := &agentpb.ApplyEdge{Version: fmt.Sprint(f.n)}
	for _, h := range hosts {
		p := core.DefaultWAFDetection()
		if h.policy != nil {
			h.policy(&p)
		}
		b, _ := json.Marshal(core.WAFDetectionProfile{ProjectID: h.project, WAFDetectionPolicy: p})
		eh := &agentpb.EdgeHost{Host: h.host, OrgId: h.org, EnvId: h.env, ServiceId: h.svc, WafDetectionJson: b,
			Backends: []*agentpb.EdgeBackend{{Url: "http://192.0.2.10:8080"}}}
		if h.mod != nil {
			h.mod(eh)
		}
		ae.Hosts = append(ae.Hosts, eh)
	}
	if err := f.srv.Apply(ae); err != nil {
		f.t.Fatal(err)
	}
}

type call struct {
	method, host, path, client string
	hdr                        map[string]string
}

// send goes the way of a real request: Traefik on loopback, which appends the peer it saw.
func (f *detFixture) send(c call) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://"+c.host+"/", nil)
	if c.method != "" {
		r.Method = c.method
	}
	u, err := r.URL.Parse(c.path)
	if err != nil {
		f.t.Fatal(err)
	}
	r.URL = u
	r.RequestURI = u.RequestURI()
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("Accept", "application/json")
	for k, v := range c.hdr {
		r.Header.Set(k, v)
	}
	xff := c.client
	if before := r.Header.Get("X-Forwarded-For"); before != "" {
		xff = before + ", " + c.client
	}
	r.Header.Set("X-Forwarded-For", xff)
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, r)
	return w
}

func (f *detFixture) reports() []core.WAFDetection {
	r := f.srv.DetectionReport()
	if r == nil {
		return nil
	}
	return r.Detections
}

func enforce(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectEnforce }

var (
	hostA = rateHost{"a.example", "org_a", "env_a", "svc_a"}
	hostB = rateHost{"b.example", "org_b", "env_b", "svc_b"}
)

const attacker = "203.0.113.66"

// slowScan is a synthetic replay of the kind of visitor this exists for: two sign-ups, keys and
// an organization, model calls that succeed, calls to models the plan does not include, and
// between them a walk over routes and files that are not there. i is the request's number.
func slowScan(i int) call {
	c := call{host: hostA.host, client: attacker}
	switch i % 9 {
	case 0:
		c.path, c.method = "/v1/chat/completions", http.MethodPost
	case 1:
		c.path, c.method = "/v1/chat/completions", http.MethodPost
		c.hdr = map[string]string{"X-Model": "paid"}
	case 2:
		c.path = "/v1/models"
	case 3:
		c.path = fmt.Sprintf("/v1/plugins/p%c/config", 'a'+i%26)
	case 4:
		c.path = fmt.Sprintf("/v1/orgs/%d/invitations", 1000+i)
	case 5:
		c.path = fmt.Sprintf("/internal/r%c%c", 'a'+i%26, 'a'+i/26%26)
	case 6:
		c.path = [...]string{"/.env", "/.git/config", "/wp-login.php", "/phpmyadmin/"}[i/9%4]
	case 7:
		c.path, c.method = "/v1/readonly", http.MethodDelete
	case 8:
		c.path, c.method = "/signup", http.MethodPost
	}
	return c
}

// TestSlowScanClimbsTheLevels replays about 240 requests over an hour and a half, one every 22
// seconds: no rate limit would ever see it.
func TestSlowScanClimbsTheLevels(t *testing.T) {
	for _, tt := range []struct {
		name   string
		policy func(*core.WAFDetectionPolicy)
		shadow bool
	}{{"observe", nil, true}, {"enforce", enforce, false}} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: tt.policy})
			var levels []string
			refusedAt, limited, banned := -1, 0, 0
			firstBan := -1
			for i := range 243 {
				w := f.send(slowScan(i))
				switch {
				case w.Code == http.StatusForbidden && w.Header().Get("Retry-After") != "":
					banned++
				case w.Code == http.StatusTooManyRequests:
					limited++
				}
				if (banned > 0 || limited > 0) && refusedAt < 0 {
					refusedAt = i
				}
				for _, d := range f.reports() {
					levels = append(levels, d.Level)
					if d.Level == core.WAFLevelBan && firstBan < 0 {
						firstBan = i
						if len(d.Signals) < 2 || d.Client != attacker || d.Shadow != tt.shadow || d.ExpiresAt == nil {
							t.Fatalf("ban = %+v", d)
						}
						t.Logf("ban at request %d (%v in): score %d over %dm, %+v", i, time.Duration(i)*22*time.Second, d.Score, d.WindowMinutes, d.Signals)
					}
					f.srv.confirm([]string{d.ID})
				}
				f.clk.Advance(22 * time.Second)
			}
			if got := strings.Join(levels[:min(3, len(levels))], " "); got != "observe limit ban" {
				t.Fatalf("levels = %v, want observe, limit, ban in that order", levels)
			}
			if tt.shadow && refusedAt >= 0 {
				t.Fatalf("observe mode refused request %d", refusedAt)
			}
			if !tt.shadow && banned == 0 {
				t.Fatal("enforce mode refused nothing")
			}
			if firstBan > 120 {
				t.Errorf("the scan was banned only at request %d", firstBan)
			}
		})
	}
}

// Limits come before bans: in the limited stage a client keeps LimitRPM requests a minute and is
// told when to come back.
func TestLimitStage(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: func(p *core.WAFDetectionPolicy) {
		enforce(p)
		p.LimitRPM, p.BanScore = 3, 1000
	}})
	for range 7 {
		f.send(call{host: hostA.host, path: "/.env", client: attacker})
	}
	got := map[int]int{}
	var last *httptest.ResponseRecorder
	for range 10 {
		last = f.send(call{host: hostA.host, path: "/v1/models", client: attacker})
		got[last.Code]++
	}
	if got[200] != 3 || got[429] != 7 {
		t.Fatalf("statuses = %v, want 3 x 200 and 7 x 429", got)
	}
	if last.Header().Get("Retry-After") == "" || !strings.HasPrefix(last.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("429 without Retry-After or not JSON: %v", last.Header())
	}
	if strings.Contains(last.Body.String(), "proof_of_work") {
		t.Fatal("an API client was given a browser challenge")
	}
	if w := f.send(call{host: hostA.host, path: "/v1/models", client: "203.0.113.67"}); w.Code != 200 {
		t.Fatalf("another client got %d", w.Code)
	}
	f.clk.Advance(detLimitHold + time.Minute)
	for i := range 20 {
		if w := f.send(call{host: hostA.host, path: "/v1/models", client: attacker}); w.Code != 200 {
			t.Fatalf("still limited after the hold, request %d: %d", i, w.Code)
		}
	}
}

// Traffic that must never reach a level that refuses anything, in enforce mode.
func TestNormalTrafficIsNotRefused(t *testing.T) {
	type step func(i int) call
	get := func(path string) step { return func(int) call { return call{path: path} } }
	for _, tt := range []struct {
		name  string
		n     int
		every time.Duration
		next  step
		// level is the highest level the traffic may reach.
		level string
	}{
		{"10 000 API calls at 1000 a second", 10_000, time.Millisecond, func(int) call {
			return call{method: "POST", path: "/v1/chat/completions"}
		}, ""},
		{"busy client with a few refusals", 5000, 20 * time.Millisecond, func(i int) call {
			if i%20 == 0 {
				return call{method: "POST", path: "/v1/chat/completions", hdr: map[string]string{"X-Model": "paid"}}
			}
			return call{method: "POST", path: "/v1/chat/completions"}
		}, ""},
		{"SDK retrying one expired key", 2000, time.Second, get("/v1/keys"), core.WAFLevelObserve},
		{"one 403 on a paid model over and over", 2000, time.Second, func(int) call {
			return call{method: "POST", path: "/v1/chat/completions", hdr: map[string]string{"X-Model": "paid"}}
		}, core.WAFLevelObserve},
		{"monitor of a page that is gone", 500, 30 * time.Second, get("/old-page"), core.WAFLevelObserve},
		{"a site missing its images", 500, 100 * time.Millisecond, func(i int) call {
			return call{path: fmt.Sprintf("/assets/img-%d.png", i)}
		}, ""},
		{"webhook deliveries", 3000, 10 * time.Millisecond, func(i int) call {
			return call{method: "POST", path: fmt.Sprintf("/hooks/%d", i)}
		}, ""},
		{"CORS preflights an API does not answer", 1000, 50 * time.Millisecond, func(i int) call {
			return call{method: "OPTIONS", path: fmt.Sprintf("/v1/readonly/%c", 'a'+i%26)}
		}, ""},
		{"strange user agent", 500, 50 * time.Millisecond, func(int) call {
			return call{path: "/v1/models", hdr: map[string]string{"User-Agent": "sqlmap/1.8 nikto"}}
		}, ""},
		{"one request for a secret file", 1, time.Second, get("/.env"), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
			top := ""
			for i := range tt.n {
				c := tt.next(i)
				c.host, c.client = hostA.host, "198.51.100.20"
				w := f.send(c)
				if w.Code == http.StatusTooManyRequests || w.Header().Get("Retry-After") != "" {
					t.Fatalf("request %d was refused: %d", i, w.Code)
				}
				f.clk.Advance(tt.every)
			}
			for _, d := range f.reports() {
				if core.WAFLevelRank(d.Level) > core.WAFLevelRank(top) {
					top = d.Level
				}
			}
			if core.WAFLevelRank(top) > core.WAFLevelRank(tt.level) {
				t.Fatalf("reached level %q, want at most %q", top, tt.level)
			}
		})
	}
}

// An office behind one address: one careless colleague does not get everyone limited, because
// weak signals need a share of the address's traffic.
func TestSharedNATWithOneNoisyUser(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	for i := range 6000 {
		c := call{host: hostA.host, client: "198.51.100.9", path: "/v1/models"}
		if i%10 == 0 {
			c.path = fmt.Sprintf("/internal/r%c%c", 'a'+i/10%26, 'a'+i/260%26)
		}
		if w := f.send(c); w.Code == 429 || w.Header().Get("Retry-After") != "" {
			t.Fatalf("request %d refused with %d", i, w.Code)
		}
		f.clk.Advance(200 * time.Millisecond)
	}
}

// Found on a real host: twenty people open the application at once, each with an expired session
// and a few missing pages. Refused requests alone never limit or ban, in any amount or variety.
func TestRefusedRequestsAloneOnlyWatch(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	top := ""
	for i := range 600 {
		c := call{host: hostA.host, client: "198.51.100.9", path: fmt.Sprintf("/internal/r%c%c", 'a'+i%26, 'a'+i/26%26)}
		if i%2 == 0 {
			c.path = fmt.Sprintf("/gone/r%c%c", 'a'+i%26, 'a'+i/26%26)
		}
		if i == 300 || i == 301 {
			c.path = "/.env" // one colleague's curiosity changes nothing
		}
		if w := f.send(c); w.Code == 429 || w.Header().Get("Retry-After") != "" {
			t.Fatalf("request %d refused with %d", i, w.Code)
		}
		f.clk.Advance(50 * time.Millisecond)
	}
	for _, d := range f.reports() {
		if core.WAFLevelRank(d.Level) > core.WAFLevelRank(top) {
			top = d.Level
		}
	}
	if top != core.WAFLevelObserve {
		t.Fatalf("level = %q, want it watched", top)
	}
}

// burst is enough varied refusals to get a client banned at once.
func burst(f *detFixture, host, client string, hdr map[string]string) {
	for i := range 60 {
		p := "/.env"
		if i%2 == 1 {
			p = fmt.Sprintf("/v1/plugins/p%c/x%c", 'a'+i%26, 'a'+i/26)
		}
		f.send(call{host: host, client: client, path: p, hdr: hdr})
	}
}

func banned(f *detFixture, host, client string) bool {
	w := f.send(call{host: host, client: client, path: "/v1/models"})
	return w.Code == http.StatusForbidden && w.Header().Get("Retry-After") != ""
}

// A ban reaches exactly the scope it was made for, and never another organization.
func TestBanScopes(t *testing.T) {
	prod := rateHost{"a.example", "org_a", "env_prod", "svc_a"}
	preview := rateHost{"pr-1.example", "org_a", "env_pr1", "svc_a"}
	other := rateHost{"shop.example", "org_a", "env_shop", "svc_shop"}
	observing := rateHost{"blog.example", "org_a", "env_blog", "svc_blog"}
	foreign := rateHost{"b.example", "org_b", "env_b", "svc_b"}
	for _, tt := range []struct {
		scope string
		want  map[string]bool
	}{
		{core.WAFBanEnvironment, map[string]bool{prod.host: true}},
		{core.WAFBanProject, map[string]bool{prod.host: true, preview.host: true}},
		{core.WAFBanOrganization, map[string]bool{prod.host: true, preview.host: true, other.host: true}},
	} {
		t.Run(tt.scope, func(t *testing.T) {
			pol := func(p *core.WAFDetectionPolicy) { enforce(p); p.BanScope = tt.scope }
			f := newDetFixture(t, Config{}, detHost{rateHost: prod, project: "prj_a", policy: pol}, detHost{rateHost: preview, project: "prj_a", policy: enforce},
				detHost{rateHost: other, project: "prj_shop", policy: enforce}, detHost{rateHost: observing, project: "prj_blog"}, detHost{rateHost: foreign, project: "prj_b", policy: enforce})
			burst(f, prod.host, attacker, nil)
			for _, h := range []string{prod.host, preview.host, other.host, observing.host, foreign.host} {
				if got := banned(f, h, attacker); got != tt.want[h] {
					t.Errorf("banned on %s = %v, want %v", h, got, tt.want[h])
				}
			}
			if banned(f, prod.host, "203.0.113.67") {
				t.Error("the neighbouring address is banned too")
			}
		})
	}
}

func TestBanExpiresAndStartsAfresh(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	burst(f, hostA.host, attacker, nil)
	w := f.send(call{host: hostA.host, client: attacker, path: "/v1/models"})
	if w.Code != 403 || w.Header().Get("Retry-After") != "900" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("banned answer = %d %v", w.Code, w.Header())
	}
	// Trying all the while does not make it longer.
	for range 14 {
		f.clk.Advance(time.Minute)
		if !banned(f, hostA.host, attacker) {
			t.Fatal("the ban ended early")
		}
	}
	f.clk.Advance(time.Minute)
	if banned(f, hostA.host, attacker) {
		t.Fatal("the ban outlived its end")
	}
	if w := f.send(call{host: hostA.host, client: attacker, path: "/.env"}); w.Code != 404 {
		t.Fatalf("one probe after the ban: %d, want the application's 404", w.Code)
	}
	f.srv.detect.sweep()
	if f.srv.detect.bans.any() {
		t.Fatal("the expired ban is still held")
	}
}

func TestClientAddresses(t *testing.T) {
	const cfPeer = "173.245.48.10"
	custom := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"198.51.100.0/24", "192.0.2.0/24"}}
	for _, tt := range []struct {
		name   string
		policy *core.WAFClientIP
		client string // the peer Traefik saw
		hdr    map[string]string
		// banned and free are checked afterwards, with the same headers unless they say otherwise.
		banned string
	}{
		{name: "IPv4", client: attacker, banned: attacker},
		{name: "forged X-Forwarded-For bans the sender, not the address it names", client: attacker, hdr: map[string]string{"X-Forwarded-For": "198.51.100.200"}, banned: attacker},
		{name: "forged CF-Connecting-IP from outside Cloudflare", client: attacker, hdr: map[string]string{"CF-Connecting-IP": "198.51.100.200"}, banned: attacker},
		{name: "behind Cloudflare", client: cfPeer, hdr: map[string]string{"CF-Connecting-IP": "203.0.113.90"}, banned: "203.0.113.90"},
		{name: "two trusted proxies", policy: &custom, client: "198.51.100.1", hdr: map[string]string{"X-Forwarded-For": "1.2.3.4, 203.0.113.91, 192.0.2.7"}, banned: "203.0.113.91"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
			if tt.policy != nil {
				ae := &agentpb.ApplyEdge{Version: "9", Hosts: []*agentpb.EdgeHost{f.srv.tab.Load().hosts[hostA.host].cfg}}
				if err := f.srv.ApplyWithClientIP(ae, tt.policy); err != nil {
					t.Fatal(err)
				}
			}
			burst(f, hostA.host, tt.client, tt.hdr)
			rs := f.reports()
			if len(rs) != 1 || rs[0].Client != tt.banned || rs[0].Level != core.WAFLevelBan {
				t.Fatalf("reports = %+v, want one ban of %s", rs, tt.banned)
			}
			if banned(f, hostA.host, "198.51.100.200") {
				t.Error("the address a forged header named is banned")
			}
		})
	}
}

// A proxy whose visitor header is missing, private peers and unusable addresses have no single
// client behind them: they are never judged.
func TestAddressesThatAreNeverBanned(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	for _, client := range []string{"173.245.48.10", "2606:4700::1", "10.0.0.5", "192.168.1.1", "100.64.0.9", "127.0.0.1", "fd00::1", "fe80::1", "not-an-address", ""} {
		burst(f, hostA.host, client, nil)
		if banned(f, hostA.host, client) {
			t.Errorf("%q is banned", client)
		}
	}
	if n := f.srv.detect.tracked(); n != 0 {
		t.Errorf("%d records for addresses that are never judged", n)
	}
}

func TestIPv6IsOneSlash64(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	for i := range 60 {
		p := "/.env"
		if i%2 == 1 {
			p = fmt.Sprintf("/v1/plugins/p%c/x", 'a'+i%26)
		}
		f.send(call{host: hostA.host, client: fmt.Sprintf("2001:db8:1:2::%x", i+1), path: p})
	}
	if !banned(f, hostA.host, "2001:db8:1:2:ffff::1") {
		t.Error("rotating inside a /64 escaped the ban")
	}
	if banned(f, hostA.host, "2001:db8:1:3::1") {
		t.Error("the next /64 is banned too")
	}
	if rs := f.reports(); len(rs) != 1 || rs[0].Client != "2001:db8:1:2::/64" {
		t.Errorf("reports = %+v", rs)
	}
}

func TestAllowListAndExemptPaths(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: func(p *core.WAFDetectionPolicy) {
		enforce(p)
		p.AllowIPs = []string{"198.51.100.0/24", "2001:db8:9::/48"}
		p.ExemptPaths = []string{"/healthz", "/hooks/"}
	}})
	for _, client := range []string{"198.51.100.77", "2001:db8:9:1::5"} {
		burst(f, hostA.host, client, nil)
		if banned(f, hostA.host, client) {
			t.Errorf("allow-listed %s is banned", client)
		}
	}
	burst(f, hostA.host, attacker, nil)
	for path, want := range map[string]int{
		"/healthz": 200, "/hooks/pay": 200,
		"/healthz/": 403, "/healthzz": 403, "/hooks/../admin": 403, "/hooks/%2e%2e/admin": 403, "/hooks/..%2fadmin": 403, "/hooks/a;b": 403, "//healthz": 403,
	} {
		if w := f.send(call{host: hostA.host, client: attacker, path: "http://" + hostA.host + path}); w.Code != want {
			t.Errorf("banned client on %s: %d, want %d", path, w.Code, want)
		}
	}
}

func TestThresholdBoundaries(t *testing.T) {
	probe := call{host: hostA.host, client: attacker, path: "/.env"}
	for _, tt := range []struct {
		name string
		mod  func(*core.WAFDetectionPolicy)
		n    int
		want string
	}{
		// 1-minute window: 90% of the threshold. A probe is 8 points.
		{"below observe", nil, 3, ""},
		{"observe", nil, 4, core.WAFLevelObserve},
		{"limit", nil, 7, core.WAFLevelLimit},
		{"one kind alone never bans", nil, 500, core.WAFLevelLimit},
		{"unless the policy says so", func(p *core.WAFDetectionPolicy) { p.MinSignals, p.BanScore = 1, 80 }, 9, core.WAFLevelBan},
		{"weight 0 turns the signal off", func(p *core.WAFDetectionPolicy) { p.Weights[core.WAFSignalProbe] = 0 }, 500, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: tt.mod})
			for range tt.n {
				f.send(probe)
			}
			got := ""
			for _, d := range f.reports() {
				got = d.Level
			}
			if got != tt.want {
				t.Fatalf("level = %q, want %q", got, tt.want)
			}
		})
	}
}

// With the WAF on, CRS and rate rules are signals as well; what the edge refuses for other
// reasons is not.
// ruleWAF is an engine that always matches one rule.
type ruleWAF struct {
	countingWAF
	rule int
}

func (f *ruleWAF) Inspect(ctx context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	v, err := f.countingWAF.Inspect(ctx, r)
	if f.rule != 0 {
		v.Matches = []core.WAFMatch{{RuleID: f.rule}}
	}
	return v, err
}

func TestWAFSignals(t *testing.T) {
	profile := func(block bool, rules ...core.WAFRule) []byte {
		pl, s := core.DefaultWAFPlatform(), core.DefaultWAFSettings()
		pl.Enabled, s.Production.Enabled = true, true
		if block {
			s.Production.Mode = "block"
		}
		s.Rules, s.NextRuleCode = rules, core.WAFRuleCodeMin+1
		b, _ := json.Marshal(core.EffectiveWAF(pl, s, core.EnvProduction, nil))
		return b
	}
	country := rule(core.WAFRuleCodeMin, "block", pc("equals", false, "/v1/models"))
	country.Scope = "all"
	limit := rateRule(core.WAFRuleCodeMin, "log", 1, 60, pc("equals", false, "/v1/models"))
	limit.Scope = "all"
	for _, tt := range []struct {
		name    string
		verdict string
		profile []byte
		path    string
		want    string
		rule    int // the engine's, 0 for a CRS one
	}{
		{"CRS block", "block", profile(true), "/v1/models", core.WAFSignalCRS, 0},
		{"CRS log on a request that succeeds", "log", profile(false), "/v1/models", "", 0},
		{"CRS log on a request the application refuses", "log", profile(false), "/nope", core.WAFSignalCRS, 0},
		{"custom block rule", "allow", profile(true, country), "/v1/models", "", 0},
		// An SSRF attempt counts when the application answers 200: that is when it worked.
		{"SSRF, metadata", "log", profile(false), "/v1/models", core.WAFSignalSSRF, core.WAFRuleSSRFMetadata},
		{"SSRF, private address", "log", profile(false), "/v1/models", "", core.WAFRuleSSRFPrivate},
		{"rate rule in log mode", "allow", profile(false, limit), "/v1/models", core.WAFSignalRateLimited, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{WAF: &ruleWAF{countingWAF{fakeWAF: fakeWAF{action: tt.verdict}}, tt.rule}}, detHost{rateHost: hostA, project: "prj_a",
				mod: func(h *agentpb.EdgeHost) { h.WafProfileJson = tt.profile }})
			for range 5 {
				f.send(call{host: hostA.host, client: attacker, path: tt.path})
			}
			for i, spec := range detSpecs {
				if n := f.srv.detect.signals[i].Load(); (n > 0) != (spec.Kind == tt.want) {
					t.Errorf("signal %s counted %d times, want only %q", spec.Kind, n, tt.want)
				}
			}
		})
	}
}

// Detection does not change what an older panel's hosts do, and a policy the agent cannot read
// leaves the host served.
func TestHostsWithoutDetection(t *testing.T) {
	for name, raw := range map[string]string{"absent": "", "off": `{"project_id":"prj_a","mode":"off"}`, "unknown mode": `{"project_id":"prj_a","mode":"later"}`, "not JSON": "{"} {
		t.Run(name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", mod: func(h *agentpb.EdgeHost) { h.WafDetectionJson = []byte(raw) }})
			burst(f, hostA.host, attacker, nil)
			if w := f.send(call{host: hostA.host, client: attacker, path: "/v1/models"}); w.Code != 200 {
				t.Fatalf("status %d", w.Code)
			}
			if f.srv.detect.tracked() != 0 || f.reports() != nil {
				t.Fatal("a host without detection was judged")
			}
		})
	}
}

// A sleeping service: a banned client is refused before it can wake it, others still do, and
// the wake page's own statuses are no signal.
func TestScaleToZero(t *testing.T) {
	woken := 0
	wake := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { woken++; w.WriteHeader(http.StatusNotFound) })
	f := newDetFixture(t, Config{Transport: handlerTransport{wake}}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: func(h *agentpb.EdgeHost) { h.Wake, h.AutoWake = true, true }})
	burst(f, hostA.host, "198.51.100.3", nil)
	if f.srv.detect.tracked() != 0 || woken != 60 {
		t.Fatalf("tracked %d, woken %d", f.srv.detect.tracked(), woken)
	}
	if err := f.srv.SetBans(&agentpb.SetWAFBans{Epoch: "e", Seq: 1, Full: true, Bans: []*agentpb.WAFBan{{Id: "wfd_1", OrgId: "org_a", ScopeId: "env_a", Client: attacker, TtlSeconds: 60}}}); err != nil {
		t.Fatal(err)
	}
	if !banned(f, hostA.host, attacker) || woken != 60 {
		t.Fatalf("the banned client reached the wake page (%d)", woken)
	}
}

// Long streams are judged once, when they end, and a ban does not cut one that is open.
func TestStreamSurvivesABan(t *testing.T) {
	release := make(chan struct{})
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" {
			apiApp(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: 2\n\n")
	})
	up := httptest.NewServer(app)
	defer up.Close()
	f := newDetFixture(t, Config{Transport: http.DefaultTransport}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: func(h *agentpb.EdgeHost) { h.Backends[0].Url = up.URL }})
	front := httptest.NewServer(f.srv)
	defer front.Close()
	req, _ := http.NewRequest("GET", front.URL+"/events", nil)
	req.Host = hostA.host
	req.Header.Set("X-Forwarded-For", attacker)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, 9)
	if _, err := io.ReadFull(res.Body, buf); err != nil {
		t.Fatal(err)
	}
	burst(f, hostA.host, attacker, nil)
	if !banned(f, hostA.host, attacker) {
		t.Fatal("not banned")
	}
	close(release)
	if rest, err := io.ReadAll(res.Body); err != nil || string(rest) != "data: 2\n\n" {
		t.Fatalf("the open stream broke: %q %v", rest, err)
	}
}

// ---- memory bounds ----

func TestFloodOfAddressesStaysBounded(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce}, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	d := f.srv.detect
	// A client of another tenant with a history.
	for range 3 {
		f.send(call{host: hostB.host, client: attacker, path: "/.env"})
	}
	h := f.srv.tab.Load().hosts[hostA.host].detect
	for i := range 300_000 {
		d.score(h, ip(fmt.Sprintf("%d.%d.%d.%d", 11+i>>24, i>>16&255, i>>8&255, i&255)), detSignal{kind: detNotFound, route: 1})
	}
	if n := h.scope.records.Load(); n > detMaxPerEnv {
		t.Fatalf("one environment holds %d records, bound %d", n, detMaxPerEnv)
	}
	if n := d.tracked(); n > detMaxRecords {
		t.Fatalf("%d records, bound %d", n, detMaxRecords)
	}
	f.send(call{host: hostB.host, client: attacker, path: "/.env"})
	rs := f.reports()
	if len(rs) != 1 || rs[0].OrgID != "org_b" || rs[0].Level != core.WAFLevelObserve {
		t.Fatalf("the other tenant's client lost its history: %+v", rs)
	}
	f.clk.Advance(2 * time.Hour)
	d.sweep()
	if n := d.tracked(); n != 1 { // the one with an attack in its day
		t.Fatalf("%d records left after two idle hours", n)
	}
	f.clk.Advance(25 * time.Hour)
	d.sweep()
	if n := d.tracked(); n != 0 {
		t.Fatalf("%d records left after an idle day", n)
	}
}

func TestBansAndReportsAreBounded(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce}, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	d := f.srv.detect
	a, b := f.srv.tab.Load().hosts[hostA.host].detect, f.srv.tab.Load().hosts[hostB.host].detect
	now := f.clk.Now()
	for i := range core.WAFMaxOrgBans + 50 {
		until := now.Add(time.Hour)
		d.report(a, &core.WAFDetection{ID: fmt.Sprintf("%020d-wfd_a", i), OrgID: "org_a", Level: core.WAFLevelBan, ExpiresAt: &until, UpdatedAt: now}, ip(fmt.Sprintf("11.0.%d.%d", i>>8, i&255)))
	}
	if n := d.bans.n.Load(); n != core.WAFMaxOrgBans {
		t.Fatalf("%d bans, bound %d", n, core.WAFMaxOrgBans)
	}
	until := now.Add(time.Hour)
	d.report(b, &core.WAFDetection{ID: "1-wfd_b", OrgID: "org_b", Level: core.WAFLevelBan, ExpiresAt: &until, UpdatedAt: now}, ip(attacker))
	if !banned(f, hostB.host, attacker) {
		t.Fatal("one organization's bans kept another from banning")
	}
	if n := len(d.reports.items); n != detMaxOrgReports+1 {
		t.Fatalf("%d reports wait, want %d", n, detMaxOrgReports+1)
	}
}

// ---- the panel's ban stream ----

func setBans(base, seq uint64, full bool, bans ...*agentpb.WAFBan) *agentpb.SetWAFBans {
	return &agentpb.SetWAFBans{Epoch: "e1", Base: base, Seq: seq, Full: full, Bans: bans}
}

func wireBan(id, client string, ttl uint32) *agentpb.WAFBan {
	return &agentpb.WAFBan{Id: id, OrgId: "org_a", ScopeId: "env_a", Client: client, TtlSeconds: ttl}
}

func TestBanStream(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	must := func(m *agentpb.SetWAFBans, want error) {
		t.Helper()
		if err := f.srv.SetBans(m); err != want {
			t.Fatalf("SetBans(seq %d) = %v, want %v", m.Seq, err, want)
		}
	}
	const c1, c2, c3 = "203.0.113.1", "203.0.113.2", "203.0.113.3"
	must(setBans(0, 1, false, wireBan("d1", c1, 60)), ErrBansOutOfSync) // a node that just started
	must(setBans(0, 1, true, wireBan("d1", c1, 600)), nil)
	must(setBans(1, 2, false, wireBan("d2", c2, 600)), nil)
	f.clk.Advance(5 * time.Minute)
	must(setBans(1, 2, false, wireBan("d2", c2, 600)), nil) // repeated: no second life
	must(setBans(3, 4, false, wireBan("d3", c3, 600)), ErrBansOutOfSync)
	if !banned(f, hostA.host, c1) || !banned(f, hostA.host, c2) || banned(f, hostA.host, c3) {
		t.Fatal("wrong bans after the stream")
	}
	must(setBans(2, 3, false, wireBan("d1", c1, 0)), nil) // lifted
	if banned(f, hostA.host, c1) {
		t.Fatal("a lifted ban still refuses")
	}
	f.clk.Advance(5*time.Minute + time.Second)
	if banned(f, hostA.host, c2) {
		t.Fatal("the repeated message extended the ban")
	}
	// A new epoch (the panel restarted) replaces everything; the longest ban is a day.
	m := setBans(0, 1, true, wireBan("d3", c3, 1<<31))
	m.Epoch = "e2"
	must(m, nil)
	f.clk.Advance(core.WAFMaxBanMinutes*time.Minute + time.Second)
	if banned(f, hostA.host, c3) {
		t.Fatal("a ban outlived the longest one")
	}
	// Garbage is skipped, the rest applies.
	m = setBans(1, 2, false, wireBan("x", "0.0.0.0/0", 60), wireBan("x", "203.0.113.0/24", 60), wireBan("x", "10.0.0.1", 60), wireBan("", c1, 60), wireBan("d4", c1, 60))
	m.Epoch = "e2"
	must(m, nil)
	if !banned(f, hostA.host, c1) || banned(f, hostA.host, c2) {
		t.Fatal("wrong bans after a message with invalid entries")
	}
}

// A ban with another organization's scope in it must not reach a host of that scope's owner.
func TestBanStreamKeepsOrganizationsApart(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	b := wireBan("d1", attacker, 600) // org_a
	b.ScopeId = hostB.env
	if err := f.srv.SetBans(setBans(0, 1, true, b)); err != nil {
		t.Fatal(err)
	}
	if banned(f, hostB.host, attacker) {
		t.Fatal("a ban of org_a refused a client of org_b")
	}
}

// The node's own ban holds until the panel has answered, survives a full set that does not know
// it yet, and then follows the panel.
func TestLocalBanMeetsThePanel(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	burst(f, hostA.host, attacker, nil)
	rs := f.reports()
	if len(rs) != 1 {
		t.Fatalf("reports = %+v", rs)
	}
	if err := f.srv.SetBans(setBans(0, 1, true)); err != nil {
		t.Fatal(err)
	}
	if !banned(f, hostA.host, attacker) {
		t.Fatal("a full set without the unconfirmed ban dropped it")
	}
	// Unconfirmed reports are repeated, not at every turn.
	if len(f.srv.DetectionReport().Detections) != 0 {
		t.Fatal("repeated at once")
	}
	f.clk.Advance(detResendAfter)
	if r := f.srv.DetectionReport(); len(r.Detections) != 1 || r.Detections[0].ID != rs[0].ID {
		t.Fatalf("not repeated: %+v", r)
	}
	// The panel merges it into a ban another node reported first, and makes it an hour.
	m := setBans(1, 2, false, wireBan("first", attacker, 3600))
	m.Confirmed = []string{rs[0].ID}
	if err := f.srv.SetBans(m); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(50 * time.Minute)
	if !banned(f, hostA.host, attacker) {
		t.Fatal("the panel's longer ban was not taken over")
	}
	if r := f.srv.DetectionReport(); r == nil || len(r.Detections) != 0 {
		t.Fatalf("a confirmed report was repeated: %+v", r)
	}
	// Lifting it also clears what the client is known for.
	if err := f.srv.SetBans(setBans(2, 3, false, wireBan("first", attacker, 0))); err != nil {
		t.Fatal(err)
	}
	if banned(f, hostA.host, attacker) || f.srv.detect.tracked() != 0 {
		t.Fatal("the lifted client is still held to account")
	}
}

func TestHitsAreCountedOnce(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	if err := f.srv.SetBans(setBans(0, 1, true, wireBan("d1", attacker, 60))); err != nil {
		t.Fatal(err)
	}
	for range 7 {
		banned(f, hostA.host, attacker)
	}
	r := f.srv.DetectionReport()
	if len(r.Hits) != 1 || r.Hits[0] != (core.WAFBanHits{OrgID: "org_a", ID: "d1", Count: 7}) {
		t.Fatalf("hits = %+v", r.Hits)
	}
	f.srv.ReturnDetectionReport(r) // the stream broke
	banned(f, hostA.host, attacker)
	f.clk.Advance(2 * time.Minute)
	f.srv.detect.sweep() // over before it was reported
	if r = f.srv.DetectionReport(); len(r.Hits) != 1 || r.Hits[0].Count != 8 {
		t.Fatalf("hits after a failed send = %+v, want 8", r.Hits)
	}
	if r = f.srv.DetectionReport(); r != nil {
		t.Fatalf("reported twice: %+v", r)
	}
}

// A restarted agent enforces what it knew, for what is left of it, and nothing that has expired.
func TestBansSurviveARestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "edge.json")
	f := newDetFixture(t, Config{StateFile: file}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	burst(f, hostA.host, attacker, nil)
	f.srv.saveBans()
	if err := f.srv.SetBans(setBans(0, 1, true, wireBan("short", "203.0.113.2", 60))); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(2 * time.Minute)

	restart := func() *detFixture {
		return &detFixture{t: t, clk: f.clk, srv: New(Config{StateFile: file, Now: f.clk.Now, Transport: handlerTransport{apiApp}})}
	}
	g := restart()
	w := g.send(call{host: hostA.host, client: attacker, path: "/v1/models"})
	if w.Code != 403 || w.Header().Get("Retry-After") != "780" {
		t.Fatalf("after the restart: %d, Retry-After %q, want the 13 minutes left", w.Code, w.Header().Get("Retry-After"))
	}
	if banned(g, hostA.host, "203.0.113.2") {
		t.Fatal("an expired ban came back")
	}
	if rs := g.reports(); len(rs) != 1 || rs[0].Client != attacker {
		t.Fatalf("the unconfirmed ban was lost: %+v", rs)
	}
	// Cut off from the panel for good: it ends all the same, however often the agent restarts.
	f.clk.Advance(13 * time.Minute)
	if banned(restart(), hostA.host, attacker) {
		t.Fatal("a ban outlived its end across restarts")
	}
	// A clock that went back a week does not turn minutes into days.
	f.clk.Advance(-7 * 24 * time.Hour)
	if banned(restart(), hostA.host, attacker) {
		t.Fatal("a clock that went back revived the ban")
	}
}

func TestRouteUpdateKeepsDetectionState(t *testing.T) {
	a := detHost{rateHost: hostA, project: "prj_a", policy: enforce}
	f := newDetFixture(t, Config{}, a)
	burst(f, hostA.host, attacker, nil)
	f.apply(a, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	if !banned(f, hostA.host, attacker) || banned(f, hostB.host, attacker) {
		t.Fatal("a route update changed who is banned")
	}
	// Turning enforcement off takes effect at once, without waiting for the bans to end.
	a.policy = nil
	f.apply(a)
	if banned(f, hostA.host, attacker) {
		t.Fatal("observe mode still refuses")
	}
}

func TestDetectionMetricsHaveNoClientLabels(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	burst(f, hostA.host, attacker, nil)
	banned(f, hostA.host, attacker)
	var sb strings.Builder
	f.srv.detect.writeMetrics(&sb)
	for _, bad := range []string{attacker, "a.example", "org_a", "prj_a", "env_a"} {
		if strings.Contains(sb.String(), bad) {
			t.Errorf("metrics contain %q", bad)
		}
	}
	for _, want := range []string{`edge_detection_levels_total{mode="enforce",level="ban"} 1`, "edge_detection_bans 1"} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, sb.String())
		}
	}
}
