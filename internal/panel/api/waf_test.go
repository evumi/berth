package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/waf"
)

// fakeWAFManager is the minimum WAFManager implementation needed to make wafAvailable succeed.
type fakeWAFManager struct{}

func (fakeWAFManager) View(context.Context) (*waf.View, error) {
	return &waf.View{Settings: core.DefaultWAFPlatform(), Nodes: []waf.NodeStatus{}}, nil
}
func (fakeWAFManager) Settings(context.Context) (core.WAFPlatform, error) {
	return core.DefaultWAFPlatform(), nil
}
func (fakeWAFManager) Put(context.Context, core.WAFPlatform) error { return nil }
func (fakeWAFManager) Kick()                                       {}
func (fakeWAFManager) Reinstall()                                  {}
func (fakeWAFManager) RulesUnsupported(context.Context) ([]string, error) {
	return nil, nil
}
func (fakeWAFManager) RateUnsupported(context.Context) ([]string, error) { return nil, nil }

// getWAFEvents and getWAFStats did not call wafAvailable like every other WAF endpoint, so
// hitting them with the platform WAF feature unavailable (d.WAF == nil) skipped the
// "WAF is not available" 503 every other WAF endpoint gives and fell straight through to a
// plain store query.
func TestWAFEventsAndStatsRequireWAFAvailable(t *testing.T) {
	h, w, _ := p2Harness(t)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"

	// d.WAF is nil by default (p2Harness does not wire one): both endpoints must answer the
	// same "WAF is not available" the rest of the WAF API gives, not an empty 200.
	if r := w.owner.do("GET", base+"/events", nil); r.status != 503 {
		t.Fatalf("events with WAF unavailable: %d %s", r.status, r.body)
	}
	if r := w.owner.do("GET", base+"/stats", nil); r.status != 503 {
		t.Fatalf("stats with WAF unavailable: %d %s", r.status, r.body)
	}

	// Once WAF is available, a nonexistent project must still 404 (cross-tenant safety, kept
	// from the store-level check both endpoints already had).
	h.s.d.WAF = fakeWAFManager{}
	otherBase := "/orgs/" + w.orgA + "/projects/proj_does_not_exist/waf"
	if r := w.owner.do("GET", otherBase+"/events", nil); r.status != 404 {
		t.Fatalf("events for a nonexistent project: %d %s", r.status, r.body)
	}
	if r := w.owner.do("GET", otherBase+"/stats", nil); r.status != 404 {
		t.Fatalf("stats for a nonexistent project: %d %s", r.status, r.body)
	}

	// A real project, with WAF available, must still answer normally (no regression).
	var events struct {
		Items []core.WAFEvent `json:"items"`
		Next  string          `json:"next"`
	}
	w.owner.must(200, "GET", base+"/events", nil, &events)
	if events.Items == nil {
		t.Fatal("events should be an empty array, not null")
	}
	var stats core.WAFStats
	w.owner.must(200, "GET", base+"/stats", nil, &stats)
}

// enabledWAFManager is a platform with the WAF on, so a project can enable an environment.
type enabledWAFManager struct{ fakeWAFManager }

func (enabledWAFManager) Settings(context.Context) (core.WAFPlatform, error) {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	return p, nil
}

// api_compat is a project setting: off until a member turns it on, saved by PUT, merged like the
// other settings (a PUT without it keeps it) and carried into the effective profile.
func TestProjectWAFAPICompat(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = enabledWAFManager{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	type view struct {
		Settings  core.WAFSettings `json:"settings"`
		Effective struct {
			Production *core.WAFProfile `json:"production"`
		} `json:"effective"`
	}
	var v view
	put := func(body any) {
		v = view{} // omitted fields (api_compat is omitted when false) must not keep the last value
		w.owner.must(200, "PUT", base, body, &v)
	}
	w.owner.must(200, "GET", base, nil, &v)
	if v.Settings.APICompat {
		t.Fatal("api_compat must be off for a project that never set it")
	}
	put(map[string]any{"production": map[string]any{"enabled": true, "mode": "log", "paranoia": 1, "fail_mode": "inherit"}})
	if v.Settings.APICompat || v.Effective.Production == nil || v.Effective.Production.APICompat {
		t.Fatalf("enabling the WAF must not turn api_compat on: %+v", v)
	}
	put(map[string]any{"api_compat": true})
	if !v.Settings.APICompat || !v.Effective.Production.APICompat {
		t.Fatalf("api_compat not saved or not effective: %+v", v)
	}
	// An unrelated update keeps it (PUT merges into the saved settings).
	put(map[string]any{"anomaly_threshold": 7})
	if !v.Settings.APICompat || v.Settings.AnomalyThreshold != 7 {
		t.Fatalf("api_compat lost by an unrelated update: %+v", v.Settings)
	}
	put(map[string]any{"api_compat": false})
	if v.Settings.APICompat || v.Effective.Production.APICompat {
		t.Fatalf("api_compat not cleared: %+v", v)
	}
	if r := w.owner.do("PUT", base, map[string]any{"api_compat": "yes"}); r.status != 400 && r.status != 422 {
		t.Fatalf("non-boolean api_compat: %d %s", r.status, r.body)
	}
}

// rulesOnlyWAFManager reports one ingress node that enforces custom rules but has no engine.
type rulesOnlyWAFManager struct{ fakeWAFManager }

func (rulesOnlyWAFManager) View(context.Context) (*waf.View, error) {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	return &waf.View{Settings: p, Nodes: []waf.NodeStatus{
		{Node: "edge-1", WAFPluginStatus: core.WAFPluginStatus{State: waf.StateRulesOnly, Error: "No WAF plugin is bundled with this panel and no signed release exists for version v0.2.1-rc.9 (a development or candidate build?); custom rules still apply, the CRS engine does not run", Blocked: 13}},
	}}, nil
}

// The platform WAF page tells a node without an engine from a node whose engine failed: the
// state is "rules_only" and no inspections or failures are made up for it.
func TestPlatformWAFReportsRulesOnlyNodes(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = rulesOnlyWAFManager{}
	var v struct {
		Nodes []struct {
			Node        string `json:"node"`
			State       string `json:"state"`
			Error       string `json:"error"`
			Blocked     int    `json:"blocked"`
			Inspections int    `json:"inspections"`
			Failures    int    `json:"failures"`
		} `json:"nodes"`
	}
	w.owner.must(200, "GET", "/platform/waf", nil, &v)
	if len(v.Nodes) != 1 || v.Nodes[0].State != "rules_only" || v.Nodes[0].Blocked != 13 || v.Nodes[0].Inspections != 0 || v.Nodes[0].Failures != 0 || v.Nodes[0].Error == "" {
		t.Fatalf("%+v", v.Nodes)
	}
}

// Settings whose profile would be past the agent's decode limit are refused up front (the
// agent would serve the host without WAF), with a message the UI can show.
func TestProjectWAFRefusesOversizedProfile(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = enabledWAFManager{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	xs := make([]core.WAFExclusion, 200)
	for i := range xs {
		xs[i] = core.WAFExclusion{RuleID: 942100, PathPrefix: "/" + strings.Repeat("a", 250), Target: "ARGS:" + strings.Repeat("b", 120)}
	}
	r := w.owner.do("PUT", base, map[string]any{"exclusions": xs})
	if r.status != 422 || !strings.Contains(string(r.body), "KiB") {
		t.Fatalf("oversized profile: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", base, map[string]any{"exclusions": xs[:20]}, nil)
}
