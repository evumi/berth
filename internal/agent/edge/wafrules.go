package edge

import (
	"net/netip"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Custom WAF rules (core.WAFRule) are judged here, in Go, before the request body is buffered
// and before the Coraza engine is asked: a request that a rule blocks costs the engine nothing,
// and the rules hold when the plugin is not running. Every value is a literal: there is no
// regular expression, so no rule can take unbounded time.

type wafRuleSet struct {
	rules        []wafRule
	needsCountry bool // some rule has a country condition: the lookup is skipped otherwise
}

// wafRulesOf compiles a profile's rules; nil-safe.
func wafRulesOf(p *core.WAFProfile) *wafRuleSet {
	if p == nil {
		return nil
	}
	return compileWAFRules(p.Rules)
}

type wafRule struct {
	code  int
	block bool
	conds []wafCond
	// rate: the rule hits only once a client has passed this many matching requests in the
	// window (wafRateLimiter). nil: every matching request hits.
	rate *core.WAFRate
}

type wafCond struct {
	field, op string
	not       bool
	values    []string // lower-cased path/user-agent literals, upper-case methods/countries
	prefixes  []netip.Prefix
}

// compileWAFRules prepares a profile's rules for matching, once per route table. nil when there
// is nothing to evaluate.
func compileWAFRules(rules []core.WAFRule) *wafRuleSet {
	set := &wafRuleSet{}
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		cr := wafRule{code: r.Code, block: r.Action == "block"}
		if r.Rate != nil {
			rate := *r.Rate
			cr.rate = &rate
		}
		for _, c := range r.Conditions {
			cc := wafCond{field: c.Field, op: c.Op, not: c.Not}
			set.needsCountry = set.needsCountry || c.Field == core.WAFFieldCountry
			for _, v := range c.Values {
				switch c.Field {
				case core.WAFFieldPath:
					v = strings.ToLower(v)
					if c.Op == core.WAFOpEquals || c.Op == core.WAFOpUnder {
						// Normalised paths carry no trailing slash.
						if t := strings.TrimRight(v, "/"); t != "" {
							v = t
						}
					}
					cc.values = append(cc.values, v)
				case core.WAFFieldUserAgent:
					cc.values = append(cc.values, strings.ToLower(v))
				case core.WAFFieldClientIP:
					if p, err := core.ParseWAFIPValue(v); err == nil {
						cc.prefixes = append(cc.prefixes, p)
					}
				default:
					cc.values = append(cc.values, v)
				}
			}
			cr.conds = append(cr.conds, cc)
		}
		set.rules = append(set.rules, cr)
	}
	if len(set.rules) == 0 {
		return nil
	}
	return set
}

// wafRuleRequest is what rules look at. Fields are filled by the caller once per request.
type wafRuleRequest struct {
	method, userAgent string
	ip                netip.Addr // invalid: unknown
	country           string     // "": unknown
	// rawPath is the escaped request path; it is normalised on first use.
	rawPath string

	path    string
	nul     bool
	pathSet bool
	uaLower string
	uaSet   bool
}

func (q *wafRuleRequest) lowerUserAgent() string {
	if !q.uaSet {
		q.uaLower, q.uaSet = strings.ToLower(q.userAgent), true
	}
	return q.uaLower
}

func (q *wafRuleRequest) normalizedPath() (string, bool) {
	if !q.pathSet {
		q.path, q.nul = normalizeWAFPath(q.rawPath)
		q.pathSet = true
	}
	return q.path, q.nul
}

// wafRuleResult lists the hit rules' codes in rule order. blocked: the last hit is a block rule
// that applies (the caller passed block=true), so the request is to be refused. retryAfter is
// set (seconds) when that rule is a rate limit: the answer is 429 with Retry-After, not 403.
type wafRuleResult struct {
	codes      []int
	blocked    bool
	retryAfter int
	overRate   bool // a rate rule hit, whatever its action
}

// eval walks the rules in order. A hit log rule is recorded and the walk goes on; the first hit
// block rule ends it when block is true (the environment blocks), and counts as a log hit when
// it is false. A rate rule counts the request once its conditions hold, and hits only when the
// client is over the limit; limiter may be nil (the rule then never hits), and
// scope is whose counts the request belongs to (rateScope).
func (s *wafRuleSet) eval(q *wafRuleRequest, block bool, limiter *wafRateLimiter, scope string) wafRuleResult {
	var out wafRuleResult
	for i := range s.rules {
		r := &s.rules[i]
		if !r.matches(q) {
			continue
		}
		var retry int
		if r.rate != nil {
			if limiter == nil {
				continue
			}
			var limited bool
			if limited, retry = limiter.hit(scope, r.code, r.rate.Requests, r.rate.WindowSeconds, q.ip); !limited {
				continue
			}
			out.overRate = true
		}
		out.codes = append(out.codes, r.code)
		if r.block && block {
			out.blocked, out.retryAfter = true, retry
			return out
		}
	}
	return out
}

