package core

import (
	"fmt"
	"slices"
	"strings"
)

// The preset catalogue is code, not data in the database: versioned, language-neutral (titles
// and descriptions are keyed by preset ID in the web client) and identical in every
// organization. Applying a preset copies it into ordinary, editable rules that remember the
// preset ID and version; nothing follows a later catalogue version automatically, because WAF
// rules block traffic and an upgrade must not change what a project blocks.

// Capabilities a preset may need beyond rules themselves.
const (
	WAFNeedsRateLimit = "rate_limit" // WAFRateLimitSupported
	WAFNeedsGeo       = "geo"        // a country database on the ingress nodes (data, not a build feature)
	WAFNeedsAPICompat = "api_compat" // WAFAPICompatSupported
)

// Preset parameter kinds.
const (
	WAFParamPaths     = "paths"     // literal path values starting with "/"
	WAFParamCIDRs     = "cidrs"     // IPs or CIDRs
	WAFParamCountries = "countries" // ISO 3166-1 alpha-2
)

const wafMaxParamValues = WAFMaxConditionVals

type WAFPresetParam struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required"`
	Default  []string `json:"default,omitempty"`
}

type WAFPreset struct {
	ID       string `json:"id"`
	Version  int    `json:"version"`
	Category string `json:"category"` // compat | probes | bots | rate | access | geo
	// Kind is "rules" (applying creates rules) or "setting" (applying sets a project setting).
	Kind string `json:"kind"`
	// Action is the rule action applying it starts with; empty for a setting.
	Action string `json:"action,omitempty"`
	// Recommended: preselected by the "add recommended rules" shortcut. Nothing is ever
	// applied automatically.
	Recommended bool   `json:"recommended"`
	Risk        string `json:"risk"` // low | medium | high: chance of blocking legitimate traffic
	// Requires lists capabilities beyond rules (WAFNeeds*).
	Requires []string         `json:"requires,omitempty"`
	Params   []WAFPresetParam `json:"params"`

	build func(params map[string][]string) []WAFRule
}

// Available reports why the preset cannot be applied by this build, or "". Geo is data on the
// nodes, not a build feature, so it never makes a preset unavailable (the API reports it as
// geo_available instead).
func (p WAFPreset) Unavailable() string {
	if slices.Contains(p.Requires, WAFNeedsRateLimit) && !WAFRateLimitSupported {
		return "rate limiting is not available yet"
	}
	if slices.Contains(p.Requires, WAFNeedsAPICompat) && !WAFAPICompatSupported {
		return "the API compatibility setting is not available yet"
	}
	return ""
}

// WAFPresetByID returns a catalogue entry.
func WAFPresetByID(id string) (WAFPreset, bool) {
	for _, p := range wafCatalogue {
		if p.ID == id {
			return p, true
		}
	}
	return WAFPreset{}, false
}

// WAFPresets returns the catalogue in display order. The result is a copy.
func WAFPresets() []WAFPreset { return slices.Clone(wafCatalogue) }

