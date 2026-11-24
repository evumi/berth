package core

import (
	"slices"
	"testing"
)

func TestWAFCatalogueIsValid(t *testing.T) {
	if err := ValidateWAFCatalogue(); err != nil {
		t.Fatal(err)
	}
	ps := WAFPresets()
	if len(ps) != 17 {
		t.Fatalf("the proposal lists 17 presets, catalogue has %d", len(ps))
	}
	seen := map[string]bool{}
	for _, p := range ps {
		if seen[p.ID] || p.Version < 1 || p.Category == "" || !slices.Contains([]string{"low", "medium", "high"}, p.Risk) || p.Params == nil {
			t.Errorf("preset %+v", p)
		}
		seen[p.ID] = true
		if p.Kind == "rules" && !slices.Contains([]string{"log", "block"}, p.Action) {
			t.Errorf("%s: default action %q", p.ID, p.Action)
		}
		if got, ok := WAFPresetByID(p.ID); !ok || got.ID != p.ID {
			t.Errorf("lookup of %s", p.ID)
		}
	}
	if _, ok := WAFPresetByID("nope"); ok {
		t.Fatal("unknown preset found")
	}
	// Recommended presets are exactly the ones the proposal pre-selects.
	var rec []string
	for _, p := range ps {
		if p.Recommended {
			rec = append(rec, p.ID)
		}
	}
	slices.Sort(rec)
	want := []string{"admin-tool-probes", "backup-archive-probes", "dotfile-probes", "login-rate-limit", "rest-api-compat", "wordpress-probes"}
	if !slices.Equal(rec, want) {
		t.Fatalf("recommended %v, want %v", rec, want)
	}
}

func TestEveryPresetBuildsValidRules(t *testing.T) {
	examples := map[string][]string{WAFParamPaths: {"/x"}, WAFParamCIDRs: {"192.0.2.0/24"}, WAFParamCountries: {"de"}}
	for _, p := range WAFPresets() {
		t.Run(p.ID, func(t *testing.T) {
			params := map[string][]string{}
			for _, d := range p.Params {
				if d.Required {
					params[d.Name] = examples[d.Kind]
				}
			}
			for _, action := range []string{"", "log", "block"} {
				rules, err := p.Build(params, action)
				if err != nil {
					t.Fatal(err)
				}
				if p.Kind == "setting" {
					if rules != nil {
						t.Fatalf("a setting preset built rules: %v", rules)
					}
					continue
				}
				if len(rules) == 0 {
					t.Fatal("no rules")
				}
				for _, r := range rules {
					if err := r.Validate(); err != nil {
						t.Fatalf("%+v: %v", r, err)
					}
					if r.Preset == nil || r.Preset.ID != p.ID || r.Preset.Version != p.Version || !r.Enabled || r.Scope != "all" || r.Code != 0 || r.ID != "" {
						t.Fatalf("copied rule fields: %+v", r)
					}
					wantAction := p.Action
					if action != "" {
						wantAction = action
					}
					if r.Action != wantAction {
						t.Fatalf("action %q, want %q", r.Action, wantAction)
					}
					// No preset may carry a regular expression or SecLang: only the four field kinds.
					for _, c := range r.Conditions {
						if _, ok := wafFieldOps[c.Field]; !ok {
							t.Fatalf("field %q", c.Field)
						}
					}
				}
			}
		})
	}
}

