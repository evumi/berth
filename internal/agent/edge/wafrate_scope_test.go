package edge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Rule codes are assigned per project, all starting at core.WAFRuleCodeMin, so two projects'
// first rate rules carry the same code. These tests pin that a count belongs to one environment
// of one organization, whatever the codes, limits and windows have in common.

type rateHost struct{ host, org, env, svc string }

func applyRateHosts(t *testing.T, srv *Server, version string, hosts ...rateHost) {
	t.Helper()
	pl := core.DefaultWAFPlatform()
	pl.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.Mode = true, "block"
	rule := rateRule(core.WAFRuleCodeMin, "block", 2, 60, pc("equals", false, "/login"))
	rule.Scope, rule.Name, rule.ID = "all", "login", "wfr_login"
	s.Rules, s.NextRuleCode = []core.WAFRule{rule}, core.WAFRuleCodeMin+1
	b, err := json.Marshal(core.EffectiveWAF(pl, s, core.EnvProduction, nil))
	if err != nil {
		t.Fatal(err)
	}
	ae := &agentpb.ApplyEdge{Version: version}
	for _, h := range hosts {
		ae.Hosts = append(ae.Hosts, &agentpb.EdgeHost{Host: h.host, OrgId: h.org, EnvId: h.env, ServiceId: h.svc, WafProfileJson: b})
	}
	if err := srv.Apply(ae); err != nil {
		t.Fatal(err)
	}
}

// login sends one POST /login through the real request path and reports whether it was limited.
func login(srv *Server, host, client string) bool {
	r := httptest.NewRequest("POST", "http://"+host+"/login", nil)
	r.RemoteAddr = client + ":4000"
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w.Code == http.StatusTooManyRequests
}

func exhaust(t *testing.T, srv *Server, host, client string) {
	t.Helper()
	for i := range 2 {
		if login(srv, host, client) {
			t.Fatalf("%s: request %d within the limit was refused", host, i+1)
		}
	}
	if !login(srv, host, client) {
		t.Fatalf("%s: the third request was not limited", host)
	}
}

func TestRateCountsAreIsolated(t *testing.T) {
	const client = "203.0.113.5"
	for _, tt := range []struct {
		name string
		a, b rateHost
		// shared: the two hosts are one environment, so they share one count.
		shared bool
	}{
		{name: "other organization", a: rateHost{"a.example", "org_a", "env_a", "svc_a"}, b: rateHost{"b.example", "org_b", "env_b", "svc_b"}},
		{name: "other project of the same organization", a: rateHost{"a.example", "org_a", "env_p1", "svc_a"}, b: rateHost{"b.example", "org_a", "env_p2", "svc_b"}},
		{name: "production and preview of one service", a: rateHost{"a.example", "org_a", "env_prod", "svc_a"}, b: rateHost{"pr-1.example", "org_a", "env_pr1", "svc_a"}},
		{name: "two hosts of one environment", a: rateHost{"a.example", "org_a", "env_a", "svc_a"}, b: rateHost{"www.a.example", "org_a", "env_a", "svc_a"}, shared: true},
		{name: "two services of one environment", a: rateHost{"a.example", "org_a", "env_a", "svc_a"}, b: rateHost{"api.a.example", "org_a", "env_a", "svc_b"}, shared: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := newFakeClock()
			srv := New(Config{WAF: &countingWAF{fakeWAF: fakeWAF{action: "allow"}}, Now: clk.Now})
			applyRateHosts(t, srv, "1", tt.a, tt.b)
			exhaust(t, srv, tt.a.host, client)
			if got := login(srv, tt.b.host, client); got != tt.shared {
				t.Fatalf("a client over the limit on %s: limited on %s = %v, want %v", tt.a.host, tt.b.host, got, tt.shared)
			}
		})
	}
}

// A route push replaces the host table, not the counts: a client cannot get a fresh budget from
// a deployment, and a pushed neighbour does not inherit one.
func TestRateCountsSurviveRouteUpdate(t *testing.T) {
	const client = "203.0.113.5"
	a := rateHost{"a.example", "org_a", "env_a", "svc_a"}
	b := rateHost{"b.example", "org_b", "env_b", "svc_b"}
	clk := newFakeClock()
	srv := New(Config{WAF: &countingWAF{fakeWAF: fakeWAF{action: "allow"}}, Now: clk.Now})
	applyRateHosts(t, srv, "1", a)
	exhaust(t, srv, a.host, client)
	applyRateHosts(t, srv, "2", a, b)
	if !login(srv, a.host, client) {
		t.Fatal("the route update reset the client's count")
	}
	if login(srv, b.host, client) {
		t.Fatal("a tenant added by a route update inherited another tenant's count")
	}
	// The hostname moves to another environment (a promoted preview): its count is that one's.
	applyRateHosts(t, srv, "3", rateHost{a.host, "org_a", "env_new", "svc_a"}, b)
	if login(srv, a.host, client) {
		t.Fatal("the hostname kept the count of the environment it left")
	}
}
