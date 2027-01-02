package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Attack detection (docs/WAF.md "Attack detection"). The edge scores a client's refused and
// malformed requests over several windows and answers with observe, limit or a temporary ban.
// It runs inside Berth Edge: neither the platform WAF nor the CRS plugin has to be on.

// Detection modes. Observe judges and records but never touches a request; it is the default, so
// an upgrade starts refusing nobody.
const (
	WAFDetectOff     = "off"
	WAFDetectObserve = "observe"
	WAFDetectEnforce = "enforce"
)

// What a ban covers. The organization scope needs an owner to choose it (internal/panel/api).
const (
	WAFBanEnvironment  = "environment"
	WAFBanProject      = "project"
	WAFBanOrganization = "organization"
)

// Levels of a detection, in the order a client climbs them.
const (
	WAFLevelObserve = "observe"
	WAFLevelLimit   = "limit"
	WAFLevelBan     = "ban"
)

// WAFLevelRank orders the levels; 0 is no level.
func WAFLevelRank(level string) int {
	switch level {
	case WAFLevelObserve:
		return 1
	case WAFLevelLimit:
		return 2
	case WAFLevelBan:
		return 3
	}
	return 0
}

// Signal kinds. One request gives at most one of them, the strongest that holds, in this order;
// routes is counted besides them, once per distinct route a client was refused on.
const (
	WAFSignalCRS         = "crs"          // a high-confidence CRS attack family
	WAFSignalSSRF        = "ssrf"         // a URL that points into a network, whatever the answer was
	WAFSignalProbe       = "probe"        // a refused request for a well-known scanner path
	WAFSignalMethod      = "method"       // a method the application does not allow
	WAFSignalRateLimited = "rate_limited" // over a custom rate rule
	WAFSignalAuth        = "auth"         // 401 or 403 from the application
	WAFSignalNotFound    = "notfound"     // 404 from the application, static assets aside
	WAFSignalApp         = "app"          // reported by the application itself (waf_app_events.go)
	WAFSignalRoutes      = "routes"       // many distinct refused routes
	WAFSignalGroup       = "group"        // others went for the same thing (waf_sightings.go)
)

// WAFSignalSpec is a signal's default weight (points a request adds) and cap (points the signal
// can add in one window). Weak signals have a cap below the ban score, so none of them alone can
// ban a client however often it repeats.
type WAFSignalSpec struct {
	Kind        string
	Weight, Cap int
	// Weak signals only count while the client's share of refused requests is at least
	// WAFDetectionPolicy.MinErrorPercent: a busy API client always has a few.
	Weak bool
	// Context adds to a client's own strong signals and is none itself: it counts neither as a
	// reason nor as one of the kinds a ban needs, and it is not counted towards a ban at all.
	Context bool
	// Evidence is what an attack looks like and a crowd behind one address does not. Without enough
	// of it (WAFBanEvidencePercent) nothing else bans, alone or added up.
	Evidence bool
	// Content evidence is a rule's opinion of a text, and can be wrong the same way every time.
	Content bool
}

var wafSignalSpecs = []WAFSignalSpec{
	{Kind: WAFSignalCRS, Weight: 12, Cap: 80, Evidence: true, Content: true},
	{Kind: WAFSignalSSRF, Weight: 12, Cap: 80, Evidence: true, Content: true},
	{Kind: WAFSignalProbe, Weight: 8, Cap: 80, Evidence: true},
	{Kind: WAFSignalMethod, Weight: 6, Cap: 30, Evidence: true},
	{Kind: WAFSignalRateLimited, Weight: 2, Cap: 30},
	{Kind: WAFSignalAuth, Weight: 2, Cap: 40, Weak: true},
	{Kind: WAFSignalNotFound, Weight: 1, Cap: 30, Weak: true},
	{Kind: WAFSignalApp, Weight: 2, Cap: 80},
	{Kind: WAFSignalRoutes, Weight: 2, Cap: 45, Weak: true},
	{Kind: WAFSignalGroup, Weight: 15, Cap: 15, Context: true},
}

// WAFSignals lists the signals, strongest first.
func WAFSignals() []WAFSignalSpec { return slices.Clone(wafSignalSpecs) }

// WAFFreeRoutes is how many distinct refused routes add nothing: a normal page or a stale client
// can hit a few.
const WAFFreeRoutes = 5

// WAFMinSample is the number of requests in a window under which weak signals count for nothing.
const WAFMinSample = 20

