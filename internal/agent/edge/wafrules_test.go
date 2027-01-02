package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func TestNormalizeWAFPath(t *testing.T) {
	tests := []struct {
		in, want string
		nul      bool
	}{
		{"/", "/", false},
		{"", "/", false},
		{"/wp-admin", "/wp-admin", false},
		{"/WP-ADMIN", "/wp-admin", false},
		{"//wp-admin/x", "/wp-admin/x", false},
		{"/a/./b", "/a/b", false},
		{"/a/../wp-admin", "/wp-admin", false},
		{"/../../wp-admin", "/wp-admin", false},
		{"/a/b/../../../wp-admin", "/wp-admin", false},
		{"/%77p-admin", "/wp-admin", false},
		{"/%2e%2e/wp-admin", "/wp-admin", false},
		{"/a/%2e%2e/wp-admin", "/wp-admin", false},
		{"/%252e%252e/wp-admin", "/wp-admin", false}, // double encoding
		{"/%2577p-admin", "/wp-admin", false},
		{"/wp-admin;x=1", "/wp-admin", false},
		{"/wp-admin;x=1/y", "/wp-admin/y", false},
		{"/a;b/wp-admin", "/a/wp-admin", false},
		{"/wp-admin%3bx=1", "/wp-admin", false}, // encoded ;
		{"/wp-admin/", "/wp-admin", false},
		{"/wp-admin//", "/wp-admin", false},
		{`/wp-admin\x`, "/wp-admin/x", false},
		{`/a\..\wp-admin`, "/wp-admin", false},
		{"/a%2fwp-admin", "/a/wp-admin", false}, // encoded slash
		{"/a%5cwp-admin", "/a/wp-admin", false}, // encoded backslash
		{"/%", "/%", false},                     // stray percent does not hide the rest
		{"/%zz/wp-admin", "/%zz/wp-admin", false},
		{"/wp-admin%", "/wp-admin%", false},
		{"/a%00b", "", true},
		{"/a%2500b", "", true}, // NUL after the second decoding
		{"/.well-known/acme", "/.well-known/acme", false},
		{"/%2e", "/", false},
	}
	for _, tt := range tests {
		got, nul := normalizeWAFPath(tt.in)
		if got != tt.want || nul != tt.nul {
			t.Errorf("normalizeWAFPath(%q) = %q, %v; want %q, %v", tt.in, got, nul, tt.want, tt.nul)
		}
	}
}

type geoMap map[string]string

func (g geoMap) Country(a netip.Addr) string { return g[a.String()] }

func rule(code int, action string, cs ...core.WAFCondition) core.WAFRule {
	return core.WAFRule{Code: code, Enabled: true, Action: action, Scope: "all", Conditions: cs}
}

func pc(op string, not bool, v ...string) core.WAFCondition {
	return core.WAFCondition{Field: "path", Op: op, Values: v, Not: not}
}

type req struct {
	method, ua, path, ip, country string
}

func (r req) q() *wafRuleRequest {
	q := &wafRuleRequest{method: r.method, userAgent: r.ua, rawPath: r.path, country: r.country}
	if r.method == "" {
		q.method = "GET"
	}
	if a, err := netip.ParseAddr(r.ip); err == nil {
		q.ip = a.Unmap()
	}
	return q
}

