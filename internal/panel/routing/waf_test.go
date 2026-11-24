package routing

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestWAFMixedAgentVersions(t *testing.T) {
	for _, closed := range []bool{false, true} {
		in := edgeInput()
		p := core.DefaultWAFPlatform()
		p.Enabled = true
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		if closed {
			s.Production.FailMode = "closed"
		}
		in.Edge.Hosts["dom_api"] = EdgeHost{WAF: core.EffectiveWAF(p, s, core.EnvProduction, nil)}
		modern, err := Render(in, Options{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range modern.Edge.Hosts {
			if h.Host == "api.example.org" {
				found = len(h.WafProfileJson) > 0
			}
		}
		if !found {
			t.Fatal("modern agent lost WAF policy")
		}
		old, err := Render(in, Options{NoWAF: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range old.Edge.Hosts {
			if h.Host == "api.example.org" && (closed || len(h.WafProfileJson) > 0) {
				t.Fatal("unsupported policy sent to old agent")
			}
		}
		if closed && !strings.Contains(string(old.YAML), "waf-unavailable") {
			t.Fatal("closed old agent has no unavailable page")
		}
	}
}

// An agent that understands WAF profiles but not custom rules (waf set, waf_rules not) must
// never enforce a weaker policy than configured: the rules are not sent, and a fail-closed host
// that carries rules gets the static page instead.
func TestWAFRulesNeedTheAgentCapability(t *testing.T) {
	rules := []core.WAFRule{{Code: 970000, Enabled: true, Action: "block", Scope: "all",
		Conditions: []core.WAFCondition{{Field: "path", Op: "under", Values: []string{"/wp-admin"}}}}}
	for _, tt := range []struct {
		name         string
		closed       bool
		rules        []core.WAFRule
		wantProfile  bool
		wantRules    bool
		wantUnavail  bool
		noWAFRules   bool
		wantRulesOld bool
	}{
		{"modern agent gets rules", false, rules, true, true, false, false, false},
		{"old agent: open host keeps CRS, loses rules", false, rules, true, false, false, true, false},
		{"old agent: closed host with rules is unavailable", true, rules, false, false, true, true, false},
		{"old agent: closed host without rules is unaffected", true, nil, true, false, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := edgeInput()
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			if tt.closed {
				s.Production.FailMode = "closed"
			}
			s.Rules, s.NextRuleCode = tt.rules, 970001
			prof := core.EffectiveWAF(p, s, core.EnvProduction, nil)
			in.Edge.Hosts["dom_api"] = EdgeHost{WAF: prof}
			out, err := Render(in, Options{NoWAFRules: tt.noWAFRules})
			if err != nil {
				t.Fatal(err)
			}
			var got *core.WAFProfile
			for _, h := range out.Edge.Hosts {
				if h.Host == "api.example.org" && len(h.WafProfileJson) > 0 {
					got = &core.WAFProfile{}
					if err := json.Unmarshal(h.WafProfileJson, got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if (got != nil) != tt.wantProfile || got != nil && (len(got.Rules) > 0) != tt.wantRules {
				t.Fatalf("profile sent=%v rules=%v", got != nil, got != nil && len(got.Rules) > 0)
			}
			if got != nil && got.ID != prof.ID {
				t.Fatal("stripping the rules changed the profile ID")
			}
			if unavail := strings.Contains(string(out.YAML), "waf-unavailable"); unavail != tt.wantUnavail {
				t.Fatalf("unavailable page=%v, want %v", unavail, tt.wantUnavail)
			}
			if len(prof.Rules) != len(tt.rules) {
				t.Fatal("Render modified the caller's profile")
			}
		})
	}
}

type capsFake struct{ waf, rules, rate bool }

func (c capsFake) WAF(string) bool          { return c.waf }
func (c capsFake) WAFRules(string) bool     { return c.rules }
func (c capsFake) WAFRateLimit(string) bool { return c.rate }

// The refresher asks the capability source per node and a source that cannot answer counts as
// "no".
func TestRefresherWAFRulesCapability(t *testing.T) {
	r := &Refresher{}
	if r.wafRules("n") {
		t.Fatal("no capability source: rules must not be sent")
	}
	r.SetWAFCaps(struct{ WAFOnly }{})
	if r.wafRules("n") {
		t.Fatal("a source without the question must count as no")
	}
	r.SetWAFCaps(capsFake{waf: true, rules: true})
	if !r.wafRules("n") {
		t.Fatal("capable agent")
	}
	r.SetWAFCaps(capsFake{waf: true})
	if r.wafRules("n") {
		t.Fatal("agent without waf_rules")
	}
}

type WAFOnly struct{}

func (WAFOnly) WAF(string) bool { return true }

// An agent that evaluates rules but cannot count requests (waf_rules set, waf_rate_limit not)
// must never receive rate rules as enforceable: they are left out, the other rules stay, and a
// fail-closed host that carries one gets the static page.
func TestWAFRateRulesNeedTheAgentCapability(t *testing.T) {
	plain := core.WAFRule{Code: 970000, Enabled: true, Action: "block", Scope: "all",
		Conditions: []core.WAFCondition{{Field: "path", Op: "under", Values: []string{"/wp-admin"}}}}
	rated := core.WAFRule{Code: 970001, Enabled: true, Action: "block", Scope: "all",
		Conditions: []core.WAFCondition{{Field: "path", Op: "equals", Values: []string{"/login"}}},
		Rate:       &core.WAFRate{Requests: 10, WindowSeconds: 60}}
	for _, tt := range []struct {
		name        string
		closed      bool
		rules       []core.WAFRule
		noRate      bool
		wantCodes   []int
		wantUnavail bool
	}{
		{"modern agent gets both", false, []core.WAFRule{plain, rated}, false, []int{970000, 970001}, false},
		{"no limiter: open host keeps the plain rule only", false, []core.WAFRule{plain, rated}, true, []int{970000}, false},
		{"no limiter: only a rate rule leaves no rules", false, []core.WAFRule{rated}, true, nil, false},
		{"no limiter: closed host with a rate rule is unavailable", true, []core.WAFRule{plain, rated}, true, nil, true},
		{"no limiter: closed host with plain rules is unaffected", true, []core.WAFRule{plain}, true, []int{970000}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := edgeInput()
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			if tt.closed {
				s.Production.FailMode = "closed"
			}
			s.Rules, s.NextRuleCode = tt.rules, 970002
			prof := core.EffectiveWAF(p, s, core.EnvProduction, nil)
			in.Edge.Hosts["dom_api"] = EdgeHost{WAF: prof}
			out, err := Render(in, Options{NoWAFRate: tt.noRate})
			if err != nil {
				t.Fatal(err)
			}
			var got *core.WAFProfile
			for _, h := range out.Edge.Hosts {
				if h.Host == "api.example.org" && len(h.WafProfileJson) > 0 {
					got = &core.WAFProfile{}
					if err := json.Unmarshal(h.WafProfileJson, got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if unavail := strings.Contains(string(out.YAML), "waf-unavailable"); unavail != tt.wantUnavail {
				t.Fatalf("unavailable page=%v, want %v", unavail, tt.wantUnavail)
			}
			if tt.wantUnavail {
				if got != nil {
					t.Fatal("a profile went to an agent that would enforce less")
				}
				return
			}
			if got == nil {
				t.Fatal("no profile sent")
			}
			var codes []int
			for _, r := range got.Rules {
				codes = append(codes, r.Code)
				if tt.noRate && r.Rate != nil {
					t.Fatal("a rate rule was sent to an agent that cannot count")
				}
			}
			if !slices.Equal(codes, tt.wantCodes) {
				t.Fatalf("rules sent %v, want %v", codes, tt.wantCodes)
			}
			if got.ID != prof.ID || len(prof.Rules) != len(tt.rules) {
				t.Fatal("stripping changed the profile ID or the caller's profile")
			}
		})
	}
}

func TestRefresherWAFRateLimitCapability(t *testing.T) {
	r := &Refresher{}
	if r.wafRate("n") {
		t.Fatal("no capability source: rate rules must not be sent")
	}
	r.SetWAFCaps(struct{ WAFOnly }{})
	if r.wafRate("n") {
		t.Fatal("a source without the question must count as no")
	}
	r.SetWAFCaps(capsFake{waf: true, rules: true, rate: true})
	if !r.wafRate("n") {
		t.Fatal("capable agent")
	}
	r.SetWAFCaps(capsFake{waf: true, rules: true})
	if r.wafRate("n") {
		t.Fatal("agent without waf_rate_limit")
	}
}

// A node whose WAF plugin is not installed (NoWAF) but whose edge judges custom rules still
// gets a fail-open host's rules: they never needed the plugin. Without rules, or on an agent
// without the rules capability, it gets no profile, and a fail-closed host stays unavailable.
func TestWAFRulesWithoutThePlugin(t *testing.T) {
	rules := []core.WAFRule{{Code: 970000, Enabled: true, Action: "block", Scope: "all",
		Conditions: []core.WAFCondition{{Field: "path", Op: "under", Values: []string{"/wp-admin"}}}}}
	for _, tt := range []struct {
		name                    string
		closed, noRules         bool
		rules                   []core.WAFRule
		wantProfile, wantUnavai bool
	}{
		{"open host with rules: rules only", false, false, rules, true, false},
		{"open host without rules: nothing", false, false, nil, false, false},
		{"agent without rules capability: nothing", false, true, rules, false, false},
		{"closed host: unavailable page", true, false, rules, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := edgeInput()
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			if tt.closed {
				s.Production.FailMode = "closed"
			}
			s.Rules, s.NextRuleCode = tt.rules, 970001
			in.Edge.Hosts["dom_api"] = EdgeHost{WAF: core.EffectiveWAF(p, s, core.EnvProduction, nil)}
			out, err := Render(in, Options{NoWAF: true, NoWAFRules: tt.noRules})
			if err != nil {
				t.Fatal(err)
			}
			var got *core.WAFProfile
			for _, h := range out.Edge.Hosts {
				if h.Host == "api.example.org" && len(h.WafProfileJson) > 0 {
					got = &core.WAFProfile{}
					if err := json.Unmarshal(h.WafProfileJson, got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if (got != nil) != tt.wantProfile || got != nil && len(got.Rules) != 1 {
				t.Fatalf("profile %+v, want sent=%v", got, tt.wantProfile)
			}
			if unavail := strings.Contains(string(out.YAML), "waf-unavailable"); unavail != tt.wantUnavai {
				t.Fatalf("unavailable page=%v", unavail)
			}
		})
	}
}
