package core

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func okRule() WAFRule {
	return WAFRule{Code: 970000, Name: "r", Enabled: true, Action: "block", Scope: "all",
		Conditions: []WAFCondition{{Field: "path", Op: "under", Values: []string{"/admin"}}}}
}

func TestWAFRuleValidation(t *testing.T) {
	long := strings.Repeat("a", WAFMaxValueBytes+1)
	many := make([]string, WAFMaxConditionVals+1)
	for i := range many {
		many[i] = "/p"
	}
	tests := []struct {
		name string
		edit func(*WAFRule)
		ok   bool
	}{
		{"valid", func(*WAFRule) {}, true},
		{"empty name", func(r *WAFRule) { r.Name = " " }, false},
		{"long name", func(r *WAFRule) { r.Name = strings.Repeat("n", WAFMaxRuleNameBytes+1) }, false},
		{"name control char", func(r *WAFRule) { r.Name = "a\nb" }, false},
		{"bad action", func(r *WAFRule) { r.Action = "allow" }, false},
		{"bad scope", func(r *WAFRule) { r.Scope = "staging" }, false},
		{"scope previews", func(r *WAFRule) { r.Scope = "previews" }, true},
		{"no conditions", func(r *WAFRule) { r.Conditions = nil }, false},
		{"too many conditions", func(r *WAFRule) {
			r.Conditions = slices.Repeat([]WAFCondition{{Field: "method", Op: "in", Values: []string{"GET"}}}, WAFMaxConditions+1)
		}, false},
		{"unknown field", func(r *WAFRule) { r.Conditions[0].Field = "header" }, false},
		{"operator not valid for field", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "method", Op: "contains", Values: []string{"GET"}}
		}, false},
		{"path without slash", func(r *WAFRule) { r.Conditions[0].Values = []string{"admin"} }, false},
		{"path value too long", func(r *WAFRule) { r.Conditions[0].Values = []string{"/" + long} }, false},
		{"too many values", func(r *WAFRule) { r.Conditions[0].Values = many }, false},
		{"empty value", func(r *WAFRule) { r.Conditions[0].Values = []string{""} }, false},
		{"no values", func(r *WAFRule) { r.Conditions[0].Values = nil }, false},
		{"value with NUL", func(r *WAFRule) { r.Conditions[0].Values = []string{"/a\x00b"} }, false},
		{"method ok", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "method", Op: "in", Values: []string{"PUT", "DELETE"}}
		}, true},
		{"method lower case", func(r *WAFRule) { r.Conditions[0] = WAFCondition{Field: "method", Op: "in", Values: []string{"put"}} }, false},
		{"method unknown", func(r *WAFRule) { r.Conditions[0] = WAFCondition{Field: "method", Op: "in", Values: []string{"BREW"}} }, false},
		{"ua contains", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "user_agent", Op: "contains", Values: []string{"bot"}}
		}, true},
		{"ua empty", func(r *WAFRule) { r.Conditions[0] = WAFCondition{Field: "user_agent", Op: "empty"} }, true},
		{"ua empty with values", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "user_agent", Op: "empty", Values: []string{"x"}}
		}, false},
		{"ip cidr", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "client_ip", Op: "in", Values: []string{"10.0.0.0/8", "2001:db8::/32", "192.0.2.1"}}
		}, true},
		{"ip garbage", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "client_ip", Op: "in", Values: []string{"not-an-ip"}}
		}, false},
		{"ip zone", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "client_ip", Op: "in", Values: []string{"fe80::1%eth0"}}
		}, false},
		{"country ok", func(r *WAFRule) {
			r.Conditions[0] = WAFCondition{Field: "country", Op: "in", Values: []string{"DE", "JP"}}
		}, true},
		{"country lower", func(r *WAFRule) { r.Conditions[0] = WAFCondition{Field: "country", Op: "in", Values: []string{"de"}} }, false},
		{"country three letters", func(r *WAFRule) { r.Conditions[0] = WAFCondition{Field: "country", Op: "in", Values: []string{"DEU"}} }, false},
		{"rate ok", func(r *WAFRule) { r.Rate = &WAFRate{Requests: 10, WindowSeconds: 60} }, true},
		{"rate zero", func(r *WAFRule) { r.Rate = &WAFRate{Requests: 0, WindowSeconds: 60} }, false},
		{"rate too many", func(r *WAFRule) { r.Rate = &WAFRate{Requests: WAFMaxRateRequests + 1, WindowSeconds: 60} }, false},
		{"rate window too long", func(r *WAFRule) { r.Rate = &WAFRate{Requests: 5, WindowSeconds: WAFMaxRateWindow + 1} }, false},
		{"preset ref", func(r *WAFRule) { r.Preset = &WAFRulePreset{ID: "x", Version: 1} }, true},
		{"preset ref version 0", func(r *WAFRule) { r.Preset = &WAFRulePreset{ID: "x"} }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := okRule()
			r.Conditions = slices.Clone(r.Conditions)
			tt.edit(&r)
			err := r.Validate()
			if (err == nil) != tt.ok {
				t.Fatalf("Validate = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestWAFRulesCodesAndLimits(t *testing.T) {
	mk := func(codes ...int) []WAFRule {
		var rs []WAFRule
		for _, c := range codes {
			r := okRule()
			r.Code = c
			rs = append(rs, r)
		}
		return rs
	}
	tests := []struct {
		name  string
		rules []WAFRule
		next  int
		ok    bool
	}{
		{"none", nil, 970000, true},
		{"one below next", mk(970000), 970001, true},
		{"code equals next", mk(970001), 970001, false},
		{"code above next", mk(970005), 970001, false},
		{"code below range", mk(969999), 980000, false},
		{"code above range", mk(980000), 980000, false},
		{"last code", mk(979999), 980000, true},
		{"duplicate code", mk(970000, 970000), 970002, false},
		{"next below range", nil, 969999, false},
		{"next beyond range+1", nil, 980001, false},
		{"gaps are fine (deleted rules)", mk(970000, 970007), 970050, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateWAFRules(tt.rules, tt.next); (err == nil) != tt.ok {
				t.Fatalf("got %v, want ok=%v", err, tt.ok)
			}
		})
	}
	t.Run("count limit", func(t *testing.T) {
		var codes []int
		for i := 0; i <= WAFMaxRules; i++ {
			codes = append(codes, 970000+i)
		}
		if err := ValidateWAFRules(mk(codes[:WAFMaxRules]...), 970100); err != nil {
			t.Fatalf("exactly the limit: %v", err)
		}
		if err := ValidateWAFRules(mk(codes...), 970100); err == nil {
			t.Fatal("over the limit accepted")
		}
	})
	t.Run("duplicate id", func(t *testing.T) {
		rs := mk(970000, 970001)
		rs[0].ID, rs[1].ID = "wfr_a", "wfr_a"
		if err := ValidateWAFRules(rs, 970002); err == nil {
			t.Fatal("duplicate id accepted")
		}
	})
	t.Run("total size", func(t *testing.T) {
		// 50 rules of 100 values of 128 bytes is far above 40 KiB.
		var rs []WAFRule
		big := make([]string, WAFMaxConditionVals)
		for i := range big {
			big[i] = "/" + strings.Repeat("x", WAFMaxValueBytes-1)
		}
		for i := 0; i < WAFMaxRules; i++ {
			r := okRule()
			r.Code = 970000 + i
			r.Conditions = []WAFCondition{{Field: "path", Op: "under", Values: big}}
			rs = append(rs, r)
		}
		if err := ValidateWAFRules(rs, 970100); err == nil {
			t.Fatal("oversized rules accepted")
		}
	})
}

func TestSupportedRefusesRateWithoutTheLimiter(t *testing.T) {
	r := okRule()
	r.Rate = &WAFRate{Requests: 5, WindowSeconds: 60}
	if err := r.Supported(); err != nil {
		t.Fatalf("a rate rule is refused although the edge counts: %v", err)
	}
	setWAFRateLimitSupported(t, false)
	if r.Supported() == nil {
		t.Fatal("a rate rule is supported without the limiter")
	}
}

func TestWAFSettingsRulesDefaultsAndOldJSON(t *testing.T) {
	if s := DefaultWAFSettings(); s.Rules == nil || s.NextRuleCode != WAFRuleCodeMin || s.APICompat || s.Validate() != nil {
		t.Fatalf("defaults %+v", s)
	}
	// Settings stored before custom rules existed: defaults first, stored JSON over them.
	old := `{"production":{"enabled":true,"mode":"block","paranoia":2,"fail_mode":"inherit","response_headers":false},"previews":{"enabled":false,"mode":"log","paranoia":1,"fail_mode":"inherit","response_headers":false},"anomaly_threshold":5,"body_limit_kb":128,"allow_repo_config":false,"exclusions":[]}`
	s := DefaultWAFSettings()
	if err := json.Unmarshal([]byte(old), &s); err != nil {
		t.Fatal(err)
	}
	if s.Validate() != nil || len(s.Rules) != 0 || s.NextRuleCode != WAFRuleCodeMin || s.APICompat || !s.Production.Enabled {
		t.Fatalf("old JSON decoded to %+v", s)
	}
}

func rulesSettings() WAFSettings {
	s := DefaultWAFSettings()
	s.Production.Enabled, s.Previews.Enabled = true, true
	mk := func(code int, scope string, enabled bool) WAFRule {
		r := okRule()
		r.Code, r.Scope, r.Enabled, r.ID, r.Name = code, scope, enabled, "wfr_"+scope, "name-"+scope
		r.Preset = &WAFRulePreset{ID: "wordpress-probes", Version: 1}
		return r
	}
	s.Rules = []WAFRule{mk(970000, "all", true), mk(970001, "production", true), mk(970002, "previews", true), mk(970003, "all", false)}
	s.NextRuleCode = 970004
	return s
}

func TestEffectiveWAFRules(t *testing.T) {
	p := DefaultWAFPlatform()
	p.Enabled = true
	s := rulesSettings()
	codes := func(pr *WAFProfile) []int {
		var out []int
		for _, r := range pr.Rules {
			out = append(out, r.Code)
		}
		return out
	}
	prod, prev := EffectiveWAF(p, s, EnvProduction, nil), EffectiveWAF(p, s, EnvPreview, nil)
	if !reflect.DeepEqual(codes(prod), []int{970000, 970001}) || !reflect.DeepEqual(codes(prev), []int{970000, 970002}) {
		t.Fatalf("scope filter: production %v, previews %v", codes(prod), codes(prev))
	}
	for _, r := range prod.Rules {
		if r.Name != "" || r.ID != "" || r.Preset != nil {
			t.Fatalf("names and origins must not reach the edge: %+v", r)
		}
	}
	if err := prod.Validate(); err != nil {
		t.Fatalf("a profile with rules must validate at the edge: %v", err)
	}

	// Rules are not part of the profile ID: editing them must not recompile CRS.
	bare := s
	bare.Rules = nil
	if EffectiveWAF(p, bare, EnvProduction, nil).ID != prod.ID {
		t.Fatal("rules changed the profile ID")
	}
	edited := s
	edited.Rules = slices.Clone(s.Rules)
	edited.Rules[0].Conditions = []WAFCondition{{Field: "path", Op: "equals", Values: []string{"/other"}}}
	edited.Rules[0].Action = "log"
	if EffectiveWAF(p, edited, EnvProduction, nil).ID != prod.ID {
		t.Fatal("editing a rule changed the profile ID")
	}
	// Fields that do change what CRS compiles still do.
	para := bare
	para.Production.Paranoia = 2
	if EffectiveWAF(p, para, EnvProduction, nil).ID == prod.ID {
		t.Fatal("paranoia must change the ID")
	}
	// APICompat is compiled into CRS, so it is in the ID; and absent it the ID is the one
	// profiles had before the field existed (omitempty).
	compat := bare
	compat.APICompat = true
	if EffectiveWAF(p, compat, EnvProduction, nil).ID == prod.ID {
		t.Fatal("api_compat must change the ID")
	}

	// No rules: the field is absent from the JSON, so older agents see the same document.
	b, _ := json.Marshal(EffectiveWAF(p, bare, EnvProduction, nil))
	if strings.Contains(string(b), `"rules"`) || strings.Contains(string(b), "api_compat") {
		t.Fatalf("profile JSON without rules grew fields: %s", b)
	}
}

func TestWAFProfileValidateRules(t *testing.T) {
	p := DefaultWAFPlatform()
	p.Enabled = true
	prof := EffectiveWAF(p, rulesSettings(), EnvProduction, nil)
	bad := *prof
	bad.Rules = slices.Clone(prof.Rules)
	bad.Rules[0].Conditions = []WAFCondition{{Field: "path", Op: "equals", Values: []string{"no-slash"}}}
	if bad.Validate() == nil {
		t.Fatal("an invalid rule in a profile was accepted")
	}
	bad.Rules = slices.Repeat(prof.Rules, WAFMaxRules)
	if bad.Validate() == nil {
		t.Fatal("too many rules in a profile were accepted")
	}
}