// Build generates the preset's rules for the given parameters (nil: defaults), with the
// action override applied ("" keeps the preset's). The rules carry no ID or code: the panel
// assigns both when it stores them. Parameters are validated; a "setting" preset builds none.
func (p WAFPreset) Build(params map[string][]string, action string) ([]WAFRule, error) {
	if p.build == nil {
		return nil, nil
	}
	if action != "" && action != "log" && action != "block" {
		return nil, wafInvalid("preset action")
	}
	clean := map[string][]string{}
	for k := range params {
		if !slices.ContainsFunc(p.Params, func(d WAFPresetParam) bool { return d.Name == k }) {
			return nil, wafInvalid("preset parameter " + k)
		}
	}
	for _, d := range p.Params {
		vs, given := params[d.Name]
		if !given || len(vs) == 0 {
			vs = d.Default
		}
		vs, err := cleanPresetParam(d, vs)
		if err != nil {
			return nil, err
		}
		if d.Required && len(vs) == 0 {
			return nil, wafInvalid("preset parameter " + d.Name + " is required")
		}
		clean[d.Name] = vs
	}
	rules := p.build(clean)
	for i := range rules {
		rules[i].Enabled = true
		rules[i].Scope = "all"
		rules[i].Preset = &WAFRulePreset{ID: p.ID, Version: p.Version}
		if rules[i].Action == "" || action != "" {
			rules[i].Action = cmpOr(action, p.Action)
		}
		if err := rules[i].Validate(); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func cleanPresetParam(d WAFPresetParam, vs []string) ([]string, error) {
	if len(vs) > wafMaxParamValues {
		return nil, wafInvalid("preset parameter " + d.Name)
	}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		c := WAFCondition{Op: WAFOpIn, Values: []string{v}}
		switch d.Kind {
		case WAFParamPaths:
			c.Field, c.Op = WAFFieldPath, WAFOpUnder
		case WAFParamCIDRs:
			c.Field = WAFFieldClientIP
		case WAFParamCountries:
			c.Field = WAFFieldCountry
			c.Values[0] = strings.ToUpper(v)
			v = c.Values[0]
		}
		if err := c.Validate(); err != nil {
			return nil, wafInvalid("preset parameter " + d.Name)
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}

// WAFPresetView is a catalogue entry as the API lists it: with the rules it generates for its
// default parameters (none when a required parameter has no default).
type WAFPresetView struct {
	WAFPreset
	Available   bool      `json:"available"`
	Unavailable string    `json:"unavailable_reason,omitempty"`
	Rules       []WAFRule `json:"rules"`
}

// WAFPresetViews is the whole catalogue for GET .../waf/presets.
func WAFPresetViews() []WAFPresetView {
	out := make([]WAFPresetView, 0, len(wafCatalogue))
	for _, p := range wafCatalogue {
		v := WAFPresetView{WAFPreset: p, Rules: []WAFRule{}}
		v.Unavailable = p.Unavailable()
		v.Available = v.Unavailable == ""
		if rs, err := p.Build(nil, ""); err == nil && rs != nil {
			v.Rules = rs
		}
		out = append(out, v)
	}
	return out
}

func pathCond(op string, not bool, values ...string) WAFCondition {
	return WAFCondition{Field: WAFFieldPath, Op: op, Values: values, Not: not}
}

func methodCond(values ...string) WAFCondition {
	return WAFCondition{Field: WAFFieldMethod, Op: WAFOpIn, Values: values}
}

func uaContains(values ...string) WAFCondition {
	return WAFCondition{Field: WAFFieldUserAgent, Op: WAFOpContains, Values: values}
}

var (
	loginPaths  = []string{"/login", "/signin", "/sign-in", "/session", "/auth/login", "/api/login", "/api/auth/login", "/users/sign_in"}
	signupPaths = []string{"/signup", "/sign-up", "/register", "/api/register", "/api/auth/register", "/forgot-password", "/password/forgot", "/password/reset", "/api/auth/forgot-password", "/users/password"}
)

// backupArchives is {names} x {extensions}: archives scanners guess. CRS only covers
// extensions such as .bak and .sql.
func backupArchives() []string {
	names := []string{"backup", "backups", "site", "www", "wwwroot", "website", "dump", "database", "db", "public_html", "html", "web", "app", "source"}
	exts := []string{".zip", ".tar", ".tar.gz", ".tgz", ".rar", ".7z"}
	out := make([]string, 0, len(names)*len(exts))
	for _, n := range names {
		for _, e := range exts {
			out = append(out, "/"+n+e)
		}
	}
	return out
}

var wafCatalogue = []WAFPreset{
	{
		ID: "rest-api-compat", Version: 1, Category: "compat", Kind: "setting", Recommended: true, Risk: "low",
		Requires: []string{WAFNeedsAPICompat},
		Params:   []WAFPresetParam{},
	},
	{
		ID: "dotfile-probes", Version: 1, Category: "probes", Kind: "rules", Action: "block", Recommended: true, Risk: "low",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Dotfile probes", Conditions: []WAFCondition{
				pathCond(WAFOpContains, false, "/."), pathCond(WAFOpUnder, true, "/.well-known")}}}
		},
	},
	{
		ID: "wordpress-probes", Version: 1, Category: "probes", Kind: "rules", Action: "block", Recommended: true, Risk: "low",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "WordPress probes", Conditions: []WAFCondition{
				pathCond(WAFOpUnder, false, "/wp-admin", "/wp-login.php", "/wp-content", "/wp-includes", "/xmlrpc.php")}}}
		},
	},
	{
		ID: "admin-tool-probes", Version: 1, Category: "probes", Kind: "rules", Action: "block", Recommended: true, Risk: "low",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Admin tool probes", Conditions: []WAFCondition{
				pathCond(WAFOpUnder, false, "/phpmyadmin", "/pma", "/myadmin", "/mysqladmin", "/dbadmin", "/adminer", "/adminer.php", "/manager/html", "/jmx-console", "/web-console", "/solr")}}}
		},
	},
	{
		ID: "backup-archive-probes", Version: 1, Category: "probes", Kind: "rules", Action: "block", Recommended: true, Risk: "low",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Backup archive probes", Conditions: []WAFCondition{
				pathCond(WAFOpEquals, false, backupArchives()...)}}}
		},
	},
	{
		ID: "framework-debug", Version: 1, Category: "probes", Kind: "rules", Action: "block", Risk: "medium",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Framework debug endpoints", Conditions: []WAFCondition{
				pathCond(WAFOpUnder, false, "/actuator", "/server-status", "/server-info", "/cgi-bin", "/debug/pprof", "/_profiler", "/telescope", "/_debugbar", "/elmah.axd", "/trace.axd"),
				pathCond(WAFOpUnder, true, "/actuator/health")}}}
		},
	},
	{
		ID: "script-clients", Version: 1, Category: "bots", Kind: "rules", Action: "log", Risk: "high",
		Params: []WAFPresetParam{{Name: "paths", Kind: WAFParamPaths}},
		build: func(p map[string][]string) []WAFRule {
			cs := []WAFCondition{uaContains("python-requests", "python-urllib", "go-http-client", "okhttp", "libwww-perl", "scrapy", "aiohttp", "httpx", "node-fetch", "axios", "curl/", "wget/", "java/", "php/")}
			if len(p["paths"]) > 0 {
				cs = append(cs, pathCond(WAFOpUnder, false, p["paths"]...))
			}
			return []WAFRule{{Name: "Script clients", Conditions: cs}}
		},
	},
	{
		ID: "ai-crawlers", Version: 1, Category: "bots", Kind: "rules", Action: "block", Risk: "medium",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "AI crawlers", Conditions: []WAFCondition{
				uaContains("gptbot", "claudebot", "claude-web", "anthropic-ai", "ccbot", "bytespider", "perplexitybot", "amazonbot", "meta-externalagent", "diffbot", "petalbot", "imagesiftbot", "omgilibot", "youbot", "cohere-ai")}}}
		},
	},
	{
		ID: "empty-user-agent", Version: 1, Category: "bots", Kind: "rules", Action: "log", Risk: "medium",
		Params: []WAFPresetParam{},
		build: func(map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Empty user agent", Conditions: []WAFCondition{{Field: WAFFieldUserAgent, Op: WAFOpEmpty}}}}
		},
	},
	{
		ID: "login-rate-limit", Version: 1, Category: "rate", Kind: "rules", Action: "block", Recommended: true, Risk: "medium",
		Requires: []string{WAFNeedsRateLimit},
		Params:   []WAFPresetParam{{Name: "paths", Kind: WAFParamPaths, Default: loginPaths}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Login rate limit", Conditions: []WAFCondition{
				pathCond(WAFOpEquals, false, p["paths"]...), methodCond("POST")}, Rate: &WAFRate{Requests: 10, WindowSeconds: 60}}}
		},
	},
	{
		ID: "signup-rate-limit", Version: 1, Category: "rate", Kind: "rules", Action: "block", Risk: "medium",
		Requires: []string{WAFNeedsRateLimit},
		Params:   []WAFPresetParam{{Name: "paths", Kind: WAFParamPaths, Default: signupPaths}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Signup and reset rate limit", Conditions: []WAFCondition{
				pathCond(WAFOpEquals, false, p["paths"]...), methodCond("POST")}, Rate: &WAFRate{Requests: 5, WindowSeconds: 60}}}
		},
	},
	{
		ID: "api-rate-limit", Version: 1, Category: "rate", Kind: "rules", Action: "log", Risk: "medium",
		Requires: []string{WAFNeedsRateLimit},
		Params:   []WAFPresetParam{{Name: "paths", Kind: WAFParamPaths, Default: []string{"/api"}}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "API flood guard", Conditions: []WAFCondition{
				pathCond(WAFOpUnder, false, p["paths"]...)}, Rate: &WAFRate{Requests: 600, WindowSeconds: 60}}}
		},
	},
	{
		ID: "admin-allowlist", Version: 1, Category: "access", Kind: "rules", Action: "block", Risk: "medium",
		Params: []WAFPresetParam{
			{Name: "paths", Kind: WAFParamPaths, Default: []string{"/admin"}},
			{Name: "allowed", Kind: WAFParamCIDRs, Required: true}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Admin allowlist", Conditions: []WAFCondition{
				pathCond(WAFOpUnder, false, p["paths"]...),
				{Field: WAFFieldClientIP, Op: WAFOpIn, Values: p["allowed"], Not: true}}}}
		},
	},
	{
		ID: "ip-denylist", Version: 1, Category: "access", Kind: "rules", Action: "block", Risk: "low",
		Params: []WAFPresetParam{{Name: "cidrs", Kind: WAFParamCIDRs, Required: true}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "IP denylist", Conditions: []WAFCondition{
				{Field: WAFFieldClientIP, Op: WAFOpIn, Values: p["cidrs"]}}}}
		},
	},
	{
		ID: "country-block", Version: 1, Category: "geo", Kind: "rules", Action: "block", Risk: "medium",
		Requires: []string{WAFNeedsGeo},
		Params:   []WAFPresetParam{{Name: "countries", Kind: WAFParamCountries, Required: true}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Blocked countries", Conditions: []WAFCondition{
				{Field: WAFFieldCountry, Op: WAFOpIn, Values: p["countries"]}}}}
		},
	},
	{
		ID: "country-allow", Version: 1, Category: "geo", Kind: "rules", Action: "block", Risk: "medium",
		Requires: []string{WAFNeedsGeo},
		Params:   []WAFPresetParam{{Name: "countries", Kind: WAFParamCountries, Required: true}},
		build: func(p map[string][]string) []WAFRule {
			// Unknown countries are never blocked (WAFCondition.Not).
			return []WAFRule{{Name: "Allowed countries only", Conditions: []WAFCondition{
				{Field: WAFFieldCountry, Op: WAFOpIn, Values: p["countries"], Not: true}}}}
		},
	},
	{
		ID: "readonly-paths", Version: 1, Category: "access", Kind: "rules", Action: "block", Risk: "low",
		Params: []WAFPresetParam{{Name: "paths", Kind: WAFParamPaths, Default: []string{"/static", "/assets", "/public"}}},
		build: func(p map[string][]string) []WAFRule {
			return []WAFRule{{Name: "Read-only paths", Conditions: []WAFCondition{
				pathCond(WAFOpUnder, false, p["paths"]...), methodCond("POST", "PUT", "PATCH", "DELETE")}}}
		},
	},
}

// ValidateWAFCatalogue checks the catalogue itself (unique IDs, valid default rules). The
// catalogue is code, so a test runs it; nothing calls it at runtime.
func ValidateWAFCatalogue() error {
	seen := map[string]bool{}
	for _, p := range wafCatalogue {
		if p.ID == "" || p.Version < 1 || seen[p.ID] {
			return fmt.Errorf("preset %q: bad id or version", p.ID)
		}
		seen[p.ID] = true
		if p.Kind == "rules" && p.build == nil || p.Kind == "setting" && p.build != nil {
			return fmt.Errorf("preset %q: kind and builder disagree", p.ID)
		}
		if p.Kind == "rules" {
			// Defaults, or one example value per required parameter.
			params := map[string][]string{}
			for _, d := range p.Params {
				if d.Required && len(d.Default) == 0 {
					params[d.Name] = []string{map[string]string{WAFParamPaths: "/x", WAFParamCIDRs: "192.0.2.0/24", WAFParamCountries: "DE"}[d.Kind]}
				}
			}
			if _, err := p.Build(params, ""); err != nil {
				return fmt.Errorf("preset %q: %w", p.ID, err)
			}
		}
	}
	return nil
}
