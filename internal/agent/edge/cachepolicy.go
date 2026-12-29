package edge

import (
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cacheControl is a parsed Cache-Control header (request or response directives).
type cacheControl struct {
	public, private, noStore, noCache     bool
	mustRevalidate                        bool // must-revalidate or proxy-revalidate
	maxAge, sMaxAge, swr, sie             time.Duration
	hasMaxAge, hasSMaxAge, hasSWR, hasSIE bool
}

func parseCacheControl(h http.Header) cacheControl {
	var c cacheControl
	for _, line := range h["Cache-Control"] {
		for d := range strings.SplitSeq(line, ",") {
			d = strings.TrimSpace(d)
			if d == "" {
				continue
			}
			name, val, hasVal := strings.Cut(d, "=")
			name = strings.ToLower(strings.TrimSpace(name))
			val = strings.Trim(strings.TrimSpace(val), `"`)
			secs := func() (time.Duration, bool) {
				n, err := strconv.ParseInt(val, 10, 64)
				if err != nil || n < 0 {
					return 0, false
				}
				return time.Duration(n) * time.Second, true
			}
			switch name {
			case "public":
				c.public = true
			case "private":
				c.private = true
			case "no-store":
				c.noStore = true
			case "no-cache":
				c.noCache = true
			case "must-revalidate", "proxy-revalidate":
				c.mustRevalidate = true
			case "max-age":
				if hasVal {
					c.maxAge, c.hasMaxAge = secs()
				}
			case "s-maxage":
				if hasVal {
					c.sMaxAge, c.hasSMaxAge = secs()
				}
			case "stale-while-revalidate":
				if hasVal {
					c.swr, c.hasSWR = secs()
				}
			case "stale-if-error":
				if hasVal {
					c.sie, c.hasSIE = secs()
				}
			}
		}
	}
	return c
}

var cacheableStatus = map[int]bool{200: true, 203: true, 204: true, 301: true, 308: true, 404: true, 410: true}

// cacheParams is what a storable response contributes to its entry.
type cacheParams struct {
	ttl, swr, sie time.Duration // sie < 0: absent
	initAge       time.Duration
	vary          []string
	etag, lastMod string
	encoding      string
}

// requestCacheable: the request may be answered from (and its response stored in) the cache.
func requestCacheable(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	h := r.Header
	if headerFirst(h, "Authorization") != "" || headerFirst(h, "Range") != "" || headerFirst(h, "Upgrade") != "" {
		return false // an upgrade (WebSocket) handshake is never a stored GET's request
	}
	if len(h["Cache-Control"]) == 0 {
		return true
	}
	return !parseCacheControl(h).noStore
}

// requestNoCache: the client wants the origin consulted (RFC 9111 §5.2.1.4 / Pragma).
func requestNoCache(r *http.Request) bool {
	h := r.Header
	if len(h["Cache-Control"]) > 0 {
		c := parseCacheControl(h)
		if c.noCache || (c.hasMaxAge && c.maxAge == 0) {
			return true
		}
	}
	for _, p := range h["Pragma"] {
		if strings.EqualFold(strings.TrimSpace(p), "no-cache") {
			return true
		}
	}
	return false
}

// responsePolicy decides whether a response may be stored and with what freshness. reqStart
// and now bracket the origin exchange (RFC 9111 §4.2.3 age calculation).
func responsePolicy(status int, h http.Header, reqStart, now time.Time) (cacheParams, bool) {
	var p cacheParams
	if !cacheableStatus[status] || len(h.Values("Set-Cookie")) > 0 || h.Get("Content-Range") != "" || len(h.Values("Trailer")) > 0 {
		return p, false
	}
	c := parseCacheControl(h)
	if c.noStore || c.private || c.noCache || !(c.public || c.sMaxAge > 0 || c.maxAge > 0) {
		return p, false
	}
	for _, line := range h.Values("Vary") {
		for v := range strings.SplitSeq(line, ",") {
			v = strings.TrimSpace(v)
			if v == "*" || isClientIdentityHeader(v) {
				return p, false
			}
			if v == "" || strings.EqualFold(v, "Accept-Encoding") {
				continue
			}
			p.vary = append(p.vary, http.CanonicalHeaderKey(v))
		}
	}
	if len(p.vary) > 1 {
		sort.Strings(p.vary)
		p.vary = slices.Compact(p.vary)
	}
	date, hasDate := http.ParseTime(h.Get("Date"))
	switch {
	case c.hasSMaxAge:
		p.ttl = c.sMaxAge
	case c.hasMaxAge:
		p.ttl = c.maxAge
	default:
		if exp, err := http.ParseTime(h.Get("Expires")); err == nil && hasDate == nil {
			p.ttl = max(0, exp.Sub(date))
		}
	}
	p.swr = c.swr
	p.sie = -1
	if c.hasSIE {
		p.sie = c.sie
	}
	if c.mustRevalidate {
		// RFC 9111 §5.2.2.2 / §5.2.2.8: once stale, never served without a successful
		// validation: no stale-while-revalidate, and no stale-if-error (not the default either).
		p.swr, p.sie = 0, 0
	}
	p.etag, p.lastMod = h.Get("ETag"), h.Get("Last-Modified")
	if p.ttl <= 0 && p.etag == "" && p.lastMod == "" {
		return p, false // never fresh and nothing to revalidate with
	}
	if enc := strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding"))); enc != "" && enc != "identity" {
		p.encoding = enc
	}
	// Age: the apparent age from Date, or the upstream Age corrected by our own delay,
	// whichever is larger.
	var apparent, corrected time.Duration
	if hasDate == nil {
		apparent = max(0, now.Sub(date))
	}
	if a, err := strconv.ParseInt(strings.TrimSpace(h.Get("Age")), 10, 64); err == nil && a >= 0 {
		corrected = time.Duration(a)*time.Second + max(0, now.Sub(reqStart))
	}
	p.initAge = max(apparent, corrected)
	return p, true
}

