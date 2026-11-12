package edge

import (
	"net/http"
	"net/url"
	"strings"
)

// cspAllowsFirstParty reports whether the page's CSP admits the first-party script and
// beacon paths on page (the host the page is served on) over scheme.
func cspAllowsFirstParty(h http.Header, scheme, page string) bool {
	return cspAllows(h, &url.URL{Scheme: scheme, Host: page, Path: analyticsScriptPath},
		&url.URL{Scheme: scheme, Host: page, Path: analyticsEventPath}, page)
}

// cspAllowsDirect reports whether the page's CSP admits the provider's own script and API URLs.
func cspAllowsDirect(h http.Header, a *analyticsSnippet, page string) bool {
	script, errS := url.Parse(a.ScriptURL)
	api, errA := url.Parse(a.DataAPI)
	if errS != nil || errA != nil {
		return false
	}
	return cspAllows(h, script, api, page)
}

// cspAllows reports whether every enforced policy lets script load (script-src-elem, else
// script-src, else default-src) and beacons reach api (connect-src, else default-src). page is
// the host the page is served on, for 'self'. Nonces, hashes and 'strict-dynamic' do not admit
// the injected script, so they never match.
func cspAllows(h http.Header, script, api *url.URL, page string) bool {
	for _, v := range h.Values("Content-Security-Policy") {
		for policy := range strings.SplitSeq(v, ",") {
			d := parseCSP(policy)
			if srcs, ok := lookupDirective(d, "script-src-elem", "script-src", "default-src"); ok && !sourcesMatch(srcs, script, page) {
				return false
			}
			if srcs, ok := lookupDirective(d, "connect-src", "default-src"); ok && !sourcesMatch(srcs, api, page) {
				return false
			}
		}
	}
	return true
}

// parseCSP maps each directive to its source list. The first occurrence wins, as in browsers.
func parseCSP(policy string) map[string][]string {
	d := map[string][]string{}
	for part := range strings.SplitSeq(policy, ";") {
		f := strings.Fields(part)
		if len(f) == 0 {
			continue
		}
		name := strings.ToLower(f[0])
		if _, dup := d[name]; !dup {
			d[name] = f[1:]
		}
	}
	return d
}

func lookupDirective(d map[string][]string, names ...string) ([]string, bool) {
	for _, n := range names {
		if srcs, ok := d[n]; ok {
			return srcs, true
		}
	}
	return nil, false
}

func sourcesMatch(srcs []string, u *url.URL, page string) bool {
	for _, s := range srcs {
		if sourceMatch(s, u, page) {
			return true
		}
	}
	return false
}

func sourceMatch(src string, u *url.URL, page string) bool {
	src = strings.ToLower(src)
	scheme := strings.ToLower(u.Scheme)
	switch {
	case src == "*":
		return scheme == "http" || scheme == "https"
	case src == "'self'":
		return strings.EqualFold(u.Hostname(), page)
	case strings.HasPrefix(src, "'"):
		return false
	case strings.HasSuffix(src, ":") && !strings.Contains(src, "/"):
		return schemeMatch(strings.TrimSuffix(src, ":"), scheme)
	}
	rest := src
	if i := strings.Index(src, "://"); i >= 0 {
		if !schemeMatch(src[:i], scheme) {
			return false
		}
		rest = src[i+3:]
	}
	hostport, path := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		hostport, path = rest[:i], rest[i:]
	}
	host, port := hostport, ""
	if i := strings.LastIndexByte(hostport, ':'); i >= 0 {
		host, port = hostport[:i], hostport[i+1:]
	}
	return hostMatch(host, strings.ToLower(u.Hostname())) && portMatch(port, u) && pathMatch(path, u.Path)
}

// schemeMatch: "http" also admits https (an https upgrade), as CSP's http: does.
func schemeMatch(want, got string) bool {
	return want == got || (want == "http" && got == "https")
}

func hostMatch(pat, host string) bool {
	switch {
	case pat == "*":
		return true
	case strings.HasPrefix(pat, "*."):
		return strings.HasSuffix(host, pat[1:]) && len(host) > len(pat)-1
	}
	return pat == host
}

func portMatch(pat string, u *url.URL) bool {
	if pat == "*" {
		return true
	}
	scheme := strings.ToLower(u.Scheme)
	got := u.Port()
	if got == "" {
		got = defaultPort(scheme)
	}
	if pat == "" {
		return got == defaultPort(scheme)
	}
	return pat == got
}

func defaultPort(scheme string) string {
	switch scheme {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

func pathMatch(pat, p string) bool {
	if pat == "" || pat == "/" {
		return true
	}
	if p == "" {
		p = "/"
	}
	if strings.HasSuffix(pat, "/") {
		return strings.HasPrefix(p, pat)
	}
	return p == pat
}