func TestWAFConditionsTable(t *testing.T) {
	tests := []struct {
		name string
		cond []core.WAFCondition
		req  req
		hit  bool
	}{
		// path
		{"equals hit", []core.WAFCondition{pc("equals", false, "/a")}, req{path: "/a"}, true},
		{"equals trailing slash", []core.WAFCondition{pc("equals", false, "/a")}, req{path: "/a/"}, true},
		{"equals value with trailing slash", []core.WAFCondition{pc("equals", false, "/a/")}, req{path: "/a"}, true},
		{"equals is not a prefix", []core.WAFCondition{pc("equals", false, "/a")}, req{path: "/a/b"}, false},
		{"equals case-insensitive", []core.WAFCondition{pc("equals", false, "/Login")}, req{path: "/LOGIN"}, true},
		{"under exact", []core.WAFCondition{pc("under", false, "/admin")}, req{path: "/admin"}, true},
		{"under child", []core.WAFCondition{pc("under", false, "/admin")}, req{path: "/admin/x/y"}, true},
		{"under not sibling", []core.WAFCondition{pc("under", false, "/admin")}, req{path: "/administrator"}, false},
		{"under root", []core.WAFCondition{pc("under", false, "/")}, req{path: "/anything"}, true},
		{"under via traversal", []core.WAFCondition{pc("under", false, "/admin")}, req{path: "/x/../admin/y"}, true},
		{"under via encoding", []core.WAFCondition{pc("under", false, "/admin")}, req{path: "/%61dmin"}, true},
		{"under via matrix param", []core.WAFCondition{pc("under", false, "/admin")}, req{path: "/admin;jsessionid=1"}, true},
		{"prefix", []core.WAFCondition{pc("prefix", false, "/api/v")}, req{path: "/api/v2/x"}, true},
		{"prefix miss", []core.WAFCondition{pc("prefix", false, "/api/v")}, req{path: "/x/api/v2"}, false},
		// A value ending in "/" matches as if the request path still had its trailing slash.
		{"prefix with trailing slash, slash request", []core.WAFCondition{pc("prefix", false, "/admin/")}, req{path: "/admin/"}, true},
		{"prefix with trailing slash, bare request", []core.WAFCondition{pc("prefix", false, "/admin/")}, req{path: "/admin"}, true},
		{"prefix with trailing slash, child", []core.WAFCondition{pc("prefix", false, "/admin/")}, req{path: "/admin/x"}, true},
		{"prefix with trailing slash, not sibling", []core.WAFCondition{pc("prefix", false, "/admin/")}, req{path: "/administrator"}, false},
		{"suffix with trailing slash", []core.WAFCondition{pc("suffix", false, "/api/")}, req{path: "/v1/api/"}, true},
		{"suffix with trailing slash, not a longer segment", []core.WAFCondition{pc("suffix", false, "/api/")}, req{path: "/v1/myapi"}, false},
		{"suffix of the root slash is the root only", []core.WAFCondition{pc("suffix", false, "/")}, req{path: "/a"}, false},
		{"contains with trailing slash, as a last segment", []core.WAFCondition{pc("contains", false, "/admin/")}, req{path: "/x/admin/"}, true},
		{"contains with trailing slash, in the middle", []core.WAFCondition{pc("contains", false, "/admin/")}, req{path: "/x/admin/y"}, true},
		{"contains with trailing slash, not a longer segment", []core.WAFCondition{pc("contains", false, "/admin/")}, req{path: "/x/superadmin/y"}, false},
		{"suffix", []core.WAFCondition{pc("suffix", false, ".php")}, req{path: "/index.PHP"}, true},
		{"suffix miss", []core.WAFCondition{pc("suffix", false, ".php")}, req{path: "/index.php/x"}, false},
		{"contains", []core.WAFCondition{pc("contains", false, "/.")}, req{path: "/a/.git/config"}, true},
		{"contains miss", []core.WAFCondition{pc("contains", false, "/.")}, req{path: "/a/b.c"}, false},
		{"any value matches", []core.WAFCondition{pc("under", false, "/a", "/b")}, req{path: "/b/x"}, true},
		{"not path", []core.WAFCondition{pc("under", true, "/public")}, req{path: "/private"}, true},
		{"not path miss", []core.WAFCondition{pc("under", true, "/public")}, req{path: "/public/x"}, false},
		{"NUL path matches every path condition", []core.WAFCondition{pc("equals", false, "/never")}, req{path: "/a%00"}, true},
		{"NUL path still needs the other conditions", []core.WAFCondition{pc("equals", false, "/never"), {Field: "method", Op: "in", Values: []string{"POST"}}}, req{path: "/a%00"}, false},
		// method
		{"method in", []core.WAFCondition{{Field: "method", Op: "in", Values: []string{"PUT", "DELETE"}}}, req{method: "DELETE"}, true},
		{"method miss", []core.WAFCondition{{Field: "method", Op: "in", Values: []string{"PUT"}}}, req{method: "GET"}, false},
		{"method is matched upper-cased", []core.WAFCondition{{Field: "method", Op: "in", Values: []string{"DELETE"}}}, req{method: "delete"}, true},
		{"method not", []core.WAFCondition{{Field: "method", Op: "in", Values: []string{"GET"}, Not: true}}, req{method: "POST"}, true},
		// user agent
		{"ua contains", []core.WAFCondition{{Field: "user_agent", Op: "contains", Values: []string{"gptbot"}}}, req{ua: "Mozilla/5.0 (compatible; GPTBot/1.1)"}, true},
		{"ua contains miss", []core.WAFCondition{{Field: "user_agent", Op: "contains", Values: []string{"gptbot"}}}, req{ua: "Mozilla/5.0"}, false},
		{"ua empty", []core.WAFCondition{{Field: "user_agent", Op: "empty"}}, req{ua: ""}, true},
		{"ua blank is empty", []core.WAFCondition{{Field: "user_agent", Op: "empty"}}, req{ua: "  "}, true},
		{"ua empty miss", []core.WAFCondition{{Field: "user_agent", Op: "empty"}}, req{ua: "x"}, false},
		{"ua not empty", []core.WAFCondition{{Field: "user_agent", Op: "empty", Not: true}}, req{ua: "x"}, true},
		// client ip
		{"ip cidr", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8"}}}, req{ip: "10.1.2.3"}, true},
		{"ip single", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"203.0.113.7"}}}, req{ip: "203.0.113.7"}, true},
		{"ip single miss", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"203.0.113.7"}}}, req{ip: "203.0.113.8"}, false},
		{"ip v6", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"2001:db8::/32"}}}, req{ip: "2001:db8:1::5"}, true},
		{"ip v4-mapped v6", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8"}}}, req{ip: "::ffff:10.1.2.3"}, true},
		{"ip rule written v4-mapped", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"::ffff:10.0.0.0/104"}}}, req{ip: "10.1.2.3"}, true},
		{"ip not (allowlist) allowed", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8"}, Not: true}}, req{ip: "10.1.2.3"}, false},
		{"ip not (allowlist) other", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8"}, Not: true}}, req{ip: "198.51.100.1"}, true},
		{"unknown ip never matches", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8"}}}, req{ip: ""}, false},
		{"unknown ip never matches even negated", []core.WAFCondition{{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8"}, Not: true}}, req{ip: ""}, false},
		// country
		{"country in", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE", "JP"}}}, req{country: "JP"}, true},
		{"country lower-case from database", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE"}}}, req{country: "de"}, true},
		{"country miss", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE"}}}, req{country: "FR"}, false},
		{"country allow-list blocks others", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE"}, Not: true}}, req{country: "FR"}, true},
		{"country allow-list passes listed", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE"}, Not: true}}, req{country: "DE"}, false},
		{"unknown country never matches", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE"}}}, req{country: ""}, false},
		{"unknown country never matches even negated", []core.WAFCondition{{Field: "country", Op: "in", Values: []string{"DE"}, Not: true}}, req{country: ""}, false},
		// all conditions must hold
		{"and: both", []core.WAFCondition{pc("under", false, "/admin"), {Field: "method", Op: "in", Values: []string{"POST"}}}, req{path: "/admin", method: "POST"}, true},
		{"and: one fails", []core.WAFCondition{pc("under", false, "/admin"), {Field: "method", Op: "in", Values: []string{"POST"}}}, req{path: "/admin", method: "GET"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := compileWAFRules([]core.WAFRule{rule(970000, "block", tt.cond...)})
			res := set.eval(tt.req.q(), true, nil, "")
			if got := len(res.codes) == 1; got != tt.hit {
				t.Fatalf("hit=%v, want %v", got, tt.hit)
			}
			if res.blocked != tt.hit {
				t.Fatalf("blocked=%v, want %v", res.blocked, tt.hit)
			}
		})
	}
}

func TestWAFRuleEvalOrderAndActions(t *testing.T) {
	logA := rule(970001, "log", pc("under", false, "/a"))
	blockA := rule(970002, "block", pc("under", false, "/a"))
	logB := rule(970003, "log", pc("under", false, "/a"))
	disabled := rule(970004, "block", pc("under", false, "/a"))
	disabled.Enabled = false
	set := compileWAFRules([]core.WAFRule{logA, blockA, logB, disabled})
	q := func() *wafRuleRequest { return req{path: "/a"}.q() }

	// Blocking environment: log hits before the block are kept; the walk ends at the block.
	if res := set.eval(q(), true, nil, ""); !slices.Equal(res.codes, []int{970001, 970002}) || !res.blocked {
		t.Fatalf("block env: %+v", res)
	}
	// Non-blocking environment: a block rule degrades to a log hit and the walk goes on.
	if res := set.eval(q(), false, nil, ""); !slices.Equal(res.codes, []int{970001, 970002, 970003}) || res.blocked {
		t.Fatalf("log env: %+v", res)
	}
	if res := set.eval(req{path: "/b"}.q(), true, nil, ""); len(res.codes) != 0 || res.blocked {
		t.Fatalf("no hit: %+v", res)
	}
	// Nothing to evaluate compiles to nil: the request path stays free of rule work.
	if compileWAFRules(nil) != nil || compileWAFRules([]core.WAFRule{disabled}) != nil {
		t.Fatal("empty set not nil")
	}
}

// presetTraffic lists, per preset, paths that must hit and paths that must not. They are the
// proposal's own examples (T3).
func TestPresetRulesAgainstTraffic(t *testing.T) {
	type tc struct {
		r   req
		hit bool
	}
	get := func(p string, hit bool) tc { return tc{req{path: p}, hit} }
	cases := map[string]struct {
		params map[string][]string
		tests  []tc
	}{
		"dotfile-probes": {nil, []tc{get("/.env", true), get("/.git/config", true), get("/a/.hidden", true), get("/%2eenv", true),
			get("/.well-known/acme-challenge/x", false), get("/.WELL-KNOWN/x", false), get("/pricing", false), get("/a.b/c", false), get("/", false)}},
		"wordpress-probes": {nil, []tc{get("/wp-admin", true), get("/WP-ADMIN", true), get("//wp-admin/x", true), get("/%77p-admin", true),
			get("/a/../wp-admin", true), get("/wp-admin;x=1", true), get("/wp-login.php", true), get("/xmlrpc.php", true), get("/wp-content/uploads/a.png", true),
			get("/wp-administrator", false), get("/pricing", false), get("/blog/wp", false)}},
		"admin-tool-probes": {nil, []tc{get("/phpmyadmin/index.php", true), get("/PMA", true), get("/adminer.php", true), get("/manager/html", true), get("/solr/admin", true),
			get("/phpmyadministrator", false), get("/solutions", false)}},
		"backup-archive-probes": {nil, []tc{get("/backup.zip", true), get("/www.tar.gz", true), get("/db.7z", true), get("/Backup.ZIP", true), get("/public_html.rar", true),
			get("/downloads/backup.zip", false), get("/report.zip", false), get("/backup", false)}},
		"framework-debug": {nil, []tc{get("/actuator/env", true), get("/actuator", true), get("/server-status", true), get("/debug/pprof/heap", true), get("/_profiler/x", true), get("/cgi-bin/test", true),
			get("/actuator/health", false), get("/actuator/health/liveness", false), get("/status", false)}},
		"readonly-paths": {nil, []tc{{req{path: "/static/a.js", method: "POST"}, true}, {req{path: "/assets", method: "DELETE"}, true}, {req{path: "/public/x", method: "PUT"}, true},
			{req{path: "/static/a.js", method: "GET"}, false}, {req{path: "/api/x", method: "POST"}, false}, {req{path: "/staticfiles/x", method: "POST"}, false}}},
		"admin-allowlist": {map[string][]string{"allowed": {"203.0.113.0/24", "2001:db8::/32"}}, []tc{
			{req{path: "/admin", ip: "198.51.100.1"}, true}, {req{path: "/admin/users", ip: "::ffff:198.51.100.1"}, true}, {req{path: "/ADMIN", ip: "2001:db9::1"}, true},
			{req{path: "/admin", ip: "203.0.113.9"}, false}, {req{path: "/admin", ip: "2001:db8::9"}, false},
			{req{path: "/administrator", ip: "198.51.100.1"}, false}, {req{path: "/pricing", ip: "198.51.100.1"}, false},
			{req{path: "/admin", ip: ""}, false}}}, // unknown address: never blocked
		"ip-denylist": {map[string][]string{"cidrs": {"198.51.100.0/24", "192.0.2.7"}}, []tc{
			{req{ip: "198.51.100.200"}, true}, {req{ip: "192.0.2.7"}, true}, {req{ip: "192.0.2.8"}, false}, {req{ip: ""}, false}}},
		"country-block": {map[string][]string{"countries": {"ru", "cn"}}, []tc{
			{req{country: "RU"}, true}, {req{country: "CN"}, true}, {req{country: "DE"}, false}, {req{country: ""}, false}}},
		"country-allow": {map[string][]string{"countries": {"de", "jp"}}, []tc{
			{req{country: "FR"}, true}, {req{country: "DE"}, false}, {req{country: "JP"}, false}, {req{country: ""}, false}}},
		"ai-crawlers": {nil, []tc{{req{ua: "Mozilla/5.0 AppleWebKit/537.36; compatible; GPTBot/1.2; +https://openai.com/gptbot"}, true},
			{req{ua: "ClaudeBot/1.0"}, true}, {req{ua: "Mozilla/5.0 (Macintosh) Safari/605"}, false}, {req{ua: "Googlebot/2.1"}, false}, {req{ua: ""}, false}}},
		"script-clients": {nil, []tc{{req{ua: "python-requests/2.31"}, true}, {req{ua: "curl/8.4.0"}, true}, {req{ua: "Go-http-client/2.0"}, true},
			{req{ua: "Mozilla/5.0"}, false}, {req{ua: ""}, false}}},
		"empty-user-agent": {nil, []tc{{req{ua: ""}, true}, {req{ua: "Mozilla/5.0"}, false}}},
	}
	covered := map[string]bool{}
	for id, c := range cases {
		covered[id] = true
		t.Run(id, func(t *testing.T) {
			p, ok := core.WAFPresetByID(id)
			if !ok {
				t.Fatal("no such preset")
			}
			rules, err := p.Build(c.params, "")
			if err != nil {
				t.Fatal(err)
			}
			for i := range rules {
				rules[i].Code = 970000 + i
			}
			set := compileWAFRules(rules)
			for _, tt := range c.tests {
				res := set.eval(tt.r.q(), true, nil, "")
				if (len(res.codes) > 0) != tt.hit {
					t.Errorf("%+v: hit=%v want %v", tt.r, len(res.codes) > 0, tt.hit)
				}
			}
		})
	}
	// Presets without an edge matcher test here: setting presets, and rate limits (their
	// conditions are covered above, counting in wafrate_test.go).
	for _, p := range core.WAFPresets() {
		if !covered[p.ID] && p.Kind == "rules" && !slices.Contains(p.Requires, core.WAFNeedsRateLimit) {
			t.Errorf("preset %s has no traffic test", p.ID)
		}
	}
}

// The profile the panel sends is what the edge compiles: custom rules must survive the JSON.
func hostWith(t *testing.T, srv *Server, block, closed bool, rules ...core.WAFRule) *hostEntry {
	t.Helper()
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	if block {
		s.Production.Mode = "block"
	}
	if closed {
		s.Production.FailMode = "closed"
	}
	for i := range rules {
		rules[i].Scope = "all"
		rules[i].Name = fmt.Sprintf("r%d", i)
		rules[i].ID = fmt.Sprintf("wfr_%d", i)
	}
	s.Rules, s.NextRuleCode = rules, 979999
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	b, _ := json.Marshal(profile)
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
		t.Fatal(err)
	}
	return srv.tab.Load().hosts["example.com"]
}

type countingWAF struct {
	fakeWAF
	configured [][]core.WAFProfile
	blocked    int
	logged     int
}

func (c *countingWAF) Configure(_ context.Context, ps []core.WAFProfile) error {
	c.configured = append(c.configured, ps)
	return nil
}
func (c *countingWAF) CountRuleHit(a string) {
	if a == "block" {
		c.blocked++
	} else {
		c.logged++
	}
}

func TestInspectWAFCustomRulesBlock(t *testing.T) {
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f})
	e := hostWith(t, srv, true, false, rule(970007, "block", pc("under", false, "/wp-admin")))
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "http://example.com/WP-Admin/x?a=1", nil)
	r.RemoteAddr = "203.0.113.5:4000"
	if srv.inspectWAF(w, r, e, "rid1") {
		t.Fatal("rule did not block")
	}
	if w.Code != 403 || !strings.Contains(w.Body.String(), "WAF_BLOCKED") {
		t.Fatalf("response %d %s", w.Code, w.Body.String())
	}
	if f.called {
		t.Fatal("the engine was asked about a request a rule had blocked")
	}
	if len(f.events) != 1 || f.events[0].Action != "block" || f.events[0].RequestID != "rid1" || f.events[0].ClientIP != "203.0.113.5" ||
		len(f.events[0].Matches) != 1 || f.events[0].Matches[0].RuleID != 970007 {
		t.Fatalf("events %+v", f.events)
	}
	if f.blocked != 1 {
		t.Fatalf("node block counter %d", f.blocked)
	}
	// The event carries nothing of the request but the code (privacy rule).
	if b, _ := json.Marshal(f.events[0]); strings.Contains(string(b), "wp-admin") || strings.Contains(string(b), "a=1") {
		t.Fatalf("event leaks the request: %s", b)
	}
	// A request no rule matches goes on to the engine.
	r2 := httptest.NewRequest("GET", "http://example.com/pricing", nil)
	if !srv.inspectWAF(httptest.NewRecorder(), r2, e, "rid2") || !f.called {
		t.Fatal("clean request refused or not inspected")
	}
	// The engine's profiles never carry rules.
	if len(f.configured) == 0 {
		t.Fatal("no configure")
	}
	for _, ps := range f.configured {
		for _, p := range ps {
			if len(p.Rules) != 0 {
				t.Fatalf("engine profile carries rules: %+v", p)
			}
		}
	}
}

func TestInspectWAFCustomRulesLogMode(t *testing.T) {
	// Environment in log mode: a block rule only logs, and the request continues to the engine;
	// both hit lists end up in one event.
	f := &countingWAF{fakeWAF: fakeWAF{action: "log"}}
	srv := New(Config{WAF: f})
	e := hostWith(t, srv, false, false,
		rule(970001, "log", pc("under", false, "/a")),
		rule(970002, "block", pc("under", false, "/a")))
	w := httptest.NewRecorder()
	if !srv.inspectWAF(w, httptest.NewRequest("GET", "http://example.com/a", nil), e, "r") {
		t.Fatal("log mode blocked")
	}
	if !f.called || len(f.events) != 1 || f.events[0].Action != "log" {
		t.Fatalf("called=%v events=%+v", f.called, f.events)
	}
	got := []int{}
	for _, m := range f.events[0].Matches {
		got = append(got, m.RuleID)
	}
	if !slices.Equal(got, []int{970001, 970002, 942100}) {
		t.Fatalf("matches %v (custom codes first, then the engine's)", got)
	}
	if f.blocked != 0 {
		t.Fatalf("a logged rule counted as a block: %d", f.blocked)
	}

	// Rule hit, engine allows: the rule log is still an event and counted as logged.
	f2 := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv2 := New(Config{WAF: f2})
	e2 := hostWith(t, srv2, true, false, rule(970001, "log", pc("under", false, "/a")))
	f2.fakeWAF.action = "allow"
	// fakeWAF always reports its match list; an "allow" verdict still returns Matches, which is
	// ignored because the action is allow.
	if !srv2.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/a", nil), e2, "r") {
		t.Fatal("blocked")
	}
	if len(f2.events) != 1 || f2.events[0].Action != "log" || f2.logged != 1 {
		t.Fatalf("events %+v logged %d", f2.events, f2.logged)
	}
	if len(f2.events[0].Matches) < 1 || f2.events[0].Matches[0].RuleID != 970001 {
		t.Fatalf("matches %+v", f2.events[0].Matches)
	}
}

// With the engine's own verdict being a block, the merged event is a block with every code.
func TestInspectWAFRuleLogAndEngineBlock(t *testing.T) {
	f := &countingWAF{fakeWAF: fakeWAF{action: "block"}}
	srv := New(Config{WAF: f})
	e := hostWith(t, srv, true, false, rule(970001, "log", pc("under", false, "/a")))
	w := httptest.NewRecorder()
	if srv.inspectWAF(w, httptest.NewRequest("GET", "http://example.com/a", nil), e, "r") || w.Code != 403 {
		t.Fatalf("not blocked: %d", w.Code)
	}
	if len(f.events) != 1 || f.events[0].Action != "block" || len(f.events[0].Matches) != 2 || f.events[0].Matches[0].RuleID != 970001 || f.events[0].Matches[1].RuleID != 942100 {
		t.Fatalf("events %+v", f.events)
	}
}

// Rules hold without a plugin: the WAF being unavailable (here: no WAF configured at all) is
// the engine's failure, not the rules'.
func TestInspectWAFRulesWithoutEngine(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "closed"}[closed], func(t *testing.T) {
			srv := New(Config{})
			e := hostWith(t, srv, true, closed, rule(970001, "block", pc("under", false, "/wp-admin")))
			w := httptest.NewRecorder()
			if srv.inspectWAF(w, httptest.NewRequest("GET", "http://example.com/wp-admin", nil), e, "r") || w.Code != 403 {
				t.Fatalf("rule did not block without the engine: %d", w.Code)
			}
			w = httptest.NewRecorder()
			ok := srv.inspectWAF(w, httptest.NewRequest("GET", "http://example.com/", nil), e, "r")
			if ok == closed {
				t.Fatalf("clean request: allowed=%v closed=%v (the failure policy must still apply)", ok, closed)
			}
		})
	}
}

func TestInspectWAFRulesUseGeoAndClientIP(t *testing.T) {
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f, Geo: geoMap{"203.0.113.9": "DE", "198.51.100.4": "RU"}})
	e := hostWith(t, srv, true, false,
		rule(970001, "block", core.WAFCondition{Field: "country", Op: "in", Values: []string{"RU"}}))
	for ip, want := range map[string]bool{"198.51.100.4:1": false, "203.0.113.9:1": true, "192.0.2.1:1": true /* unknown country */} {
		r := httptest.NewRequest("GET", "http://example.com/", nil)
		r.RemoteAddr = ip
		if got := srv.inspectWAF(httptest.NewRecorder(), r, e, "r"); got != want {
			t.Errorf("%s: allowed=%v want %v", ip, got, want)
		}
	}
	// No geo database installed: country conditions never hit.
	srv2 := New(Config{WAF: &countingWAF{fakeWAF: fakeWAF{action: "allow"}}})
	e2 := hostWith(t, srv2, true, false, rule(970001, "block", core.WAFCondition{Field: "country", Op: "in", Values: []string{"RU"}, Not: true}))
	r := httptest.NewRequest("GET", "http://example.com/", nil)
	r.RemoteAddr = "198.51.100.4:1"
	if !srv2.inspectWAF(httptest.NewRecorder(), r, e2, "r") {
		t.Fatal("blocked on an unknown country")
	}
}

