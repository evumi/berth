package core

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Custom WAF rules are data: structured conditions over literal values, judged by the edge in Go
// (docs/WAF.md "Custom rules"). There is no regular expression and no SecLang anywhere in a
// rule, so a rule can neither cost unbounded time nor splice caller text into a rule language.

const (
	// WAFRuleCodeMin..WAFRuleCodeMax is the range of codes custom rules report in events. It
	// lies inside the event API's rule_id range and outside every CRS and Berth-internal ID.
	WAFRuleCodeMin = 970000
	WAFRuleCodeMax = 979999

	WAFMaxRules          = 50
	WAFMaxConditions     = 10
	WAFMaxConditionVals  = 100
	WAFMaxValueBytes     = 128
	WAFMaxRuleNameBytes  = 100
	WAFMaxRulesJSONBytes = 40 << 10
	WAFMaxRateRequests   = 10000
	WAFMaxRateWindow     = 3600
)

// Features a node or this build may not have yet. A rule or preset that needs one is refused
// when it is saved, never accepted and then ignored at the edge.
//
// They are variables only so tests can switch a feature on; nothing changes them at runtime.
var (
	// WAFRateLimitSupported: the edge counts requests per client for rules with Rate set.
	// Agents tell the panel whether they do (Hello.waf_rate_limit); an older one never gets
	// those rules.
	WAFRateLimitSupported = true
	// WAFAPICompatSupported: the WAF engine honours WAFSettings.APICompat.
	WAFAPICompatSupported = true
)

// Condition fields and operators.
const (
	WAFFieldPath      = "path"
	WAFFieldMethod    = "method"
	WAFFieldUserAgent = "user_agent"
	WAFFieldClientIP  = "client_ip"
	WAFFieldCountry   = "country"

	WAFOpEquals   = "equals"
	WAFOpUnder    = "under"
	WAFOpPrefix   = "prefix"
	WAFOpSuffix   = "suffix"
	WAFOpContains = "contains"
	WAFOpIn       = "in"
	WAFOpEmpty    = "empty"
)

var wafFieldOps = map[string][]string{
	WAFFieldPath:      {WAFOpEquals, WAFOpUnder, WAFOpPrefix, WAFOpSuffix, WAFOpContains},
	WAFFieldMethod:    {WAFOpIn},
	WAFFieldUserAgent: {WAFOpContains, WAFOpEmpty},
	WAFFieldClientIP:  {WAFOpIn},
	WAFFieldCountry:   {WAFOpIn},
}

// WAFMethods are the request methods a method condition may name.
var WAFMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE", "CONNECT"}

var wafCountry = regexp.MustCompile(`^[A-Z]{2}$`)

