package edge

import (
	"encoding/json"
	"html"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/agent/atomicfile"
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
	ScriptURL        string
	DataDomain       string
	DataAPI          string
	cachedHTML       string
	cachedDirectHTML string
}

func newAnalyticsSnippet(scriptURL, dataDomain, dataAPI string) *analyticsSnippet {
	return &analyticsSnippet{
		ScriptURL:        scriptURL,
		DataDomain:       dataDomain,
		DataAPI:          dataAPI,
		cachedHTML:       snippetHTML(analyticsScriptPath, dataDomain, analyticsEventPath),
		cachedDirectHTML: snippetHTML(scriptURL, dataDomain, dataAPI),
	}
}

func (a *analyticsSnippet) html() string {
	if a.cachedHTML != "" {
		return a.cachedHTML
	}
	return snippetHTML(analyticsScriptPath, a.DataDomain, analyticsEventPath)
}

// directHTML loads the script from the provider itself, for pages whose CSP admits the
// provider but not their own origin.
func (a *analyticsSnippet) directHTML() string {
	if a.cachedDirectHTML != "" {
		return a.cachedDirectHTML
	}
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
	dirty bool // changed since the last save or load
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
	st.dirty = true
}

// analyticsFile keeps the counters across agent restarts, next to the saved edge table.
const analyticsFile = "edge-analytics.json"

// analyticsPath is where the counters are kept ("": nowhere, the edge has no state file).
func (s *Server) analyticsPath() string {
	if s.cfg.StateFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.cfg.StateFile), analyticsFile)
}

// loadAnalytics restores the counters the last process saved. The panel reads them as
// totals since the node started serving the host, so an agent restart (every upgrade) must
// not send them back to zero. A damaged or oversized file starts from zero.
func (s *Server) loadAnalytics() {
	path := s.analyticsPath()
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 4<<20 {
		return
	}
	var hosts map[string]map[string]uint64
	if json.Unmarshal(b, &hosts) != nil || len(hosts) > 4096 {
		return
	}
	for h, c := range hosts {
		if len(c) > 32 {
			delete(hosts, h)
		}
	}
	s.analytics.mu.Lock()
	s.analytics.hosts, s.analytics.dirty = hosts, false
	s.analytics.mu.Unlock()
}

// saveAnalytics writes the counters when they changed since the last save (every minute
// while serving, and when the edge stops).
func (s *Server) saveAnalytics() {
	path := s.analyticsPath()
	if path == "" {
		return
	}
	served := s.tab.Load().hosts
	s.analytics.mu.Lock()
	// Hosts that left the table are forgotten, or the file would only ever grow.
	for h := range s.analytics.hosts {
		if served[h] == nil {
			delete(s.analytics.hosts, h)
			s.analytics.dirty = true
		}
	}
	if !s.analytics.dirty {
		s.analytics.mu.Unlock()
		return
	}
	b, err := json.Marshal(s.analytics.hosts)
	if err == nil {
		s.analytics.dirty = false
	}
	s.analytics.mu.Unlock()
	if err != nil {
		return
	}
	if err := atomicfile.Write(path, b, 0o600); err != nil {
		s.log.Warn("edge: save analytics counters", "err", err)
		s.analytics.mu.Lock()
		s.analytics.dirty = true // try again at the next save
		s.analytics.mu.Unlock()
	}
}

// AnalyticsCounts returns, per host, how many pages got the analytics snippet (OutcomeInjected)
// and how many were left without it, by reason. The result is a copy.
func (s *Server) AnalyticsCounts() map[string]map[string]uint64 {
	s.analytics.mu.Lock()
	defer s.analytics.mu.Unlock()
	out := make(map[string]map[string]uint64, len(s.analytics.hosts))
	for host, c := range s.analytics.hosts {
		cc := make(map[string]uint64, len(c))
		maps.Copy(cc, c)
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
		for d := range strings.SplitSeq(v, ",") {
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
