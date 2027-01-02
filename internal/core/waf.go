package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// WAF configuration is data, never caller-supplied SecLang or executable code.
type WAFPlatform struct {
	Enabled          bool        `json:"enabled"`
	MaxParanoia      int         `json:"max_paranoia"`
	AllowBlockMode   bool        `json:"allow_block_mode"`
	FailMode         string      `json:"fail_mode"`
	InspectTimeoutMS int         `json:"inspect_timeout_ms"`
	BodyLimitKB      int         `json:"body_limit_kb"`
	CPU              int         `json:"cpu_limit"`
	MemoryMB         int         `json:"memory_limit_mb"`
	RetentionDays    int         `json:"event_retention_days"`
	ClientIP         WAFClientIP `json:"client_ip"`
}
type WAFClientIP struct {
	// "cloudflare" supports direct traffic too; keep the wire value for older agents.
	Mode         string   `json:"mode"`
	Header       string   `json:"header"`
	TrustedCIDRs []string `json:"trusted_cidrs"`
}
type WAFEnvironment struct {
	ResponseHeaders bool           `json:"response_headers"`
	Enabled         bool           `json:"enabled"`
	Mode            string         `json:"mode"`
	Paranoia        int            `json:"paranoia"`
	FailMode        string         `json:"fail_mode"`
	AttackMode      *WAFAttackMode `json:"attack_mode,omitempty"`
	// Detection is the attack detection policy; nil means DefaultWAFDetection (observe).
	Detection *WAFDetectionPolicy `json:"detection,omitempty"`
	// SSRF is what the rules for URLs that point into a network do: off, log or block (only in
	// block mode). Empty means log, so an upgrade refuses nothing it did not refuse before.
	SSRF string `json:"ssrf,omitempty"`
}
type WAFSettings struct {
	Production       WAFEnvironment `json:"production"`
	Previews         WAFEnvironment `json:"previews"`
	AnomalyThreshold int            `json:"anomaly_threshold"`
	BodyLimitKB      int            `json:"body_limit_kb"`
	AllowRepoConfig  bool           `json:"allow_repo_config"`
	Exclusions       []WAFExclusion `json:"exclusions"`
	// Rules are the project's custom rules (wafrules.go); NextRuleCode is the next code to
	// hand out. It only grows, so deleting a rule never lets an old event's code point at a
	// different rule. Both are set by the panel, never taken from a client as given.
	Rules        []WAFRule `json:"rules"`
	NextRuleCode int       `json:"next_rule_code"`
	// APICompat widens the two CRS allow-lists that break REST APIs in block mode: request
	// methods (PUT/PATCH/DELETE, rule 911100) and body content types (text/plain, octet-stream,
	// ..., rule 920420); preset rest-api-compat. Off by default: a stored project must keep
	// behaving as it did.
	APICompat bool `json:"api_compat"`
	// APIRoutes do the same for single routes (waf_api_routes.go).
	APIRoutes []WAFAPIRoute `json:"api_routes,omitempty"`
}
type WAFExclusion struct {
	ID         string `json:"id,omitempty"`
	RuleID     int    `json:"rule_id"`
	PathPrefix string `json:"path_prefix,omitempty"`
	// PathMatch is how PathPrefix is compared: WAFPathExact, WAFPathSegment, or "" for a literal
	// prefix, which is what exclusions stored before it mean (/api also covers /api2).
	PathMatch string `json:"path_match,omitempty"`
	Target    string `json:"target,omitempty"`
	Note      string `json:"note,omitempty"`
}
type WAFRepo struct {
	Mode       string         `json:"mode,omitempty"`
	Paranoia   int            `json:"paranoia,omitempty"`
	Exclusions []WAFExclusion `json:"exclusions,omitempty"`
}
type WAFProfile struct {
	ResponseHeaders  bool           `json:"response_headers"`
	ID               string         `json:"id"`
	Paranoia         int            `json:"paranoia"`
	Block            bool           `json:"block"`
	FailClosed       bool           `json:"fail_closed"`
	AnomalyThreshold int            `json:"anomaly_threshold"`
	BodyLimitKB      int            `json:"body_limit_kb"`
	TimeoutMS        int            `json:"timeout_ms"`
	Exclusions       []WAFExclusion `json:"exclusions"`
	ClientIP         WAFClientIP    `json:"client_ip"`
	// APICompat changes how CRS is compiled, so it is part of the profile ID; omitempty keeps
	// the ID of every profile without it unchanged, so upgrading recompiles nothing.
	APICompat bool `json:"api_compat,omitempty"`
	// APIRoutes of this environment kind and service; part of the ID for the same reason.
	APIRoutes []WAFAPIRoute `json:"api_routes,omitempty"`
	// SSRF: see WAFEnvironment; omitted for the default, for the same reason.
	SSRF string `json:"ssrf,omitempty"`
	// Rules are the enabled custom rules of this environment kind, judged by the edge. They are
	// left out of the profile ID and are not sent to the engine: editing a rule must not
	// recompile CRS. Names and preset origins are dropped; events report codes only.
	Rules []WAFRule `json:"rules,omitempty"`
}
type WAFMatch struct {
	RuleID int `json:"rule_id"`
	// Only the fixed rule ID is exported. CRS messages and matched variable names can expand request values.
}
type WAFEvent struct {
	ID            string     `json:"id"`
	At            time.Time  `json:"at"`
	RequestID     string     `json:"request_id"`
	NodeID        string     `json:"node_id"`
	OrgID         string     `json:"org_id"`
	ProjectID     string     `json:"project_id"`
	EnvironmentID string     `json:"environment_id"`
	ServiceID     string     `json:"service_id"`
	Host          string     `json:"host"`
	Method        string     `json:"method"`
	ClientIP      string     `json:"client_ip"`
	Action        string     `json:"action"`
	Matches       []WAFMatch `json:"matches"`
	// Count is how many requests the event stands for: the node merges a burst of the same
	// rules, client, host and action into one event (docs/WAF.md "Events"). At, RequestID and
	// Method are the first request's. Zero (older agents, a single request) means one.
	Count int `json:"count,omitempty"`
	// Kind is WAFEventKind of Matches, filled in when events are read.
	Kind string `json:"kind,omitempty"`
	// Source is where ClientIP comes from (waf_source.go) and PeerIP the address that connected
	// to the node. Empty from older agents.
	Source string `json:"source,omitempty"`
	PeerIP string `json:"peer_ip,omitempty"`
	// Route is the path with everything that may be an ID or a secret taken out, and ContentType
	// the request's media type without parameters. "*" stands for several in a merged event.
	Route       string `json:"route,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	// RequestID goes to the application as X-Berth-Request-Id. ClientRequestID and TraceID are
	// what the request itself carried (X-Request-Id, traceparent): the sender's word.
	ClientRequestID string `json:"client_request_id,omitempty"`
	TraceID         string `json:"trace_id,omitempty"`
}
type WAFEventFilter struct {
	ProjectID     string
	EnvironmentID string
	ServiceID     string
	Action        string
	RequestID     string
	Before        string
	RuleID        int
	Limit         int
}

// WAFStateRulesOnly is WAFPluginStatus.State of a node that enforces custom rules but has no
// CRS engine installed (the panel had no plugin to give it). Not a failure.
const WAFStateRulesOnly = "rules_only"

type WAFPluginStatus struct {
	State       string `json:"state"`
	Version     string `json:"version"`
	Error       string `json:"error,omitempty"`
	RSSBytes    uint64 `json:"rss_bytes"`
	Blocked     uint64 `json:"blocked"`
	Logged      uint64 `json:"logged"`
	Inspections uint64 `json:"inspections"`
	// Timeouts are inspections whose budget ended, Canceled those whose client left first; agents
	// before Canceled counted both as timeouts.
	Timeouts uint64  `json:"timeouts"`
	Canceled *uint64 `json:"canceled,omitempty"`
	Failures uint64  `json:"failures"`
	Dropped  uint64  `json:"dropped"`
	Isolated bool    `json:"isolated"`
	// Blocked24h is the number of blocks in the last 24 hours (a rolling window the agent
	// keeps, docs/EDGE-OVERVIEW.md) and Profiles the number of profiles the node holds. Both
	// nil: an older agent that reports neither.
	Blocked24h *uint64 `json:"blocked_24h,omitempty"`
	Profiles   *int    `json:"profiles,omitempty"`
	// DroppedProfiles lists profile ids beyond this node's 32-active-profile capacity: their
	// hosts stay routed under their declared failure policy but are not inspected on this node.
	// Populated by the edge, not the plugin process, so it is set at the call site, not here.
	DroppedProfiles []string `json:"dropped_profiles,omitempty"`
	// RejectedProfiles lists the most recent /configure's per-profile failures (invalid
	// configuration, not a process crash): their hosts use their failure policy, but the
	// process itself was never restarted over this, since restarting would not fix bad data.
	RejectedProfiles []WAFConfigureFailure `json:"rejected_profiles,omitempty"`
	// Engine is the process's own account, and Health the last hour by service, from the edge.
	Engine *WAFEngineStats `json:"engine,omitempty"`
	Health []WAFHealthRow  `json:"health,omitempty"`
}

// WAFConfigureFailure is one profile rejected by /configure. It never causes the plugin
// process to be restarted: the process is fine, the profile's compiled configuration was not.
type WAFConfigureFailure struct {
	ProfileID string `json:"profile_id"`
	Reason    string `json:"reason"`
}

func DefaultWAFPlatform() WAFPlatform {
	return WAFPlatform{MaxParanoia: 2, AllowBlockMode: true, FailMode: "open", InspectTimeoutMS: 50, BodyLimitKB: 128, CPU: 1, MemoryMB: 256, RetentionDays: 7, ClientIP: WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{}}}
}
func DefaultWAFSettings() WAFSettings {
	e := WAFEnvironment{Mode: "log", Paranoia: 1, FailMode: "inherit"}
	return WAFSettings{Production: e, Previews: e, AnomalyThreshold: 5, BodyLimitKB: 128, Exclusions: []WAFExclusion{}, Rules: []WAFRule{}, NextRuleCode: WAFRuleCodeMin}
}
func wafInvalid(field string) error { return fmt.Errorf("invalid WAF %s: %w", field, ErrInvalid) }
func (p WAFPlatform) Validate() error {
	if p.MaxParanoia < 1 || p.MaxParanoia > 4 || p.InspectTimeoutMS < 10 || p.InspectTimeoutMS > 500 || p.BodyLimitKB < 0 || p.BodyLimitKB > 1024 || p.CPU < 1 || p.CPU > 64 || p.MemoryMB < 64 || p.MemoryMB > 4096 || p.RetentionDays < 1 || p.RetentionDays > 90 {
		return wafInvalid("limits")
	}
	if p.FailMode != "open" && p.FailMode != "closed" {
		return wafInvalid("fail_mode")
	}
	return p.ClientIP.Validate()
}
func (c WAFClientIP) Validate() error {
	if c.Mode != "direct" && c.Mode != "cloudflare" && c.Mode != "custom" {
		return wafInvalid("client_ip.mode")
	}
	if len(c.TrustedCIDRs) > 100 {
		return wafInvalid("trusted_cidrs")
	}
	if c.Mode == "custom" {
		if c.Header != "X-Real-IP" && c.Header != "X-Forwarded-For" && c.Header != "True-Client-IP" && c.Header != "Fastly-Client-IP" {
			return wafInvalid("client_ip.header")
		}
		if len(c.TrustedCIDRs) == 0 {
			return wafInvalid("trusted_cidrs")
		}
	}
	for _, s := range c.TrustedCIDRs {
		p, e := netip.ParsePrefix(s)
		if e != nil || p.Bits() == 0 || p.Addr().Is4In6() {
			return wafInvalid("trusted_cidrs")
		}
	}
	return nil
}

var wafTarget = regexp.MustCompile(`^(ARGS|REQUEST_COOKIES|REQUEST_HEADERS):[A-Za-z0-9_.\-\[\]]{1,128}$`)

func ValidateWAFExclusions(xs []WAFExclusion) error {
	if len(xs) > 200 {
		return wafInvalid("exclusions")
	}
	for _, x := range xs {
		if x.RuleID < 900000 || x.RuleID > 999999 || len(x.Note) > 256 || len(x.PathPrefix) > 256 || strings.ContainsAny(x.PathPrefix, "\r\n\x00\\") || x.PathPrefix != "" && !strings.HasPrefix(x.PathPrefix, "/") {
			return wafInvalid("exclusion")
		}
		switch x.PathMatch {
		case "":
		case WAFPathExact, WAFPathSegment:
			if p, ok := NormalizeWAFPath(x.PathPrefix); !ok || p != x.PathPrefix {
				return wafInvalid("exclusion path")
			}
		default:
			return wafInvalid("exclusion path_match")
		}
		if x.Target != "" && !wafTarget.MatchString(x.Target) && x.Target != "ARGS_NAMES" && x.Target != "REQUEST_BODY" && x.Target != "REQUEST_FILENAME" {
			return wafInvalid("exclusion target")
		}
	}
	return nil
}
func (s WAFSettings) Validate() error {
	for _, e := range []WAFEnvironment{s.Production, s.Previews} {
		if e.Mode != "log" && e.Mode != "block" || e.Paranoia < 1 || e.Paranoia > 4 || e.FailMode != "inherit" && e.FailMode != "open" && e.FailMode != "closed" {
			return wafInvalid("environment")
		}
		if !validSSRFMode(e.SSRF) {
			return wafInvalid("ssrf")
		}
		if e.AttackMode != nil {
			if _, err := NormalizeAttackMode(e.AttackMode); err != nil {
				return err
			}
		}
		if e.Detection != nil {
			if err := e.Detection.Normalized().Validate(); err != nil {
				return err
			}
		}
	}
	if s.AnomalyThreshold < 1 || s.AnomalyThreshold > 100 || s.BodyLimitKB < 0 || s.BodyLimitKB > 1024 {
		return wafInvalid("limits")
	}
	if err := ValidateWAFExclusions(s.Exclusions); err != nil {
		return err
	}
	if err := ValidateWAFAPIRoutes(s.APIRoutes); err != nil {
		return err
	}
	return ValidateWAFRules(s.Rules, s.NextRuleCode)
}
func (r WAFRepo) Validate() error {
	if r.Mode != "" && r.Mode != "log" && r.Mode != "block" || r.Paranoia < 0 || r.Paranoia > 4 {
		return wafInvalid("repository configuration")
	}
	return ValidateWAFExclusions(r.Exclusions)
}

// EffectiveWAF is the profile of an environment kind without what is set for single services.
func EffectiveWAF(p WAFPlatform, s WAFSettings, kind EnvKind, repo *WAFRepo) *WAFProfile {
	return EffectiveServiceWAF(p, s, kind, "", repo)
}

// EffectiveServiceWAF is the profile of a service's hosts. Services differ in it only when an API
// route names one of them: every profile of a node is a rule set in the engine's memory.
func EffectiveServiceWAF(p WAFPlatform, s WAFSettings, kind EnvKind, service string, repo *WAFRepo) *WAFProfile {
	e := s.Previews
	if kind == EnvProduction {
		e = s.Production
	}
	if !p.Enabled || !e.Enabled {
		return nil
	}
	xs := append([]WAFExclusion{}, s.Exclusions...)
	for i := range xs {
		xs[i].ID = ""
		xs[i].Note = ""
	}
	rules := profileRules(s.Rules, kind)
	routes := profileAPIRoutes(s.APIRoutes, kind, service)
	if s.AllowRepoConfig && repo != nil {
		e.Paranoia = max(e.Paranoia, repo.Paranoia)
		if repo.Mode == "block" {
			e.Mode = "block"
		}
		// Keep project exclusions first and bound the effective compiler input: by count, and
		// by the size an agent accepts (WAFMaxProfileBytes), so a repository file can never
		// push a profile past what the edge decodes.
		room := WAFMaxProfileBytes - wafProfileSize(&WAFProfile{Exclusions: xs, ClientIP: wafWorstClientIP, Rules: rules, APIRoutes: routes})
		for _, x := range repo.Exclusions[:min(len(repo.Exclusions), max(200-len(xs), 0))] {
			x.ID, x.Note = "", ""
			b, _ := json.Marshal(x)
			if room -= len(b) + 1; room < 0 {
				break
			}
			xs = append(xs, x)
		}
	}
	fail := e.FailMode
	if fail == "inherit" {
		fail = p.FailMode
	}
	out := &WAFProfile{ResponseHeaders: e.ResponseHeaders, Paranoia: min(e.Paranoia, p.MaxParanoia), Block: e.Mode == "block" && p.AllowBlockMode, FailClosed: fail == "closed", AnomalyThreshold: s.AnomalyThreshold, BodyLimitKB: min(s.BodyLimitKB, p.BodyLimitKB), TimeoutMS: p.InspectTimeoutMS, Exclusions: xs, ClientIP: p.ClientIP, APICompat: s.APICompat, APIRoutes: routes}
	if e.SSRF != WAFSSRFLog {
		out.SSRF = e.SSRF // the default stays out of the ID
	}
	b, _ := json.Marshal(out)
	h := sha256.Sum256(b)
	out.ID = hex.EncodeToString(h[:])
	// Hashed first: rules never change the ID (see WAFProfile.Rules).
	out.Rules = rules
	return out
}

// WAFMaxProfileBytes is the largest marshalled profile an agent decodes (a host's
// waf_profile_json). The panel refuses settings whose profile would pass it, and trims
// repository exclusions to fit: a profile the agent rejects leaves its host without a WAF.
const WAFMaxProfileBytes = 64 << 10

// wafWorstClientIP is the largest client_ip block a platform can hold (100 CIDRs, IPv6 hosts),
// used so a settings check does not depend on the platform's current value.
var wafWorstClientIP = func() WAFClientIP {
	c := WAFClientIP{Mode: "custom", Header: "Fastly-Client-IP"}
	for range 100 {
		c.TrustedCIDRs = append(c.TrustedCIDRs, "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff/128")
	}
	return c
}()

// wafProfileSize is the marshalled size of a profile with its ID filled in.
func wafProfileSize(p *WAFProfile) int {
	c := *p
	c.ID = strings.Repeat("0", 64)
	b, _ := json.Marshal(c)
	return len(b)
}

// CheckProfileSize refuses settings whose effective profile, for production or previews, would
// exceed WAFMaxProfileBytes. It checks both kinds whether or not they are enabled yet, and
// against the largest platform client_ip block, so enabling an environment or editing the
// platform later cannot be what pushes a stored project over.
func (s WAFSettings) CheckProfileSize() error {
	p := DefaultWAFPlatform()
	p.Enabled, p.ClientIP = true, wafWorstClientIP
	s.Production.Enabled, s.Previews.Enabled = true, true
	for _, kind := range []EnvKind{EnvProduction, EnvPreview} {
		if n := wafProfileSize(EffectiveServiceWAF(p, s, kind, wafAllServices, nil)); n > WAFMaxProfileBytes {
			return fmt.Errorf("%w: the WAF profile for %s environments would be %d KiB, over the %d KiB limit; remove some exclusions or rules", ErrInvalid, kind, (n+1023)>>10, WAFMaxProfileBytes>>10)
		}
	}
	return nil
}

// profileRules selects the enabled rules that apply to an environment kind and strips what the
// edge does not need. Returns nil when there are none, so the JSON omits the field.
func profileRules(rules []WAFRule, kind EnvKind) []WAFRule {
	var out []WAFRule
	for _, r := range rules {
		if !r.Enabled || r.Scope == "production" && kind != EnvProduction || r.Scope == "previews" && kind == EnvProduction {
			continue
		}
		out = append(out, WAFRule{Code: r.Code, Enabled: true, Action: r.Action, Scope: r.Scope, Conditions: r.Conditions, Rate: r.Rate})
	}
	return out
}

func (p WAFProfile) Validate() error {
	s := DefaultWAFSettings()
	s.Production.Paranoia = p.Paranoia
	s.Previews.Paranoia = p.Paranoia
	s.BodyLimitKB = p.BodyLimitKB
	s.AnomalyThreshold = p.AnomalyThreshold
	s.Exclusions = p.Exclusions
	s.APIRoutes = p.APIRoutes
	if err := s.Validate(); err != nil {
		return err
	}
	if !validSSRFMode(p.SSRF) {
		return wafInvalid("ssrf")
	}
	if p.TimeoutMS < 10 || p.TimeoutMS > 500 || len(p.ID) != 64 {
		return wafInvalid("profile")
	}
	if err := validateWAFRules(p.Rules, 0, true); err != nil {
		return err
	}
	return p.ClientIP.Validate()
}

// WAFStats counts retained matching events, not all traffic. A node merges a burst into one event
// (WAFEvent.Count), so the event totals are not request totals; the *Requests fields are, with
// every event standing for the requests it merged.
type WAFStats struct {
	Total           uint64 `json:"total"`
	Blocked         uint64 `json:"blocked"`
	Logged          uint64 `json:"logged"`
	BlockedRequests uint64 `json:"blocked_requests"`
	LoggedRequests  uint64 `json:"logged_requests"`
}
