package edge

import (
	"html"
	"net"
	"net/http"
	"strings"
	"sync"
)

// Outcomes of the analytics snippet on a page: OutcomeInjected, or one of the Skip reasons.
const (
	OutcomeInjected     = "injected"
	SkipOptOut          = "opt_out"
	SkipNoTransform     = "no_transform"
	SkipCSP             = "csp"
	SkipExistingTracker = "existing_tracker"
	SkipBudget          = "budget"
)

// analyticsSnippet is the collection script for a host (the routing profile's ScriptURL,
// DataDomain and DataAPI). Pages load it first-party; the edge proxies to these URLs.
type analyticsSnippet struct {
	ScriptURL  string
	DataDomain string
	DataAPI    string
}

func (a *analyticsSnippet) html() string {
	return snippetHTML(analyticsScriptPath, a.DataDomain, analyticsEventPath)
}

// directHTML loads the script from the provider itself, for pages whose CSP admits the
// provider but not their own origin.
func (a *analyticsSnippet) directHTML() string {
	return snippetHTML(a.ScriptURL, a.DataDomain, a.DataAPI)
}

func snippetHTML(src, domain, api string) string {
	return `<script defer src="` + html.EscapeString(src) + `" data-domain="` +
		html.EscapeString(domain) + `" data-api="` + html.EscapeString(api) + `" data-berth></script>`
}

// pageInfo is what injection needs beyond the response: the analytics snippet for the host
// (nil when analytics is off there), whether the origin opted out of it, and whether the
// toolbar is left out (a host with analytics and no toolbar).
type pageInfo struct {
	analytics *analyticsSnippet
	optedOut  bool
	noToolbar bool
}

// analyticsStats counts analytics outcomes per host. The zero value is ready to use.
type analyticsStats struct {
	mu    sync.Mutex
	hosts map[string]map[string]uint64
}

func (st *analyticsStats) add(host, outcome string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.hosts == nil {
		st.hosts = map[string]map[string]uint64{}
	}
	c := st.hosts[host]
	if c == nil {
		c = map[string]uint64{}
		st.hosts[host] = c
	}
	c[outcome]++
}

// AnalyticsCounts returns, per host, how many pages got the analytics snippet (OutcomeInjected)
// and how many were left without it, by reason. The result is a copy.
func (s *Server) AnalyticsCounts() map[string]map[string]uint64 {
	s.analytics.mu.Lock()
	defer s.analytics.mu.Unlock()
	out := make(map[string]map[string]uint64, len(s.analytics.hosts))
	for host, c := range s.analytics.hosts {
		cc := make(map[string]uint64, len(c))
		for k, v := range c {
			cc[k] = v
		}
		out[host] = cc
	}
	return out
}

// hostKey is the request's host without port or case: the key of the counters.
func hostKey(r *http.Request) string {
	h := r.Host
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	return strings.ToLower(h)
}

// noTransform reports Cache-Control: no-transform, which forbids changing the body.
func noTransform(h http.Header) bool {
	for _, v := range h.Values("Cache-Control") {
		for _, d := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(d), "no-transform") {
				return true
			}
		}
	}
	return false
}

// analyticsOptedOut reads the origin's X-Berth-Analytics: off. stripBerthHeaders removes
// X-Berth-* from the response, so this must run before it.
func analyticsOptedOut(h http.Header) bool {
	for _, v := range h.Values("X-Berth-Analytics") {
		if strings.EqualFold(strings.TrimSpace(v), "off") {
			return true
		}
	}
	return false
}
