package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime"
	"regexp"
	"slices"
	"strings"
)

// API routes widen two CRS allow-lists (request methods, rule 911100, and body content types, rule
// 920420) for one route instead of for the whole project (WAFSettings.APICompat). Everything else
// stays: every attack rule, the body limit, and both allow-lists on every other route.

// How a path of an API route or an exclusion is compared.
const (
	WAFPathExact   = "exact"
	WAFPathSegment = "segment" // the path and what is under it: /api/event, /api/event/1, not /api/event-other
)

// WAFBodyJSON: the route's bodies are JSON whatever their Content-Type says, and are inspected as
// JSON. navigator.sendBeacon and "simple" CORS requests send JSON as text/plain; without this the
// engine reads it as a form and finds nothing but one odd argument name (rule 921150).
const WAFBodyJSON = "json"

const WAFMaxAPIRoutes = 50

// WAFAPIRoute allows methods and body types on one route.
type WAFAPIRoute struct {
	ID      string `json:"id,omitempty"`
	Enabled bool   `json:"enabled"`
	Scope   string `json:"scope"` // all | production | previews
	// ServiceID limits the route to one service of the project; empty is every service.
	ServiceID    string   `json:"service_id,omitempty"`
	Path         string   `json:"path"`
	Match        string   `json:"match"` // WAFPathExact | WAFPathSegment
	Methods      []string `json:"methods"`
	ContentTypes []string `json:"content_types,omitempty"`
	Body         string   `json:"body,omitempty"` // "" (by Content-Type) | WAFBodyJSON
	Note         string   `json:"note,omitempty"`
}

var (
	wafMediaType = regexp.MustCompile(`^[a-z0-9][a-z0-9.+_-]{0,63}/[a-z0-9][a-z0-9.+_-]{0,63}$`)
	// wafAPIRouteMethods: TRACE and CONNECT are never let through by a route.
	wafAPIRouteMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	// wafParsedTypes have a parser of their own: reading them as JSON would hide their content.
	wafParsedTypes = []string{"application/x-www-form-urlencoded", "multipart/form-data", "text/xml", "application/xml", "application/soap+xml"}
)

// NormalizeWAFPath checks a literal URL path of a route or an exclusion and drops the slash at its
// end, which neither kind of match needs.
func NormalizeWAFPath(p string) (string, bool) {
	if p == "" || p[0] != '/' || len(p) > 256 || strings.Contains(p, "//") || strings.Contains(p, "..") || strings.ContainsAny(p, "\\?#%;\"") {
		return "", false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", false
		}
	}
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	return p, true
}

// WAFPathMatches is what the engine's compiled pattern decides, for previews.
func WAFPathMatches(match, route, path string) bool {
	switch match {
	case WAFPathExact:
		// Stored without the slash at the end, so it stands for both.
		return path == route || path == route+"/" && route != "/"
	case WAFPathSegment:
		if strings.Contains(path, "..") || strings.Contains(path, "//") || strings.ContainsAny(path, "\\;") {
			return false
		}
		return path == route || route == "/" || strings.HasPrefix(path, route+"/")
	}
	return strings.HasPrefix(path, route)
}

