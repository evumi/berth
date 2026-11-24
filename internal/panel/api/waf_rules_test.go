package api

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
)

// wafFake is a WAFManager with the platform switched on and a settable list of nodes whose
// agent cannot evaluate rules.
type wafFake struct{ unsupported, noRate []string }

func (wafFake) View(context.Context) (*waf.View, error) {
	return &waf.View{Settings: core.DefaultWAFPlatform(), Nodes: []waf.NodeStatus{}}, nil
}
func (wafFake) Settings(context.Context) (core.WAFPlatform, error) {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	return p, nil
}
func (wafFake) Put(context.Context, core.WAFPlatform) error { return nil }
func (wafFake) Kick()                                       {}
func (wafFake) Reinstall()                                  {}
func (f wafFake) RulesUnsupported(context.Context) ([]string, error) {
	return f.unsupported, nil
}
func (f wafFake) RateUnsupported(context.Context) ([]string, error) { return f.noRate, nil }

type geoFake struct{ ready bool }

func (g geoFake) View(context.Context) (*georouting.View, error) {
	v := &georouting.View{Settings: core.GeoPlatform{Enabled: g.ready}}
	if g.ready {
		v.Nodes = []georouting.NodeStatus{{Node: "n1", GeoStatus: core.GeoStatus{State: "ready"}}}
	}
	return v, nil
}
func (geoFake) Put(context.Context, core.GeoPlatform) error { return nil }
func (geoFake) Kick()                                       {}

type wafProjectView struct {
	Settings      core.WAFSettings `json:"settings"`
	GeoAvailable  bool             `json:"geo_available"`
	RuleUpdates   map[string]int   `json:"rule_updates"`
	RulesWarning  string           `json:"rules_warning"`
	RoutesWarning string           `json:"routes_warning"`
	Effective     struct {
		Production *core.WAFProfile `json:"production"`
		Previews   *core.WAFProfile `json:"previews"`
	} `json:"effective"`
}

func wafRulesWorld(t *testing.T) (*harness, *world, string) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = wafFake{}
	return h, w, "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
}

func ruleBody(name, path string) map[string]any {
	return map[string]any{"name": name, "action": "block", "conditions": []map[string]any{{"field": "path", "op": "under", "values": []string{path}}}}
}

func TestWAFPresetCatalogueEndpoint(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	var out struct {
		Items []core.WAFPresetView `json:"items"`
	}
	w.owner.must(200, "GET", base+"/presets", nil, &out)
	if len(out.Items) != 17 {
		t.Fatalf("%d presets", len(out.Items))
	}
	byID := map[string]core.WAFPresetView{}
	for _, p := range out.Items {
		byID[p.ID] = p
	}
	if p := byID["wordpress-probes"]; !p.Available || len(p.Rules) != 1 || p.Rules[0].Code != 0 || p.Rules[0].Preset == nil || p.Version != 1 {
		t.Fatalf("wordpress-probes %+v", p)
	}
	if p := byID["login-rate-limit"]; !p.Available || p.Unavailable != "" || len(p.Rules) != 1 || p.Rules[0].Rate == nil {
		t.Fatalf("login-rate-limit %+v", p)
	}
	if p := byID["admin-allowlist"]; len(p.Rules) != 0 || len(p.Params) != 2 || !p.Params[1].Required {
		t.Fatalf("admin-allowlist %+v", p)
	}
	// The catalogue is static: no tenant data, and another org's project id is not found.
	if r := w.owner.do("GET", "/orgs/"+w.orgA+"/projects/prj_nope/waf/presets", nil); r.status != 404 {
		t.Fatalf("unknown project: %d", r.status)
	}
}