// WAFStrongPercent is the share of the limit score that signals other than the weak ones must give
// before a client is limited or banned: refused requests alone never do that.
const WAFStrongPercent = 40

// WAFDayStrongPercent is the same for the 24-hour window: much more goes wrong in a day behind one
// address than in an hour.
const WAFDayStrongPercent = 80

// What a ban needs of evidence, besides its score: this share of the limit score, from at least so
// many requests. Two webhooks that merely look like an attack are neither, whatever else goes
// wrong behind the address they come from.
const (
	WAFBanEvidencePercent  = 50
	WAFBanEvidenceRequests = 4
	// Content evidence counts for a limit or a ban when it went for so many different things (a path and what was
	// tried there), or was so much of everything the address sent: an application that posts the
	// same text again and again, which a rule mistakes for SQL, is neither.
	WAFBanTargets       = 3
	WAFBanAttackPercent = 50
)

// Bounds of a detection policy.
const (
	WAFMaxBanMinutes     = 1440 // an automatic ban is always temporary
	WAFMaxAllowIPs       = 100
	WAFMaxExemptPaths    = 32
	wafMaxDetectionScore = 1000
	wafMaxSignalWeight   = 50
	// WAFMaxDetectionProfileBytes is the largest marshalled profile an agent decodes.
	WAFMaxDetectionProfileBytes = 32 << 10
	// WAFMaxWindowMinutes is the longest window a client is judged over.
	WAFMaxWindowMinutes = 24 * 60
)

// WAFDetectionPolicy is one environment kind's detection setting. A zero or missing field means
// its default, so settings stored before detection existed read as observe.
type WAFDetectionPolicy struct {
	Mode     string `json:"mode"`
	BanScope string `json:"ban_scope"`
	// Scores at which a client reaches each level.
	ObserveScore int `json:"observe_score"`
	LimitScore   int `json:"limit_score"`
	BanScore     int `json:"ban_score"`
	// LimitRPM is how many requests a minute a limited client keeps; the rest get 429.
	LimitRPM int `json:"limit_rpm"`
	// A first ban lasts BanMinutes, a second within a day RepeatBanMinutes, and later ones
	// MaxBanMinutes.
	BanMinutes       int `json:"ban_minutes"`
	RepeatBanMinutes int `json:"repeat_ban_minutes"`
	MaxBanMinutes    int `json:"max_ban_minutes"`
	// MinSignals is how many different signals a ban needs.
	MinSignals      int `json:"min_signals"`
	MinErrorPercent int `json:"min_error_percent"`
	// GroupClients is how many clients must go for the same thing in the project within a day for
	// the group signal.
	GroupClients int `json:"group_clients"`
	// Weights overrides WAFSignalSpec.Weight by kind; 0 turns a signal off.
	Weights map[string]int `json:"weights"`
	// AllowIPs are never limited or banned. ExemptPaths are neither judged nor refused: exact
	// paths, or a prefix when the entry ends with "/".
	AllowIPs    []string `json:"allow_ips"`
	ExemptPaths []string `json:"exempt_paths"`
	// AppEventsOff are the types of application events that count for nothing here.
	AppEventsOff []string `json:"app_events_off"`
}

// DefaultWAFDetection is the policy of an environment nobody configured.
func DefaultWAFDetection() WAFDetectionPolicy {
	p := WAFDetectionPolicy{Mode: WAFDetectObserve, BanScope: WAFBanEnvironment, ObserveScore: 30, LimitScore: 60, BanScore: 100,
		LimitRPM: 30, BanMinutes: 15, RepeatBanMinutes: 60, MaxBanMinutes: WAFMaxBanMinutes, MinSignals: 2, MinErrorPercent: 30, GroupClients: 5,
		Weights: map[string]int{}, AllowIPs: []string{}, ExemptPaths: []string{}, AppEventsOff: []string{}}
	for _, s := range wafSignalSpecs {
		p.Weights[s.Kind] = s.Weight
	}
	return p
}

