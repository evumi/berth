package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func effective(t *testing.T, s WAFSettings) *WAFProfile {
	t.Helper()
	p := DefaultWAFPlatform()
	p.Enabled = true
	s.Production.Enabled = true
	out := EffectiveWAF(p, s, EnvProduction, nil)
	if out == nil {
		t.Fatal("no effective profile")
	}
	return out
}

func TestWAFAPICompat(t *testing.T) {
	// Off for a new project, and for a stored one that predates the field.
	if DefaultWAFSettings().APICompat {
		t.Fatal("api_compat must default to off")
	}
	old := DefaultWAFSettings()
	if err := json.Unmarshal([]byte(`{"anomaly_threshold":5,"body_limit_kb":128}`), &old); err != nil || old.APICompat {
		t.Fatalf("settings stored without api_compat: %v %v", old.APICompat, err)
	}

	s := DefaultWAFSettings()
	off := effective(t, s)
	s.APICompat = true
	on := effective(t, s)
	if off.APICompat || !on.APICompat {
		t.Fatalf("effective api_compat off=%v on=%v", off.APICompat, on.APICompat)
	}
	if off.ID == on.ID || on.Validate() != nil {
		t.Fatalf("api_compat must change the profile id and stay valid")
	}
	// The wire JSON of a profile without it is what it was before the field existed, so its
	// id (a hash of that JSON) is unchanged across the upgrade and nothing recompiles.
	b, _ := json.Marshal(off)
	if strings.Contains(string(b), "api_compat") {
		t.Fatalf("off profile carries api_compat: %s", b)
	}
	if b, _ = json.Marshal(on); !strings.Contains(string(b), `"api_compat":true`) {
		t.Fatalf("on profile lacks api_compat: %s", b)
	}
}

func longExclusions(n int) []WAFExclusion {
	xs := make([]WAFExclusion, n)
	for i := range xs {
		xs[i] = WAFExclusion{RuleID: 942100, PathPrefix: "/" + strings.Repeat("a", 250), Target: "ARGS:" + strings.Repeat("b", 120)}
	}
	return xs
}

// Settings that pass Validate can still marshal into a profile the agent refuses to decode
// (the host would then run without WAF): CheckProfileSize catches that, for both kinds.
func TestWAFSettingsProfileSize(t *testing.T) {
	s := DefaultWAFSettings()
	if err := s.CheckProfileSize(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	s.Exclusions = longExclusions(200)
	if err := s.Validate(); err != nil {
		t.Fatalf("test settings must pass Validate: %v", err)
	}
	if err := s.CheckProfileSize(); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized settings accepted: %v", err)
	}
	// Rules count too: 100 exclusions plus the rules the 40 KiB cap allows.
	s = DefaultWAFSettings()
	s.Exclusions = longExclusions(100)
	for i := range 50 {
		s.Rules = append(s.Rules, WAFRule{Code: WAFRuleCodeMin + i, Name: "r", Enabled: true, Action: "block", Scope: "all",
			Conditions: []WAFCondition{{Field: WAFFieldPath, Op: WAFOpContains, Values: []string{"/" + strings.Repeat("x", 100)}}, {Field: WAFFieldUserAgent, Op: WAFOpContains, Values: []string{strings.Repeat("y", 100)}}}})
	}
	s.NextRuleCode = WAFRuleCodeMin + 50
	if err := s.Validate(); err != nil {
		t.Fatalf("test settings must pass Validate: %v", err)
	}
	if err := s.CheckProfileSize(); err == nil {
		t.Fatal("exclusions plus rules past the limit accepted")
	}
	s.Rules = s.Rules[:5]
	if err := s.CheckProfileSize(); err != nil {
		t.Fatalf("fits once rules are removed: %v", err)
	}
}

// A repository file's exclusions never push the effective profile past the agent's limit.
func TestEffectiveWAFTrimsRepoExclusions(t *testing.T) {
	p := DefaultWAFPlatform()
	p.Enabled = true
	s := DefaultWAFSettings()
	s.Production.Enabled, s.AllowRepoConfig = true, true
	s.Exclusions = longExclusions(60)
	out := EffectiveWAF(p, s, EnvProduction, &WAFRepo{Exclusions: longExclusions(140)})
	b, _ := json.Marshal(out)
	if len(b) > WAFMaxProfileBytes {
		t.Fatalf("profile is %d bytes", len(b))
	}
	if len(out.Exclusions) <= 60 || len(out.Exclusions) >= 200 {
		t.Fatalf("exclusions = %d: repo ones should be kept up to the size limit only", len(out.Exclusions))
	}
}