func TestWAFPresetApply(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	c := w.owner
	var res struct {
		Rules []core.WAFRule `json:"rules"`
	}
	c.must(201, "POST", base+"/presets/wordpress-probes/apply", nil, &res)
	if len(res.Rules) != 1 || res.Rules[0].Code != 970000 || res.Rules[0].ID == "" || !res.Rules[0].Enabled || res.Rules[0].Action != "block" ||
		res.Rules[0].Preset == nil || res.Rules[0].Preset.ID != "wordpress-probes" || res.Rules[0].Preset.Version != 1 {
		t.Fatalf("applied %+v", res.Rules)
	}
	first := res.Rules[0]
	// The same preset twice makes a second, independent rule with the next code.
	c.must(201, "POST", base+"/presets/wordpress-probes/apply", map[string]any{"action": "log"}, &res)
	if res.Rules[0].Code != 970001 || res.Rules[0].Action != "log" {
		t.Fatalf("second apply %+v", res.Rules)
	}
	// Parameters, with defaults for the ones left out.
	c.must(201, "POST", base+"/presets/admin-allowlist/apply", map[string]any{"params": map[string][]string{"allowed": {"203.0.113.0/24"}}}, &res)
	if got := res.Rules[0].Conditions; len(got) != 2 || got[0].Values[0] != "/admin" || got[1].Values[0] != "203.0.113.0/24" || !got[1].Not {
		t.Fatalf("allowlist %+v", got)
	}
	var v wafProjectView
	c.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != 3 || v.Settings.NextRuleCode != 970003 || len(v.RuleUpdates) != 0 {
		t.Fatalf("settings %+v updates %v", v.Settings, v.RuleUpdates)
	}
	// Copy, not link: editing the rule leaves its origin hint and nothing re-derives it.
	c.must(200, "PATCH", base+"/rules/"+first.ID, map[string]any{"name": "mine", "conditions": []map[string]any{{"field": "path", "op": "equals", "values": []string{"/only-this"}}}}, nil)
	c.must(200, "GET", base, nil, &v)
	if r := v.Settings.Rules[0]; r.Name != "mine" || r.Conditions[0].Values[0] != "/only-this" || r.Preset == nil || r.Preset.ID != "wordpress-probes" {
		t.Fatalf("edited %+v", r)
	}
	// Deleting never hands the code out again.
	c.must(204, "DELETE", base+"/rules/"+v.Settings.Rules[2].ID, nil, nil)
	c.must(201, "POST", base+"/presets/dotfile-probes/apply", nil, &res)
	if res.Rules[0].Code != 970003 {
		t.Fatalf("code reused: %d", res.Rules[0].Code)
	}

	// Refused, with a reason, and nothing saved.
	for _, tt := range []struct {
		name   string
		preset string
		body   any
		status int
	}{
		{"unknown preset", "no-such", nil, 404},
		{"required parameter missing", "admin-allowlist", nil, 422},
		{"invalid parameter", "ip-denylist", map[string]any{"params": map[string][]string{"cidrs": {"300.1.1.1"}}}, 422},
		{"unknown parameter", "ip-denylist", map[string]any{"params": map[string][]string{"cidrs": {"10.0.0.0/8"}, "x": {"y"}}}, 422},
		{"bad action", "dotfile-probes", map[string]any{"action": "allow"}, 422},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := c.do("POST", base+"/presets/"+tt.preset+"/apply", tt.body)
			if r.status != tt.status {
				t.Fatalf("status %d %s", r.status, r.body)
			}
		})
	}
	c.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != 3 || v.Settings.APICompat {
		t.Fatalf("a refused apply changed the settings: %d rules, compat %v", len(v.Settings.Rules), v.Settings.APICompat)
	}
}

// limiterSupported switches the build's rate-limit feature for one test and restores it after.
func limiterSupported(t *testing.T, on bool) {
	t.Helper()
	old := core.WAFRateLimitSupported
	core.WAFRateLimitSupported = on
	t.Cleanup(func() { core.WAFRateLimitSupported = old })
}