func TestPresetParameters(t *testing.T) {
	allow, _ := WAFPresetByID("admin-allowlist")
	deny, _ := WAFPresetByID("ip-denylist")
	cb, _ := WAFPresetByID("country-block")
	tests := []struct {
		name   string
		preset WAFPreset
		params map[string][]string
		action string
		ok     bool
	}{
		{"required parameter missing", allow, nil, "", false},
		{"required parameter empty strings", allow, map[string][]string{"allowed": {" ", ""}}, "", false},
		{"allowlist with defaults for paths", allow, map[string][]string{"allowed": {"203.0.113.7"}}, "", true},
		{"bad cidr", deny, map[string][]string{"cidrs": {"10.0.0.0/33"}}, "", false},
		{"bad path value", allow, map[string][]string{"allowed": {"10.0.0.0/8"}, "paths": {"admin"}}, "", false},
		{"unknown parameter", deny, map[string][]string{"cidrs": {"10.0.0.0/8"}, "extra": {"x"}}, "", false},
		{"bad action", deny, map[string][]string{"cidrs": {"10.0.0.0/8"}}, "allow", false},
		{"countries are upper-cased", cb, map[string][]string{"countries": {"de", "jp"}}, "", true},
		{"country garbage", cb, map[string][]string{"countries": {"Germany"}}, "", false},
		{"too many values", deny, map[string][]string{"cidrs": slices.Repeat([]string{"10.0.0.0/8"}, WAFMaxConditionVals+1)}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rules, err := tt.preset.Build(tt.params, tt.action)
			if (err == nil) != tt.ok {
				t.Fatalf("err %v, want ok=%v", err, tt.ok)
			}
			if err == nil && tt.name == "countries are upper-cased" && !slices.Equal(rules[0].Conditions[0].Values, []string{"DE", "JP"}) {
				t.Fatalf("%v", rules[0].Conditions[0].Values)
			}
		})
	}
	// Duplicates collapse.
	rules, err := deny.Build(map[string][]string{"cidrs": {"10.0.0.0/8", "10.0.0.0/8"}}, "")
	if err != nil || len(rules[0].Conditions[0].Values) != 1 {
		t.Fatalf("%v %v", rules, err)
	}
}

// setWAFRateLimitSupported flips the feature flag for one test and puts it back.
func setWAFRateLimitSupported(t *testing.T, on bool) {
	t.Helper()
	old := WAFRateLimitSupported
	WAFRateLimitSupported = on
	t.Cleanup(func() { WAFRateLimitSupported = old })
}

func TestPresetAvailability(t *testing.T) {
	for _, id := range []string{"login-rate-limit", "signup-rate-limit", "api-rate-limit"} {
		p, _ := WAFPresetByID(id)
		if p.Unavailable() != "" {
			t.Errorf("%s is unavailable although the edge has the rate limiter: %s", id, p.Unavailable())
		}
	}
	// A build without the limiter must refuse them.
	setWAFRateLimitSupported(t, false)
	for _, id := range []string{"login-rate-limit", "signup-rate-limit", "api-rate-limit"} {
		p, _ := WAFPresetByID(id)
		if p.Unavailable() == "" {
			t.Errorf("%s is available without the rate limiter", id)
		}
	}
	if p, _ := WAFPresetByID("rest-api-compat"); p.Unavailable() != "" {
		t.Error("rest-api-compat is unavailable although the engine supports api_compat")
	}
	compat := WAFAPICompatSupported
	WAFAPICompatSupported = false
	if p, _ := WAFPresetByID("rest-api-compat"); p.Unavailable() == "" {
		t.Error("rest-api-compat is available without engine support")
	}
	WAFAPICompatSupported = compat
	// Geo is data on the nodes, not a build feature: never unavailable here.
	if p, _ := WAFPresetByID("country-block"); p.Unavailable() != "" || !slices.Contains(p.Requires, WAFNeedsGeo) {
		t.Errorf("country-block %+v", p)
	}
	for _, v := range WAFPresetViews() {
		if v.Available != (v.Unavailable == "") || v.Rules == nil {
			t.Errorf("view %s: %+v", v.ID, v)
		}
		// Presets with a required parameter that has no default show no rules; the rest show theirs.
		hasReq := slices.ContainsFunc(v.Params, func(d WAFPresetParam) bool { return d.Required && len(d.Default) == 0 })
		if v.Kind == "rules" && hasReq == (len(v.Rules) > 0) {
			t.Errorf("%s: required=%v rules=%d", v.ID, hasReq, len(v.Rules))
		}
	}
	setWAFRateLimitSupported(t, true)
	if p, _ := WAFPresetByID("login-rate-limit"); p.Unavailable() != "" {
		t.Fatal("still unavailable once the limiter exists")
	}
}

func TestBackupArchivePresetSize(t *testing.T) {
	p, _ := WAFPresetByID("backup-archive-probes")
	rules, err := p.Build(nil, "")
	if err != nil || len(rules[0].Conditions[0].Values) != 84 {
		t.Fatalf("%d values, %v", len(rules[0].Conditions[0].Values), err)
	}
}