// sameVarySet compares two Vary header token lists independent of order or duplicates
// (handling both canonicalized lists and legacy unsorted disk-restored entries).
func sameVarySet(a, b []string) bool {
	if slices.Equal(a, b) {
		return true
	}
	norm := func(xs []string) []string {
		if len(xs) <= 1 {
			return xs
		}
		cp := slices.Clone(xs)
		sort.Strings(cp)
		return slices.Compact(cp)
	}
	return slices.Equal(norm(a), norm(b))
}

// entryAcceptsEncoding reports whether r accepts e's stored encoding or a ready br copy.
func entryAcceptsEncoding(r *http.Request, e *cacheEntry) bool {
	if acceptsEncoding(r, e.encoding) {
		return true
	}
	if e.br != nil && e.br.body.Load() != nil {
		_, ok := brPreferredWeight(r.Header)
		return ok
	}
	return false
}

// acceptsEncoding: the request can take a body in the entry's Content-Encoding (RFC 9110
// §12.5.3): the coding is listed, or "*" is, with a weight other than 0.
func acceptsEncoding(r *http.Request, enc string) bool {
	_, _, ok := encodingWeightHeader(r.Header, enc)
	return ok
}

// encodingWeightHeader returns the client's preference weight for enc, whether enc was
// explicitly named (vs matched by wildcard or implicit identity), and whether it is acceptable.
// Per RFC 9110 §12.5.3, identity (enc == "") is acceptable unless excluded by identity;q=0 or
// *;q=0 without a more specific identity entry, and implicit identity ranks below any explicitly
// acceptable coding (q == 0, ok == true).
func encodingWeightHeader(h http.Header, enc string) (q float64, explicit bool, ok bool) {
	target := enc
	if target == "" {
		target = "identity"
	}
	if h == nil {
		return 0, false, enc == ""
	}
	lines := h["Accept-Encoding"]
	if len(lines) == 0 {
		return 0, false, enc == ""
	}
	hasExplicit := false
	explicitQ := 0.0
	hasWildcard := false
	wildcardQ := 0.0
	for _, line := range lines {
		for v := range strings.SplitSeq(line, ",") {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			name, params, hasParams := strings.Cut(v, ";")
			name = strings.TrimSpace(name)
			isTarget := strings.EqualFold(name, target)
			isWild := name == "*"
			if !isTarget && !isWild {
				continue
			}
			w := 1.0
			valid := true
			if hasParams {
				for p := range strings.SplitSeq(params, ";") {
					if k, qv, has := strings.Cut(strings.TrimSpace(p), "="); has && strings.EqualFold(strings.TrimSpace(k), "q") {
						parsed, err := strconv.ParseFloat(strings.TrimSpace(qv), 64)
						if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 1 {
							valid = false
							break
						}
						w = parsed
					}
				}
			}
			if !valid {
				continue
			}
			if isWild {
				if !hasWildcard {
					hasWildcard = true
					wildcardQ = w
				} else if w == 0 || (wildcardQ > 0 && w > wildcardQ) {
					wildcardQ = w
				}
				continue
			}
			if !hasExplicit {
				hasExplicit = true
				explicitQ = w
			} else if w == 0 || (explicitQ > 0 && w > explicitQ) {
				explicitQ = w
			}
		}
	}
	if hasExplicit {
		if explicitQ <= 0 {
			return 0, true, false
		}
		return explicitQ, true, true
	}
	if hasWildcard {
		if wildcardQ <= 0 {
			return 0, false, false
		}
		return wildcardQ, false, true
	}
	if enc == "" {
		return 0, false, true
	}
	return 0, false, false
}