// A build without the limiter refuses rate presets and rate rules with a reason, and stores
// nothing.
func TestWAFRateRefusedWithoutTheLimiter(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	limiterSupported(t, false)
	c := w.owner
	r := c.do("POST", base+"/presets/login-rate-limit/apply", nil)
	if r.status != 501 || !strings.Contains(string(r.body), "not available yet") {
		t.Fatalf("preset: %d %s", r.status, r.body)
	}
	withRate := ruleBody("rated", "/a")
	withRate["rate"] = map[string]int{"requests": 5, "window_seconds": 60}
	if r := c.do("POST", base+"/rules", withRate); r.status != 501 || !strings.Contains(string(r.body), "not available yet") {
		t.Fatalf("rate: %d %s", r.status, r.body)
	}
	c.must(501, "PUT", base, map[string]any{"rules": []map[string]any{{"name": "r", "enabled": true, "action": "block", "scope": "all", "conditions": withRate["conditions"], "rate": withRate["rate"]}}}, nil)
	var v wafProjectView
	c.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != 0 {
		t.Fatalf("a refused request stored something: %+v", v.Settings.Rules)
	}
}

func TestWAFRateAndCompatApply(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	var res struct {
		Rules []core.WAFRule `json:"rules"`
	}
	w.owner.must(201, "POST", base+"/presets/login-rate-limit/apply", nil, &res)
	if res.Rules[0].Rate == nil || res.Rules[0].Rate.Requests != 10 {
		t.Fatalf("%+v", res.Rules)
	}
	w.owner.must(201, "POST", base+"/presets/rest-api-compat/apply", nil, &res)
	var v wafProjectView
	w.owner.must(200, "GET", base, nil, &v)
	if !v.Settings.APICompat || len(res.Rules) != 0 {
		t.Fatalf("compat %v rules %v", v.Settings.APICompat, res.Rules)
	}
}