func TestInspectWAFRulesDoNotReachEngineRequest(t *testing.T) {
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f})
	e := hostWith(t, srv, true, false, rule(970001, "block", pc("under", false, "/nothing")))
	_ = srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), e, "r")
	// The engine's request names the profile by ID only (rules are not part of it).
	if f.request.ProfileID != e.waf.ID {
		t.Fatalf("profile %q vs %q", f.request.ProfileID, e.waf.ID)
	}
	var _ wafwire.Request = f.request
}

func benchRules(n int) []core.WAFRule {
	rs := make([]core.WAFRule, 0, n)
	for i := 0; i < n; i++ {
		switch i % 4 {
		case 0:
			rs = append(rs, rule(970000+i, "block", pc("under", false, fmt.Sprintf("/area%d", i), fmt.Sprintf("/zone%d", i))))
		case 1:
			rs = append(rs, rule(970000+i, "log", core.WAFCondition{Field: "user_agent", Op: "contains", Values: []string{fmt.Sprintf("bot%d", i), "scraper"}}))
		case 2:
			rs = append(rs, rule(970000+i, "block", pc("under", false, "/admin"), core.WAFCondition{Field: "client_ip", Op: "in", Values: []string{"203.0.113.0/24"}, Not: true}))
		default:
			rs = append(rs, rule(970000+i, "block", pc("contains", false, fmt.Sprintf("/.x%d", i)), core.WAFCondition{Field: "method", Op: "in", Values: []string{"POST", "PUT"}}))
		}
	}
	return rs
}

// 50 rules, none hitting: the per-request budget in the proposal is 5 µs.
func BenchmarkWAFRules50(b *testing.B) {
	set := compileWAFRules(benchRules(50))
	ip := netip.MustParseAddr("198.51.100.20")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		q := wafRuleRequest{method: "GET", userAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/120 Safari/537.36", rawPath: "/products/widgets/blue-widget-42", ip: ip}
		if res := set.eval(&q, true, nil, ""); res.blocked {
			b.Fatal("unexpected hit")
		}
	}
}