// Normalized fills the fields p leaves out with their defaults. It does not validate.
func (p *WAFDetectionPolicy) Normalized() WAFDetectionPolicy {
	d := DefaultWAFDetection()
	if p == nil {
		return d
	}
	out := *p
	if out.Mode == "" {
		out.Mode = d.Mode
	}
	if out.BanScope == "" {
		out.BanScope = d.BanScope
	}
	for _, f := range []struct {
		v   *int
		def int
	}{{&out.ObserveScore, d.ObserveScore}, {&out.LimitScore, d.LimitScore}, {&out.BanScore, d.BanScore}, {&out.LimitRPM, d.LimitRPM},
		{&out.BanMinutes, d.BanMinutes}, {&out.RepeatBanMinutes, d.RepeatBanMinutes}, {&out.MaxBanMinutes, d.MaxBanMinutes},
		{&out.MinSignals, d.MinSignals}, {&out.MinErrorPercent, d.MinErrorPercent}, {&out.GroupClients, d.GroupClients}} {
		if *f.v == 0 {
			*f.v = f.def
		}
	}
	maps.Copy(d.Weights, p.Weights)
	out.Weights = d.Weights
	out.AllowIPs = append([]string{}, p.AllowIPs...)
	out.ExemptPaths = append([]string{}, p.ExemptPaths...)
	out.AppEventsOff = append([]string{}, p.AppEventsOff...)
	return out
}

// FitsProfile reports whether an agent will take the policy: with its keys and IDs the profile must
// stay under WAFMaxDetectionProfileBytes, or the host runs without detection.
func (p WAFDetectionPolicy) FitsProfile() bool {
	b, err := json.Marshal(p)
	return err == nil && len(b) <= WAFMaxDetectionProfileBytes-1024
}

// Validate checks a normalized policy. Its errors name the field, as the settings form does.
func (p WAFDetectionPolicy) Validate() error {
	bad := func(field, want string) error {
		return fmt.Errorf("detection.%s %s: %w", field, want, ErrInvalid)
	}
	if p.Mode != WAFDetectOff && p.Mode != WAFDetectObserve && p.Mode != WAFDetectEnforce {
		return bad("mode", "must be off, observe or enforce")
	}
	if p.BanScope != WAFBanEnvironment && p.BanScope != WAFBanProject && p.BanScope != WAFBanOrganization {
		return bad("ban_scope", "must be environment, project or organization")
	}
	if p.ObserveScore < 1 || p.LimitScore <= p.ObserveScore || p.BanScore <= p.LimitScore || p.BanScore > wafMaxDetectionScore {
		return bad("ban_score", fmt.Sprintf("the scores must rise from observe to limit to ban, up to %d", wafMaxDetectionScore))
	}
	if p.LimitRPM < 1 || p.LimitRPM > 10_000 {
		return bad("limit_rpm", "must be 1-10000")
	}
	if p.BanMinutes < 1 || p.RepeatBanMinutes < p.BanMinutes || p.MaxBanMinutes < p.RepeatBanMinutes || p.MaxBanMinutes > WAFMaxBanMinutes {
		return bad("max_ban_minutes", fmt.Sprintf("the durations must rise from first to repeat to longest, up to %d minutes", WAFMaxBanMinutes))
	}
	if p.MinSignals < 1 || p.MinSignals > len(wafSignalSpecs) {
		return bad("min_signals", fmt.Sprintf("must be 1-%d", len(wafSignalSpecs)))
	}
	if p.MinErrorPercent < 1 || p.MinErrorPercent > 100 {
		return bad("min_error_percent", "must be 1-100")
	}
	if p.GroupClients < 2 || p.GroupClients > WAFMaxGroupClients {
		return bad("group_clients", fmt.Sprintf("must be 2-%d", WAFMaxGroupClients))
	}
	for kind, w := range p.Weights {
		if !slices.ContainsFunc(wafSignalSpecs, func(s WAFSignalSpec) bool { return s.Kind == kind }) || w < 0 || w > wafMaxSignalWeight {
			return bad("weights", fmt.Sprintf("%q must be a known signal with a weight of 0-%d", kind, wafMaxSignalWeight))
		}
	}
	if len(p.AllowIPs) > WAFMaxAllowIPs {
		return bad("allow_ips", fmt.Sprintf("holds at most %d entries", WAFMaxAllowIPs))
	}
	for _, s := range p.AllowIPs {
		if _, err := ParseIPOrPrefix(s); err != nil {
			return bad("allow_ips", fmt.Sprintf("%q is not an IP address or CIDR range", s))
		}
	}
	if len(p.ExemptPaths) > WAFMaxExemptPaths {
		return bad("exempt_paths", fmt.Sprintf("holds at most %d paths", WAFMaxExemptPaths))
	}
	for _, s := range p.ExemptPaths {
		if !strings.HasPrefix(s, "/") || s == "/" || len(s) > AttackModeMaxPathLen || strings.ContainsAny(s, "\r\n\x00\\*?;%") || strings.Contains(s, "..") || strings.Contains(s, "//") {
			return bad("exempt_paths", fmt.Sprintf("%q must be a literal path other than /", s))
		}
	}
	for i, t := range p.AppEventsOff {
		if wafAppEventIndex(t) < 0 || slices.Contains(p.AppEventsOff[:i], t) {
			return bad("app_events_off", fmt.Sprintf("%q must be a known event type, once", t))
		}
	}
	return nil
}