// Normalized is the route in its stored form.
func (r WAFAPIRoute) Normalized() WAFAPIRoute {
	if p, ok := NormalizeWAFPath(r.Path); ok {
		r.Path = p
	}
	if r.Scope == "" {
		r.Scope = "all"
	}
	if r.Match == "" {
		r.Match = WAFPathExact
	}
	norm := func(in []string, f func(string) string) []string {
		out := make([]string, 0, len(in))
		for _, s := range in {
			if s = f(strings.TrimSpace(s)); s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		slices.Sort(out)
		if len(out) == 0 {
			return nil
		}
		return out
	}
	r.Methods = norm(r.Methods, strings.ToUpper)
	r.ContentTypes = norm(r.ContentTypes, strings.ToLower)
	return r
}

func (r WAFAPIRoute) validate() error {
	bad := func(what string) error { return wafInvalid("API route " + what) }
	if p, ok := NormalizeWAFPath(r.Path); !ok || p != r.Path {
		return bad("path")
	}
	if r.Scope != "all" && r.Scope != "production" && r.Scope != "previews" {
		return bad("scope")
	}
	if r.Match != WAFPathExact && r.Match != WAFPathSegment {
		return bad("match")
	}
	if len(r.ID) > 64 || len(r.ServiceID) > 64 || len(r.Note) > 256 || r.Body != "" && r.Body != WAFBodyJSON {
		return bad("fields")
	}
	if len(r.Methods) == 0 || len(r.Methods) > len(wafAPIRouteMethods) {
		return bad("methods")
	}
	for _, m := range r.Methods {
		if !slices.Contains(wafAPIRouteMethods, m) {
			return bad("methods")
		}
	}
	if len(r.ContentTypes) > 10 || r.Body == WAFBodyJSON && len(r.ContentTypes) == 0 {
		return bad("content types")
	}
	for _, t := range r.ContentTypes {
		if !wafMediaType.MatchString(t) {
			return bad("content type")
		}
		if r.Body == WAFBodyJSON && slices.Contains(wafParsedTypes, t) {
			return bad("content type " + t + ": it has its own format and cannot be read as JSON")
		}
	}
	return nil
}

// ValidateWAFAPIRoutes checks routes in their stored form.
func ValidateWAFAPIRoutes(rs []WAFAPIRoute) error {
	if len(rs) > WAFMaxAPIRoutes {
		return wafInvalid("API routes")
	}
	ids := map[string]bool{}
	for _, r := range rs {
		if err := r.validate(); err != nil {
			return err
		}
		if r.ID != "" && ids[r.ID] {
			return wafInvalid("API route id")
		}
		ids[r.ID] = true
	}
	return nil
}

// wafAllServices stands for every service at once, for the size check.
const wafAllServices = "*"

// profileAPIRoutes are the enabled routes of an environment kind and a service, without what the
// engine does not read.
func profileAPIRoutes(rs []WAFAPIRoute, kind EnvKind, service string) []WAFAPIRoute {
	var out []WAFAPIRoute
	for _, r := range rs {
		if !r.Enabled || r.Scope == "production" && kind != EnvProduction || r.Scope == "previews" && kind == EnvProduction ||
			r.ServiceID != "" && r.ServiceID != service && service != wafAllServices {
			continue
		}
		r.ID, r.Note, r.ServiceID, r.Scope = "", "", "", "all"
		out = append(out, r)
	}
	return out
}

// NeedsPathMatch reports whether the profile says something an agent without
// Hello.waf_api_routes would read wrongly.
func (p WAFProfile) NeedsPathMatch() bool {
	return len(p.APIRoutes) > 0 || slices.ContainsFunc(p.Exclusions, func(x WAFExclusion) bool { return x.PathMatch != "" })
}

// WithoutPathMatch is the profile for such an agent. It would take an exclusion for /api/event as
// one for everything that starts with it, so those are left out: too strict, never too loose.
func (p WAFProfile) WithoutPathMatch() WAFProfile {
	p.APIRoutes = nil
	p.Exclusions = slices.DeleteFunc(slices.Clone(p.Exclusions), func(x WAFExclusion) bool { return x.PathMatch != "" })
	rules := p.Rules
	p.ID, p.Rules = "", nil
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	p.ID, p.Rules = hex.EncodeToString(h[:]), rules
	return p
}

// WAFMediaType is the media type of a Content-Type header for events: lower case, without
// parameters, or "" when there is none and "invalid" when it is not one.
func WAFMediaType(header string) string {
	if header == "" {
		return ""
	}
	t, _, err := mime.ParseMediaType(header)
	if (err != nil && t == "") || !wafMediaType.MatchString(t) {
		return "invalid"
	}
	return t
}

// Kinds of a WAF event (WAFEventKind).
const (
	WAFKindAttack   = "attack"
	WAFKindProtocol = "protocol"
	WAFKindRule     = "rule" // custom rules only
)

// WAFEventKind tells a request that only used a method, a content type or a form the rule set does
// not expect from one that carried an attack. Protocol hits alone never count against a client.
func WAFEventKind(ms []WAFMatch) string {
	kind := WAFKindAttack
	protocol, custom := 0, 0
	for _, m := range ms {
		switch {
		case m.RuleID >= WAFRuleCodeMin && m.RuleID <= WAFRuleCodeMax:
			custom++
		case m.RuleID/1000 == 911 || m.RuleID/1000 == 920:
			protocol++
		}
	}
	switch {
	case len(ms) == 0:
		// Refused without a rule that has a number here: the body does not parse as what it says it is.
		kind = WAFKindProtocol
	case custom == len(ms):
		kind = WAFKindRule
	case protocol > 0 && protocol+custom == len(ms):
		kind = WAFKindProtocol
	}
	return kind
}

// WAFAPIRoutePreview says what the rule set's two allow-lists make of one request.
type WAFAPIRoutePreview struct {
	MethodAllowed bool `json:"method_allowed"`
	TypeAllowed   bool `json:"type_allowed"`
	// By is what allows it: "default", "api_compat", or the ID of a route; "" when refused.
	By     string `json:"by,omitempty"`
	AsJSON bool   `json:"as_json"`
}

// WAFDefaultMethods and WAFDefaultTypes are what the rule set allows by itself.
var (
	WAFDefaultMethods = []string{"GET", "HEAD", "POST", "OPTIONS"}
	WAFDefaultTypes   = []string{"application/x-www-form-urlencoded", "multipart/form-data", "text/xml", "application/xml", "application/soap+xml", "application/json"}
	WAFCompatMethods  = append(slices.Clone(WAFDefaultMethods), "PUT", "PATCH", "DELETE")
	WAFCompatTypes    = append(slices.Clone(WAFDefaultTypes), "application/merge-patch+json", "application/json-patch+json", "application/vnd.api+json",
		"application/x-ndjson", "application/graphql", "application/octet-stream", "text/plain")
)

// PreviewWAFAPIRoute answers for a request as the engine would, without one.
func PreviewWAFAPIRoute(s WAFSettings, kind EnvKind, service, method, path, contentType string) WAFAPIRoutePreview {
	method, t := strings.ToUpper(method), WAFMediaType(contentType)
	methods, types, by := WAFDefaultMethods, WAFDefaultTypes, "default"
	if s.APICompat {
		methods, types = WAFCompatMethods, WAFCompatTypes
		if !slices.Contains(WAFDefaultMethods, method) || t != "" && !slices.Contains(WAFDefaultTypes, t) {
			by = "api_compat"
		}
	}
	out := WAFAPIRoutePreview{MethodAllowed: slices.Contains(methods, method), TypeAllowed: t == "" || slices.Contains(types, t), By: by,
		AsJSON: t == "application/json" || strings.HasPrefix(t, "application/") && strings.HasSuffix(t, "+json")}
	for _, r := range s.APIRoutes {
		if len(profileAPIRoutes([]WAFAPIRoute{r}, kind, service)) == 0 || !slices.Contains(r.Methods, method) || !WAFPathMatches(r.Match, r.Path, path) {
			continue
		}
		typed := t != "" && slices.Contains(r.ContentTypes, t)
		if !out.MethodAllowed || typed && !out.TypeAllowed || typed && r.Body == WAFBodyJSON {
			out.By = r.ID
		}
		out.MethodAllowed = true
		if typed {
			out.TypeAllowed = true
			out.AsJSON = out.AsJSON || r.Body == WAFBodyJSON
		}
	}
	if !out.MethodAllowed || !out.TypeAllowed {
		out.By = ""
	}
	return out
}