func TestWAFRuleCRUD(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	c := w.owner
	var rule core.WAFRule
	c.must(201, "POST", base+"/rules", ruleBody("Block admin", "/admin"), &rule)
	if rule.ID == "" || rule.Code != 970000 || !rule.Enabled || rule.Scope != "all" || rule.Preset != nil {
		t.Fatalf("created %+v", rule)
	}
	// The server owns id, code and origin: unknown fields are errors, not ignored.
	c.must(422, "PATCH", base+"/rules/"+rule.ID, map[string]any{"code": 970999}, nil)
	c.must(422, "PATCH", base+"/rules/"+rule.ID, map[string]any{"preset": map[string]any{"id": "x", "version": 1}}, nil)
	var up core.WAFRule
	c.must(200, "PATCH", base+"/rules/"+rule.ID, map[string]any{"enabled": false, "action": "log", "scope": "previews"}, &up)
	if up.Enabled || up.Action != "log" || up.Scope != "previews" || up.Code != rule.Code || up.Name != "Block admin" || len(up.Conditions) != 1 {
		t.Fatalf("patched %+v", up)
	}
	c.must(200, "PATCH", base+"/rules/"+rule.ID, map[string]any{"enabled": true}, &up)
	if !up.Enabled || up.Action != "log" {
		t.Fatalf("partial patch lost fields: %+v", up)
	}

	// Invalid rules: nothing but literals, known fields and operators.
	bad := []struct {
		name string
		body map[string]any
	}{
		{"no name", map[string]any{"action": "block", "conditions": ruleBody("x", "/a")["conditions"]}},
		{"no conditions", map[string]any{"name": "x", "action": "block"}},
		{"empty conditions", map[string]any{"name": "x", "action": "block", "conditions": []any{}}},
		{"unknown op", map[string]any{"name": "x", "action": "block", "conditions": []map[string]any{{"field": "path", "op": "matches", "values": []string{"/a.*"}}}}},
		{"regex-like op", map[string]any{"name": "x", "action": "block", "conditions": []map[string]any{{"field": "path", "op": "regex", "values": []string{"^/a"}}}}},
		{"header field", map[string]any{"name": "x", "action": "block", "conditions": []map[string]any{{"field": "header", "op": "contains", "values": []string{"a"}}}}},
		{"relative path", map[string]any{"name": "x", "action": "block", "conditions": []map[string]any{{"field": "path", "op": "under", "values": []string{"a"}}}}},
		{"bad cidr", map[string]any{"name": "x", "action": "block", "conditions": []map[string]any{{"field": "client_ip", "op": "in", "values": []string{"10.0.0.0/99"}}}}},
		{"bad action", map[string]any{"name": "x", "action": "allow", "conditions": ruleBody("x", "/a")["conditions"]}},
		{"bad scope", map[string]any{"name": "x", "action": "block", "scope": "staging", "conditions": ruleBody("x", "/a")["conditions"]}},
		{"long name", ruleBody(strings.Repeat("n", 101), "/a")},
		{"conditions of the wrong type", map[string]any{"name": "x", "action": "block", "code": 5, "conditions": "no"}},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			if r := c.do("POST", base+"/rules", tt.body); r.status != 422 && r.status != 400 {
				t.Fatalf("status %d %s", r.status, r.body)
			}
		})
	}
	// A rate limit can be set, edited and cleared; its numbers are validated.
	withRate := ruleBody("rated", "/a")
	withRate["rate"] = map[string]int{"requests": 5, "window_seconds": 60}
	var rated core.WAFRule
	c.must(201, "POST", base+"/rules", withRate, &rated)
	if rated.Rate == nil || rated.Rate.Requests != 5 || rated.Rate.WindowSeconds != 60 {
		t.Fatalf("rate %+v", rated.Rate)
	}
	c.must(422, "PATCH", base+"/rules/"+rule.ID, map[string]any{"rate": map[string]int{"requests": 0, "window_seconds": 60}}, nil)
	c.must(422, "PATCH", base+"/rules/"+rule.ID, map[string]any{"rate": map[string]int{"requests": 5, "window_seconds": core.WAFMaxRateWindow + 1}}, nil)
	c.must(200, "PATCH", base+"/rules/"+rule.ID, map[string]any{"rate": map[string]int{"requests": 7, "window_seconds": 30}}, &up)
	if up.Rate == nil || up.Rate.Requests != 7 {
		t.Fatalf("patched rate %+v", up.Rate)
	}
	var cleared core.WAFRule
	c.must(200, "PATCH", base+"/rules/"+rule.ID, map[string]any{"rate": nil}, &cleared) // clearing is fine
	if cleared.Rate != nil {
		t.Fatalf("rate not cleared: %+v", cleared.Rate)
	}
	c.must(204, "DELETE", base+"/rules/"+rated.ID, nil, nil)
	c.must(404, "PATCH", base+"/rules/wfr_nope", map[string]any{"enabled": false}, nil)
	c.must(404, "DELETE", base+"/rules/wfr_nope", nil, nil)

	c.must(204, "DELETE", base+"/rules/"+rule.ID, nil, nil)
	c.must(404, "DELETE", base+"/rules/"+rule.ID, nil, nil)
	var v wafProjectView
	c.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != 0 || v.Settings.NextRuleCode != 970002 {
		t.Fatalf("after delete: %d rules, next %d", len(v.Settings.Rules), v.Settings.NextRuleCode)
	}
}