func (r *wafRule) matches(q *wafRuleRequest) bool {
	for i := range r.conds {
		if !r.conds[i].holds(q) {
			return false
		}
	}
	return true
}

func (c *wafCond) holds(q *wafRuleRequest) bool {
	var hit bool
	switch c.field {
	case core.WAFFieldPath:
		p, nul := q.normalizedPath()
		if nul {
			// A NUL byte is never legitimate: every path condition holds, so the rule's
			// other conditions decide whether the request is hostile enough for it.
			return true
		}
		hit = c.pathMatches(p)
	case core.WAFFieldMethod:
		// Methods are matched upper-cased: a backend that folds case would otherwise be
		// reached by "get"/"Post" past a rule written for GET/POST.
		hit = c.hasValue(strings.ToUpper(q.method))
	case core.WAFFieldUserAgent:
		if c.op == core.WAFOpEmpty {
			hit = strings.TrimSpace(q.userAgent) == ""
		} else {
			ua := q.lowerUserAgent()
			for _, v := range c.values {
				if strings.Contains(ua, v) {
					hit = true
					break
				}
			}
		}
	case core.WAFFieldClientIP:
		if !q.ip.IsValid() {
			return false // unknown is never blocked, negated or not
		}
		for _, p := range c.prefixes {
			if p.Contains(q.ip) {
				hit = true
				break
			}
		}
	case core.WAFFieldCountry:
		if q.country == "" {
			return false
		}
		hit = c.hasValue(strings.ToUpper(q.country))
	}
	return hit != c.not
}

func (c *wafCond) hasValue(v string) bool {
	for _, x := range c.values {
		if x == v {
			return true
		}
	}
	return false
}

func (c *wafCond) pathMatches(p string) bool {
	for _, v := range c.values {
		switch c.op {
		case core.WAFOpEquals:
			if p == v {
				return true
			}
		case core.WAFOpUnder:
			// "/admin" matches /admin and /admin/x, not /administrator.
			if v == "/" || p == v || strings.HasPrefix(p, v+"/") {
				return true
			}
		case core.WAFOpPrefix:
			// The normalised path has no trailing slash, but a request for "/admin/" and one
			// for "/admin" are the same resource. A value ending in "/" therefore matches
			// the path as if it still had one: prefix "/admin/" holds for /admin, /admin/
			// and /admin/x, not for /administrator.
			if strings.HasPrefix(p, v) || trailingSlash(v) && p == v[:len(v)-1] {
				return true
			}
		case core.WAFOpSuffix:
			if strings.HasSuffix(p, v) || trailingSlash(v) && strings.HasSuffix(p, v[:len(v)-1]) {
				return true
			}
		case core.WAFOpContains:
			if strings.Contains(p, v) || trailingSlash(v) && strings.HasSuffix(p, v[:len(v)-1]) {
				return true
			}
		}
	}
	return false
}

// trailingSlash reports whether a path literal ends in a slash that is more than the root.
func trailingSlash(v string) bool { return len(v) > 1 && v[len(v)-1] == '/' }

// normalizeWAFPath makes the variants an application treats alike look alike before matching:
// percent-decoding twice, backslash as slash, doubled slashes, "." and ".." segments, ";params"
// on a segment (Java servers ignore them), the trailing slash, and case. The second result is
// true when the path holds a NUL byte after decoding.
func normalizeWAFPath(raw string) (string, bool) {
	s := pctDecodeLenient(pctDecodeLenient(raw))
	if strings.IndexByte(s, 0) >= 0 {
		return "", true
	}
	s = strings.ReplaceAll(s, `\`, "/")
	segs := strings.Split(s, "/")
	out := segs[:0]
	for _, seg := range segs {
		if i := strings.IndexByte(seg, ';'); i >= 0 {
			seg = seg[:i]
		}
		switch seg {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, seg)
		}
	}
	return "/" + strings.ToLower(strings.Join(out, "/")), false
}

// pctDecodeLenient decodes %XX and leaves anything malformed as it is. url.PathUnescape would
// fail on a stray "%", and a stray "%" must not hide the rest of the path from the rules.
func pctDecodeLenient(s string) string {
	if strings.IndexByte(s, '%') < 0 {
		return s
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if h, ok := unhex(s[i+1]); ok {
				if l, ok := unhex(s[i+2]); ok {
					b = append(b, h<<4|l)
					i += 2
					continue
				}
			}
		}
		b = append(b, s[i])
	}
	return string(b)
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