// WAFRule is one custom rule. The edge evaluates enabled rules in list order; every condition
// must hold (a condition's values are alternatives). Code is what events report.
type WAFRule struct {
	ID      string `json:"id,omitempty"`
	Code    int    `json:"code"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// Action is "log" or "block". A block rule only blocks in an environment in block mode.
	Action     string         `json:"action"`
	Scope      string         `json:"scope"` // all | production | previews
	Conditions []WAFCondition `json:"conditions"`
	// Rate limits instead of matching outright: only requests matching the conditions are
	// counted and the rule hits once the count passes Requests within the window. Needs
	// WAFRateLimitSupported.
	Rate   *WAFRate       `json:"rate,omitempty"`
	Preset *WAFRulePreset `json:"preset,omitempty"`
}

type WAFCondition struct {
	Field  string   `json:"field"`
	Op     string   `json:"op"`
	Values []string `json:"values,omitempty"`
	// Not negates the condition. client_ip and country stay false when the value is unknown
	// (unparsable address, no country database), with or without Not: unknown is never blocked.
	Not bool `json:"not,omitempty"`
}

type WAFRate struct {
	Requests      int `json:"requests"`
	WindowSeconds int `json:"window_seconds"`
}

// WAFRulePreset records where a rule was copied from. It is informational: the rule is the
// user's own once created, and a newer catalogue version only shows an "update available" hint.
type WAFRulePreset struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

func wafRuleInvalid(detail string) error { return wafInvalid("rule " + detail) }

// ValidateWAFRules checks a project's rules: the limits, code range, uniqueness and that every
// code is below next (the next code to assign), so a code is never reused.
func ValidateWAFRules(rules []WAFRule, next int) error {
	return validateWAFRules(rules, next, false)
}

func validateWAFRules(rules []WAFRule, next int, profile bool) error {
	if len(rules) > WAFMaxRules {
		return wafRuleInvalid("count")
	}
	if !profile && (next < WAFRuleCodeMin || next > WAFRuleCodeMax+1) {
		return wafRuleInvalid("next code")
	}
	seenCode := map[int]bool{}
	seenID := map[string]bool{}
	for _, r := range rules {
		if r.Code < WAFRuleCodeMin || r.Code > WAFRuleCodeMax || !profile && r.Code >= next || seenCode[r.Code] {
			return wafRuleInvalid("code")
		}
		seenCode[r.Code] = true
		if r.ID != "" {
			if len(r.ID) > 64 || seenID[r.ID] {
				return wafRuleInvalid("id")
			}
			seenID[r.ID] = true
		}
		if err := r.validate(profile); err != nil {
			return err
		}
	}
	if b, err := json.Marshal(rules); err != nil || len(b) > WAFMaxRulesJSONBytes {
		return wafRuleInvalid("size")
	}
	return nil
}

// Validate checks one rule's content (not its code).
func (r WAFRule) Validate() error { return r.validate(false) }

func (r WAFRule) validate(profile bool) error {
	// A profile carries no names (the edge reports codes only).
	if !profile && (strings.TrimSpace(r.Name) == "" || len(r.Name) > WAFMaxRuleNameBytes || hasControl(r.Name)) {
		return wafRuleInvalid("name")
	}
	if r.Action != "log" && r.Action != "block" {
		return wafRuleInvalid("action")
	}
	if r.Scope != "all" && r.Scope != "production" && r.Scope != "previews" {
		return wafRuleInvalid("scope")
	}
	if len(r.Conditions) == 0 || len(r.Conditions) > WAFMaxConditions {
		return wafRuleInvalid("conditions")
	}
	for _, c := range r.Conditions {
		if err := c.Validate(); err != nil {
			return err
		}
	}
	if r.Rate != nil && (r.Rate.Requests < 1 || r.Rate.Requests > WAFMaxRateRequests || r.Rate.WindowSeconds < 1 || r.Rate.WindowSeconds > WAFMaxRateWindow) {
		return wafRuleInvalid("rate")
	}
	if p := r.Preset; p != nil && (p.ID == "" || len(p.ID) > 64 || p.Version < 1) {
		return wafRuleInvalid("preset")
	}
	return nil
}

func hasControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// Validate checks a condition's field, operator and literal values.
func (c WAFCondition) Validate() error {
	if !slices.Contains(wafFieldOps[c.Field], c.Op) {
		return wafRuleInvalid("condition operator")
	}
	if c.Op == WAFOpEmpty {
		if len(c.Values) != 0 {
			return wafRuleInvalid("condition values")
		}
		return nil
	}
	if len(c.Values) == 0 || len(c.Values) > WAFMaxConditionVals {
		return wafRuleInvalid("condition values")
	}
	for _, v := range c.Values {
		if v == "" || len(v) > WAFMaxValueBytes || hasControl(v) {
			return wafRuleInvalid("condition value")
		}
		switch c.Field {
		case WAFFieldPath:
			// Literal, matched against the normalised (lower-case) path, so it must start
			// at the root. Values are lower-cased when the edge compiles them.
			if v[0] != '/' {
				return wafRuleInvalid("path value")
			}
		case WAFFieldMethod:
			if !slices.Contains(WAFMethods, v) {
				return wafRuleInvalid("method")
			}
		case WAFFieldClientIP:
			if _, err := ParseWAFIPValue(v); err != nil {
				return wafRuleInvalid("client_ip value")
			}
		case WAFFieldCountry:
			if !wafCountry.MatchString(v) {
				return wafRuleInvalid("country")
			}
		}
	}
	return nil
}

// ParseWAFIPValue parses an address or a prefix (an address alone is a single-host prefix).
// IPv4-mapped IPv6 is unmapped so one form matches.
func ParseWAFIPValue(v string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(v); err == nil {
		return netip.PrefixFrom(p.Addr().Unmap(), unmappedBits(p)).Masked(), nil
	}
	a, err := netip.ParseAddr(v)
	if err != nil || a.Zone() != "" {
		return netip.Prefix{}, wafRuleInvalid("address")
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

func unmappedBits(p netip.Prefix) int {
	if p.Addr().Is4In6() {
		return max(p.Bits()-96, 0)
	}
	return p.Bits()
}

// Supported reports why a rule cannot be saved with this build, or nil.
func (r WAFRule) Supported() error {
	if r.Rate != nil && !WAFRateLimitSupported {
		return wafRuleInvalid("rate limiting is not available yet")
	}
	return nil
}