func TestWAFRuleLimit(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	for i := 0; i < core.WAFMaxRules; i++ {
		w.owner.must(201, "POST", base+"/rules", ruleBody(fmt.Sprintf("r%d", i), fmt.Sprintf("/p%d", i)), nil)
	}
	if r := w.owner.do("POST", base+"/rules", ruleBody("one too many", "/x")); r.status != 409 {
		t.Fatalf("over the limit: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", base+"/presets/dotfile-probes/apply", nil); r.status != 409 {
		t.Fatalf("preset over the limit: %d %s", r.status, r.body)
	}
	var v wafProjectView
	w.owner.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != core.WAFMaxRules {
		t.Fatalf("%d rules", len(v.Settings.Rules))
	}
}

func TestWAFPutKeepsServerOwnedRuleFields(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	c := w.owner
	var a core.WAFRule
	c.must(201, "POST", base+"/rules", ruleBody("a", "/a"), &a)
	c.must(201, "POST", base+"/rules", ruleBody("b", "/b"), nil)
	var v wafProjectView
	c.must(200, "GET", base, nil, &v)

	// A PUT without rules leaves them (and the code counter) alone, whatever next_rule_code says.
	c.must(200, "PUT", base, map[string]any{"anomaly_threshold": 7, "next_rule_code": 970000}, &v)
	if len(v.Settings.Rules) != 2 || v.Settings.NextRuleCode != 970002 || v.Settings.AnomalyThreshold != 7 {
		t.Fatalf("%+v", v.Settings)
	}
	// A PUT with rules: known IDs keep their code (a forged code is ignored), unknown IDs and
	// new rules get fresh IDs and the next codes, and the counter cannot be wound back.
	put := map[string]any{"next_rule_code": 970000, "rules": []map[string]any{
		{"id": a.ID, "code": 970555, "name": "a renamed", "enabled": true, "action": "log", "scope": "all", "conditions": a.Conditions},
		{"id": "wfr_forged", "code": 970000, "name": "new1", "enabled": true, "action": "block", "scope": "all", "conditions": a.Conditions, "preset": map[string]any{"id": "x", "version": 1}},
		{"name": "new2", "enabled": true, "action": "block", "scope": "all", "conditions": a.Conditions},
	}}
	c.must(200, "PUT", base, put, &v)
	rs := v.Settings.Rules
	if len(rs) != 3 || rs[0].ID != a.ID || rs[0].Code != a.Code || rs[0].Name != "a renamed" ||
		rs[1].ID == "wfr_forged" || rs[1].Code != 970002 || rs[1].Preset != nil || rs[2].Code != 970003 || v.Settings.NextRuleCode != 970004 {
		t.Fatalf("reconciled %+v next %d", rs, v.Settings.NextRuleCode)
	}
	// Two entries claiming one stored rule would share a code: refused.
	put["rules"] = []map[string]any{
		{"id": a.ID, "name": "x", "enabled": true, "action": "log", "scope": "all", "conditions": a.Conditions},
		{"id": a.ID, "name": "y", "enabled": true, "action": "log", "scope": "all", "conditions": a.Conditions}}
	c.must(422, "PUT", base, put, nil)
	// An empty list removes every rule.
	c.must(200, "PUT", base, map[string]any{"rules": []any{}}, &v)
	if len(v.Settings.Rules) != 0 || v.Settings.NextRuleCode != 970004 {
		t.Fatalf("%+v", v.Settings)
	}
	// Rate rules go through the generic settings route as well, validated like the others.
	put["rules"] = []map[string]any{{"name": "r", "enabled": true, "action": "block", "scope": "all", "conditions": a.Conditions, "rate": map[string]int{"requests": 5, "window_seconds": 60}}}
	c.must(200, "PUT", base, put, &v)
	if len(v.Settings.Rules) != 1 || v.Settings.Rules[0].Rate == nil || v.Settings.Rules[0].Rate.Requests != 5 {
		t.Fatalf("PUT dropped the rate: %+v", v.Settings.Rules)
	}
	put["rules"] = []map[string]any{{"name": "r", "enabled": true, "action": "block", "scope": "all", "conditions": a.Conditions, "rate": map[string]int{"requests": 0, "window_seconds": 60}}}
	c.must(422, "PUT", base, put, nil)
}

func TestWAFEffectiveProfilesCarryRules(t *testing.T) {
	_, w, base := wafRulesWorld(t)
	c := w.owner
	var v wafProjectView
	c.must(200, "PUT", base, map[string]any{"production": map[string]any{"enabled": true, "mode": "log", "paranoia": 1, "fail_mode": "inherit"}}, &v)
	c.must(201, "POST", base+"/rules", ruleBody("prod only", "/p"), nil)
	var r2 core.WAFRule
	body := ruleBody("both", "/b")
	body["scope"] = "all"
	c.must(201, "POST", base+"/rules", body, &r2)
	c.must(200, "GET", base, nil, &v)
	if v.Effective.Production == nil || len(v.Effective.Production.Rules) != 2 || v.Effective.Previews != nil {
		t.Fatalf("effective %+v", v.Effective)
	}
	for _, r := range v.Effective.Production.Rules {
		if r.Name != "" || r.ID != "" {
			t.Fatalf("effective rule carries names: %+v", r)
		}
	}
}

func TestWAFRulesCrossTenant(t *testing.T) {
	h, w, base := wafRulesWorld(t)
	a := w.owner
	var ruleA core.WAFRule
	a.must(201, "POST", base+"/rules", ruleBody("A's rule", "/secret-a"), &ruleA)

	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project `json:"project"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	ob := "/orgs/" + orgB.ID + "/projects/"
	bBase := ob + projB.Project.ID + "/waf"
	var ruleB core.WAFRule
	b.must(201, "POST", bBase+"/rules", ruleBody("B's rule", "/b"), &ruleB)

	// B's routes with A's project ID, A's routes as B, and A's rule ID on B's own project.
	aProj := ob + w.project + "/waf"
	for _, tt := range []struct{ method, path string }{
		{"GET", aProj}, {"PUT", aProj}, {"GET", aProj + "/presets"},
		{"POST", aProj + "/presets/dotfile-probes/apply"}, {"POST", aProj + "/rules"},
		{"PATCH", aProj + "/rules/" + ruleA.ID}, {"DELETE", aProj + "/rules/" + ruleA.ID},
		{"GET", base}, {"POST", base + "/rules"}, {"PATCH", base + "/rules/" + ruleA.ID}, {"DELETE", base + "/rules/" + ruleA.ID},
		{"POST", base + "/presets/dotfile-probes/apply"},
		{"PATCH", bBase + "/rules/" + ruleA.ID}, {"DELETE", bBase + "/rules/" + ruleA.ID},
	} {
		var body any
		switch tt.method {
		case "POST":
			body = ruleBody("x", "/x")
		case "PATCH":
			body = map[string]any{"enabled": false}
		case "PUT":
			body = map[string]any{"anomaly_threshold": 9}
		}
		if r := b.do(tt.method, tt.path, body); r.status != 404 {
			t.Errorf("%s %s: %d %s", tt.method, tt.path, r.status, r.body)
		} else if strings.Contains(string(r.body), "secret-a") {
			t.Errorf("%s %s leaked: %s", tt.method, tt.path, r.body)
		}
	}
	// A's rule is untouched, B's own rule too, and B never sees A's content.
	var v wafProjectView
	a.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != 1 || v.Settings.Rules[0].ID != ruleA.ID || !v.Settings.Rules[0].Enabled || v.Settings.AnomalyThreshold == 9 {
		t.Fatalf("A's settings changed: %+v", v.Settings)
	}
	r := b.must(200, "GET", bBase, nil, &v)
	if len(v.Settings.Rules) != 1 || v.Settings.Rules[0].ID != ruleB.ID || strings.Contains(string(r.body), "secret-a") {
		t.Fatalf("B's view: %s", r.body)
	}
	// Codes are per project: B's first rule is the first code, not A's next.
	if ruleB.Code != 970000 {
		t.Fatalf("B's code %d", ruleB.Code)
	}
}

func TestWAFRulesAuthorizationAndCSRF(t *testing.T) {
	h, w, base := wafRulesWorld(t)
	var rule core.WAFRule
	w.owner.must(201, "POST", base+"/rules", ruleBody("r", "/r"), &rule)
	o := "/orgs/" + w.orgA
	w.owner.must(200, "PATCH", o+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	viewer.must(200, "GET", base, nil, nil)
	viewer.must(200, "GET", base+"/presets", nil, nil)
	for _, tt := range []struct{ method, path string }{
		{"POST", base + "/rules"}, {"PATCH", base + "/rules/" + rule.ID}, {"DELETE", base + "/rules/" + rule.ID}, {"POST", base + "/presets/dotfile-probes/apply"},
	} {
		if r := viewer.do(tt.method, tt.path, ruleBody("x", "/x")); r.status != 403 {
			t.Errorf("viewer %s %s: %d", tt.method, tt.path, r.status)
		}
	}
	// A session write without the CSRF header is refused.
	w.owner.noCSRF = true
	for _, tt := range []struct{ method, path string }{
		{"POST", base + "/rules"}, {"PATCH", base + "/rules/" + rule.ID}, {"DELETE", base + "/rules/" + rule.ID}, {"POST", base + "/presets/dotfile-probes/apply"},
	} {
		if r := w.owner.do(tt.method, tt.path, ruleBody("x", "/x")); r.status != 403 {
			t.Errorf("no CSRF %s %s: %d", tt.method, tt.path, r.status)
		}
	}
	w.owner.noCSRF = false
	var v wafProjectView
	w.owner.must(200, "GET", base, nil, &v)
	if len(v.Settings.Rules) != 1 {
		t.Fatalf("rejected writes changed the rules: %d", len(v.Settings.Rules))
	}
}

func TestWAFRulesNeedThePlatformFeature(t *testing.T) {
	h, w, base := wafRulesWorld(t)
	h.s.d.WAF = nil
	for _, tt := range []struct{ method, path string }{
		{"GET", base + "/presets"}, {"POST", base + "/rules"}, {"POST", base + "/presets/dotfile-probes/apply"},
	} {
		if r := w.owner.do(tt.method, tt.path, ruleBody("x", "/x")); r.status != 503 {
			t.Errorf("%s %s: %d", tt.method, tt.path, r.status)
		}
	}
}

func TestWAFRuleAuditHasContentButNoValues(t *testing.T) {
	h, w, base := wafRulesWorld(t)
	c := w.owner
	var rule core.WAFRule
	body := ruleBody("Hide the vault", "/very-secret-vault")
	body["conditions"] = []map[string]any{
		{"field": "path", "op": "under", "values": []string{"/very-secret-vault"}},
		{"field": "client_ip", "op": "in", "values": []string{"198.51.100.77"}, "not": true}}
	c.must(201, "POST", base+"/rules", body, &rule)
	c.must(200, "PATCH", base+"/rules/"+rule.ID, map[string]any{"action": "log", "name": "renamed"}, nil)
	c.must(201, "POST", base+"/presets/ip-denylist/apply", map[string]any{"params": map[string][]string{"cidrs": {"203.0.113.250"}}}, nil)
	c.must(200, "PUT", base, map[string]any{"production": map[string]any{"enabled": true, "mode": "log", "paranoia": 2, "fail_mode": "inherit"}}, nil)
	c.must(204, "DELETE", base+"/rules/"+rule.ID, nil, nil)

	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	byAction := map[string]string{}
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "project.waf.") {
			byAction[e.Action] += e.Meta
			if strings.Contains(e.Meta, "very-secret-vault") || strings.Contains(e.Meta, "198.51.100.77") || strings.Contains(e.Meta, "203.0.113.250") {
				t.Errorf("%s audit carries a rule value: %s", e.Action, e.Meta)
			}
		}
	}
	for action, want := range map[string][]string{
		"project.waf.rule_add":     {`"code":970000`, "path:under:1", "client_ip:in:1:not", "Hide the vault", `"action":"block"`},
		"project.waf.rule_update":  {`"code":970000`, `"fields":["action","name"]`},
		"project.waf.preset_apply": {`"preset":"ip-denylist"`, `"version":1`, `"codes":[970001]`},
		"project.waf.rule_delete":  {`"code":970000`},
		"project.waf.update":       {`"mode":"log"`, `"paranoia":2`, `"changed":["production"]`},
	} {
		for _, s := range want {
			if !strings.Contains(byAction[action], s) {
				t.Errorf("%s audit lacks %s: %s", action, s, byAction[action])
			}
		}
	}
}

func TestWAFProjectViewHints(t *testing.T) {
	h, w, base := wafRulesWorld(t)
	var v wafProjectView
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if v.GeoAvailable || v.RulesWarning != "" || v.RuleUpdates == nil {
		t.Fatalf("%+v", v)
	}
	h.s.d.Geo = geoFake{ready: true}
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if !v.GeoAvailable {
		t.Fatal("geo_available false with a ready database")
	}
	h.s.d.Geo = geoFake{ready: false}
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if v.GeoAvailable {
		t.Fatal("geo_available true without a database")
	}
	// An ingress node whose agent is too old, and a project with an enabled rule: warned.
	h.s.d.WAF = wafFake{unsupported: []string{"nod_old"}}
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if v.RulesWarning != "" {
		t.Fatalf("warned without rules: %s", v.RulesWarning)
	}
	var rule core.WAFRule
	w.owner.must(201, "POST", base+"/rules", ruleBody("r", "/r"), &rule)
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if !strings.Contains(v.RulesWarning, "1 ingress node") {
		t.Fatalf("warning %q", v.RulesWarning)
	}
	w.owner.must(200, "PATCH", base+"/rules/"+rule.ID, map[string]any{"enabled": false}, nil)
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if v.RulesWarning != "" {
		t.Fatalf("warned for a disabled rule: %s", v.RulesWarning)
	}
}

// A node whose agent evaluates rules but cannot count requests is only a problem for rate rules:
// plain rules do not warn about it, rate rules do.
func TestRulesWarningForAgentsWithoutTheRateLimiter(t *testing.T) {
	h, w, base := wafRulesWorld(t)
	h.s.d.WAF = wafFake{noRate: []string{"nod_mid"}}
	var plain, rated core.WAFRule
	w.owner.must(201, "POST", base+"/rules", ruleBody("plain", "/p"), &plain)
	var v wafProjectView
	w.owner.must(200, "GET", base, nil, &v)
	if v.RulesWarning != "" {
		t.Fatalf("a plain rule warned about a node that only lacks the limiter: %s", v.RulesWarning)
	}
	body := ruleBody("rated", "/r")
	body["rate"] = map[string]int{"requests": 5, "window_seconds": 60}
	w.owner.must(201, "POST", base+"/rules", body, &rated)
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if !strings.Contains(v.RulesWarning, "rate limits") || !strings.Contains(v.RulesWarning, "1 ingress node") {
		t.Fatalf("warning %q", v.RulesWarning)
	}
	// A node that lacks both is counted once.
	h.s.d.WAF = wafFake{unsupported: []string{"nod_old"}, noRate: []string{"nod_old", "nod_mid"}}
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if !strings.Contains(v.RulesWarning, "2 ingress node") {
		t.Fatalf("warning %q", v.RulesWarning)
	}
	// Disabling the rate rule leaves only the plain one, and the nodes that lack rules entirely.
	w.owner.must(200, "PATCH", base+"/rules/"+rated.ID, map[string]any{"enabled": false}, nil)
	v = wafProjectView{}
	w.owner.must(200, "GET", base, nil, &v)
	if strings.Contains(v.RulesWarning, "rate limits") || !strings.Contains(v.RulesWarning, "1 ingress node") {
		t.Fatalf("warning %q", v.RulesWarning)
	}
}

func TestRuleUpdatesAreComputedNeverApplied(t *testing.T) {
	rules := []core.WAFRule{
		{ID: "a", Preset: &core.WAFRulePreset{ID: "wordpress-probes", Version: 1}},
		{ID: "b", Preset: &core.WAFRulePreset{ID: "wordpress-probes", Version: 2}},
		{ID: "c", Preset: &core.WAFRulePreset{ID: "retired", Version: 1}},
		{ID: "d"},
	}
	got := ruleUpdatesAgainst(rules, func(id string) (int, bool) { return 2, id != "retired" })
	if len(got) != 1 || got["a"] != 2 {
		t.Fatalf("%v", got)
	}
	if got := ruleUpdates(rules); len(got) != 0 {
		t.Fatalf("catalogue is at version 1: %v", got)
	}
	// Whether an update is available follows the catalogue, which is code, so no stored rule
	// changes when it does.
	if slices.ContainsFunc(core.WAFPresets(), func(p core.WAFPreset) bool { return p.Version != 1 }) {
		t.Log("catalogue has moved past version 1: extend this test")
	}
}