// ParseIPOrPrefix reads an address or a CIDR range as a masked prefix. A range that covers every
// address is refused: it would switch the feature off without saying so.
func ParseIPOrPrefix(s string) (netip.Prefix, error) {
	if a, err := netip.ParseAddr(s); err == nil {
		if a.Zone() != "" {
			return netip.Prefix{}, ErrInvalid
		}
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil || p.Bits() == 0 || p.Addr().Is4In6() {
		return netip.Prefix{}, ErrInvalid
	}
	return p.Masked(), nil
}

// NormalizeWAFDetection fills and validates e's policy in place. Nil stays nil (the default).
func (e *WAFEnvironment) NormalizeWAFDetection() error {
	if e.Detection == nil {
		return nil
	}
	p := e.Detection.Normalized()
	if err := p.Validate(); err != nil {
		return err
	}
	e.Detection = &p
	return nil
}

// WAFDetectionProfile is what an edge host carries (EdgeHost.waf_detection_json).
type WAFDetectionProfile struct {
	ProjectID string `json:"project_id"`
	// EventKeys verify the application's security events; without one the endpoint is not there.
	EventKeys []WAFEventKey `json:"event_keys,omitempty"`
	WAFDetectionPolicy
}

// WAFDetectionFor is the policy that applies to an environment kind. What happens in a preview
// stays there: anybody with a pull request can make one answer as they like, so its bans never
// cover another environment, whatever its settings say.
func WAFDetectionFor(s WAFSettings, kind EnvKind) WAFDetectionPolicy {
	if kind == EnvProduction {
		return s.Production.Detection.Normalized()
	}
	p := s.Previews.Detection.Normalized()
	p.BanScope = WAFBanEnvironment
	return p
}

// EffectiveWAFDetection is the policy of an environment kind, whatever the WAF's own switches
// say. Nil when it is off.
func EffectiveWAFDetection(s WAFSettings, kind EnvKind, projectID string) *WAFDetectionProfile {
	p := WAFDetectionFor(s, kind)
	if p.Mode == WAFDetectOff || p.Validate() != nil {
		return nil
	}
	return &WAFDetectionProfile{ProjectID: projectID, WAFDetectionPolicy: p}
}

// EdgeWAFDetection is what an edge host is told: the effective policy, or one with mode off. The
// IP block list needs to know the project and its allow list in any mode.
func EdgeWAFDetection(s WAFSettings, kind EnvKind, projectID string) *WAFDetectionProfile {
	if p := EffectiveWAFDetection(s, kind, projectID); p != nil {
		return p
	}
	off := DefaultWAFDetection()
	off.Mode = WAFDetectOff
	for _, a := range WAFDetectionFor(s, kind).AllowIPs {
		if _, err := ParseIPOrPrefix(a); err == nil && len(off.AllowIPs) < WAFMaxAllowIPs {
			off.AllowIPs = append(off.AllowIPs, a)
		}
	}
	return &WAFDetectionProfile{ProjectID: projectID, WAFDetectionPolicy: off}
}

// WAFBanPrefix is the client a detection or a ban is about: one IPv4 address, or an IPv6 /64,
// the smallest block a subscriber gets (one machine can use every address in it). A wider IPv6
// block could be several customers, which a rate limit may merge but a ban must not.
func WAFBanPrefix(a netip.Addr) netip.Prefix {
	a = a.Unmap().WithZone("")
	bits := 32
	if a.Is6() {
		bits = 64
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return netip.Prefix{}
	}
	return p
}

var wafUnbannable = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, and the node mesh
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64: the whole IPv4 internet in one /64
}

// WAFBannable: the address can stand for one client. Private, shared and special addresses are
// proxies, the mesh or Berth itself.
func WAFBannable(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	return !slices.ContainsFunc(wafUnbannable, func(p netip.Prefix) bool { return p.Contains(a) })
}