func encodingRank(enc string) int {
	switch enc {
	case "br":
		return 3
	case "zstd":
		return 2
	case "gzip":
		return 1
	case "":
		return 0
	default:
		return 1
	}
}

// acceptsEventStream reports whether the client explicitly requested an SSE stream.
func acceptsEventStream(r *http.Request) bool {
	for _, v := range r.Header["Accept"] {
		if containsFoldASCII(v, "text/event-stream") {
			return true
		}
	}
	return false
}

// notModified: the request's conditions match the stored entry (RFC 9110 §13.1), so a 304
// is the answer.
func notModified(r *http.Request, e *cacheEntry) bool {
	if inm := headerFirst(r.Header, "If-None-Match"); inm != "" {
		if strings.TrimSpace(inm) == "*" {
			return true
		}
		for t := range strings.SplitSeq(inm, ",") {
			if e.etag != "" && weakETag(t) == weakETag(e.etag) {
				return true
			}
		}
		return false
	}
	if ims := headerFirst(r.Header, "If-Modified-Since"); ims != "" && e.lastMod != "" {
		since, err1 := http.ParseTime(ims)
		last, err2 := http.ParseTime(e.lastMod)
		return err1 == nil && err2 == nil && !last.After(since)
	}
	return false
}

func weakETag(t string) string {
	t = strings.TrimSpace(t)
	t = strings.TrimPrefix(t, "W/")
	return t
}

// Hop-by-hop headers, Age (computed per serve) and Server (set per request) are not stored.
var cacheStripHeaders = []string{"Age", "Connection", "Keep-Alive", "Transfer-Encoding", "Upgrade", "Proxy-Authenticate", "Proxy-Authorization", "TE", "Trailer", "Server"}

// storedHeader is the header set an entry keeps. Every X-Berth-* header goes (the same rule
// as stripBerthHeaders): X-Berth-Id names the request, X-Berth-Cache the result, and both are
// set afresh on every response served from the entry; Date stays, Age is recomputed.
func storedHeader(h http.Header) http.Header {
	out := h.Clone()
	for _, k := range cacheStripHeaders {
		out.Del(k)
	}
	stripBerthHeaders(out)
	stripBerthTiming(out)
	return out
}

// refreshedHeader merges a 304's headers into the stored ones (RFC 9111 §4.3.4).
func refreshedHeader(stored, from304 http.Header) http.Header {
	out := stored.Clone()
	for k, v := range from304 {
		switch k {
		case "Content-Length", "Content-Encoding", "Content-Type", "Content-Range", "Age", "Connection", "Keep-Alive", "Transfer-Encoding", "Server":
			continue
		}
		out[k] = append([]string(nil), v...)
	}
	stripBerthHeaders(out)
	stripBerthTiming(out)
	return out
}

// notModifiedHeaders are what a 304 from the edge carries (RFC 9110 §15.4.5).
var notModifiedHeaders = []string{"Cache-Control", "Content-Location", "Date", "ETag", "Expires", "Vary", "Last-Modified"}