// ParseWAFClient reads a client as detections carry it (WAFBanPrefix as text; an IPv4 client may
// be a bare address) and refuses anything that is not exactly such a block.
func ParseWAFClient(s string) (netip.Prefix, error) {
	p, err := ParseIPOrPrefix(s)
	if err != nil || !WAFBannable(p.Addr()) || WAFBanPrefix(p.Addr()) != p {
		return netip.Prefix{}, ErrInvalid
	}
	return p, nil
}

// WAFClientText is a client block as it is stored and shown: an IPv4 address without its /32.
func WAFClientText(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

// WAFDetectionSignal is one line of a detection's evidence: counts only, never a path, a header
// or any part of a request.
type WAFDetectionSignal struct {
	Kind   string `json:"kind"`
	Count  int    `json:"count"`
	Points int    `json:"points"`
	// Types are the event types behind an app signal.
	Types []string `json:"types,omitempty"`
}

// WAFDetection is one episode of one client in one environment: it starts at the first level the
// client reaches and is updated in place as it climbs. A detection that reached ban is the ban.
type WAFDetection struct {
	ID string `json:"id"`
	// Rev grows with every change the node makes to the detection, so that an older state never
	// replaces a newer one. 0: from an agent that does not count.
	Rev           uint32 `json:"rev,omitempty"`
	OrgID         string `json:"org_id"`
	ProjectID     string `json:"project_id"`
	EnvironmentID string `json:"environment_id"`
	ServiceID     string `json:"service_id"`
	Host          string `json:"host"`
	// Nodes are the ingress nodes that reported it, the first one first.
	Nodes  []string `json:"nodes"`
	Client string   `json:"client"` // WAFClientText
	Level  string   `json:"level"`
	// Shadow: the environment only observes, so nothing was limited or banned.
	Shadow  bool   `json:"shadow"`
	Scope   string `json:"scope"`    // what the ban covers (WAFBan*)
	ScopeID string `json:"scope_id"` // the environment, project or organization ID
	Score   int    `json:"score"`
	// WindowMinutes is the window whose score was the highest relative to its threshold.
	WindowMinutes int                  `json:"window_minutes"`
	Requests      int                  `json:"requests"` // in that window, refused or not
	Signals       []WAFDetectionSignal `json:"signals"`
	// Strike counts the client's bans in this scope within a day, this one included.
	Strike int `json:"strike,omitempty"`
	// Blocked is how many requests the ban refused, over all nodes.
	Blocked   int64     `json:"blocked"`
	StartedAt time.Time `json:"started_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// ExpiresAt is set on a ban and on nothing else.
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	ReleasedBy string     `json:"released_by,omitempty"` // user ID
}

// BanActive: d refuses requests at now.
func (d *WAFDetection) BanActive(now time.Time) bool {
	return d.Level == WAFLevelBan && !d.Shadow && d.ReleasedAt == nil && d.ExpiresAt != nil && d.ExpiresAt.After(now)
}

// WAFDetectionFilter selects a project's detections, newest first. Organization-wide bans that
// started in another project are included: they apply here too.
type WAFDetectionFilter struct {
	ProjectID     string
	EnvironmentID string
	Level         string
	ActiveAt      time.Time // not zero: only bans in force then
	Before        string    // ID of the last one seen
	Limit         int       // 1-200
}

// WAFDetectionReport is what a node sends up (AgentMessage.waf_detections_json). Detections are
// repeated until the panel has answered for their ID and Rev; Hits are differences, sent once.
type WAFDetectionReport struct {
	// SentAt is the node's clock when it sent this, which tells the panel how far it is off.
	SentAt     time.Time      `json:"sent_at"`
	Detections []WAFDetection `json:"detections,omitempty"`
	Hits       []WAFBanHits   `json:"hits,omitempty"`
	// Events are for the other ingress nodes: the client may come in through any of them.
	Events []WAFAppEventReport `json:"events,omitempty"`
	// Sightings are for the other nodes too.
	Sightings []WAFSighting `json:"sightings,omitempty"`
}

// WAFBanHits is how many more requests a node refused for a ban since it last said so.
type WAFBanHits struct {
	OrgID string `json:"org_id"`
	ID    string `json:"id"`
	Count int64  `json:"count"`
}

// Bounds of one report; a node keeps the rest for the next.
const (
	WAFMaxReportDetections = 200
	WAFMaxReportHits       = 500
	WAFMaxReportEvents     = 500
)

// WAFMaxBans bounds the bans in force for one organization and on one node: an attacker with more
// addresses than this is not stopped by listing them.
const (
	WAFMaxOrgBans  = 1000
	WAFMaxNodeBans = 10_000
)
