package staticbundle

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
)

type patternKind uint8

const (
	patKindRoot patternKind = iota
	patKindCatchAll
	patKindExact
	patKindPrefixSplat
	patKindSuffixWildcard
	patKindSegments
)

type compiledSeg struct {
	raw        string
	isSplat    bool
	isParam    bool
	paramName  string
	isWildcard bool
	pre        string
	suf        string
}

type compiledPattern struct {
	kind       patternKind
	exact      string // trimmed of leading '/'
	prefix     string // patKindPrefixSplat: prefix without trailing "/*"; patKindSuffixWildcard: dir prefix including trailing '/' (or "")
	wildPre    string // patKindSuffixWildcard: prefix before '*' in final segment
	wildSuf    string // patKindSuffixWildcard: suffix after '*' in final segment
	segs       []compiledSeg
	paramCount int
}

type paramKV struct {
	k, v string
}

type headerKV struct {
	k, v string
}

type compiledRedirectRule struct {
	pat     compiledPattern
	hasVars bool
}

type compiledHeaderRule struct {
	pat     compiledPattern
	headers []headerKV
}

// RedirectRule is a compiled, ReDoS-free redirect or same-site static rewrite rule.
type RedirectRule struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Status   int    `json:"status"` // 200, 301, 302, 307, 308, 404
	Force    bool   `json:"force,omitempty"`
	compiled *compiledRedirectRule
}

// UnmarshalJSON decodes a RedirectRule and pre-compiles its matcher.
func (r *RedirectRule) UnmarshalJSON(data []byte) error {
	type rawRedirectRule struct {
		From   string `json:"from"`
		To     string `json:"to"`
		Status int    `json:"status"`
		Force  bool   `json:"force,omitempty"`
	}
	var raw rawRedirectRule
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = RedirectRule{
		From:   raw.From,
		To:     raw.To,
		Status: raw.Status,
		Force:  raw.Force,
	}
	r.compile()
	return nil
}

func (r *RedirectRule) compile() {
	r.compiled = &compiledRedirectRule{
		pat:     compilePattern(r.From, false),
		hasVars: strings.ContainsRune(r.To, ':'),
	}
}

// HeaderRule attaches sanitized headers to requests whose path matches Path.
type HeaderRule struct {
	Path     string            `json:"path"`
	Headers  map[string]string `json:"headers"`
	compiled *compiledHeaderRule
}

// UnmarshalJSON decodes a HeaderRule and pre-compiles its matcher and sanitized header slice.
func (r *HeaderRule) UnmarshalJSON(data []byte) error {
	type rawHeaderRule struct {
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
	}
	var raw rawHeaderRule
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = HeaderRule{
		Path:    raw.Path,
		Headers: raw.Headers,
	}
	r.compile()
	return nil
}

func (r *HeaderRule) compile() {
	kvs := make([]headerKV, 0, len(r.Headers))
	for k, v := range r.Headers {
		if DeniedHeader(k) || !validHeaderName(k) || !validHeaderValue(v) {
			continue
		}
		kvs = append(kvs, headerKV{k: http.CanonicalHeaderKey(k), v: v})
	}
	slices.SortFunc(kvs, func(a, b headerKV) int {
		if c := strings.Compare(a.k, b.k); c != 0 {
			return c
		}
		return strings.Compare(a.v, b.v)
	})
	r.compiled = &compiledHeaderRule{
		pat:     compilePattern(r.Path, true),
		headers: kvs,
	}
}

func compilePattern(pattern string, allowSuffixWildcard bool) compiledPattern {
	if pattern == "/" {
		return compiledPattern{kind: patKindRoot}
	}
	pat := strings.TrimPrefix(pattern, "/")
	if pat == "*" {
		return compiledPattern{kind: patKindCatchAll}
	}
	rawSegs := strings.Split(pat, "/")
	segs := make([]compiledSeg, len(rawSegs))
	hasParam := false
	splatCount := 0
	hasSuffixWild := false
	paramCount := 0
	for i, ps := range rawSegs {
		cs := compiledSeg{raw: ps}
		switch {
		case ps == "*":
			cs.isSplat = true
			splatCount++
		case allowSuffixWildcard && i == len(rawSegs)-1 && strings.ContainsRune(ps, '*'):
			pre, suf, _ := strings.Cut(ps, "*")
			cs.isWildcard = true
			cs.pre = pre
			cs.suf = suf
			hasSuffixWild = true
		case strings.HasPrefix(ps, ":"):
			cs.isParam = true
			cs.paramName = ps[1:]
			hasParam = true
			paramCount++
		}
		segs[i] = cs
	}
	if !hasParam && splatCount == 0 && !hasSuffixWild {
		return compiledPattern{kind: patKindExact, exact: pat}
	}
	if !hasParam && splatCount == 1 && !hasSuffixWild && len(rawSegs) >= 2 && segs[len(segs)-1].isSplat {
		// Prefix ends with "/*": matches "/prefix", "/prefix/", and "/prefix/..."
		return compiledPattern{
			kind:   patKindPrefixSplat,
			prefix: strings.TrimSuffix(pat, "/*"),
		}
	}
	if !hasParam && splatCount == 0 && hasSuffixWild {
		last := segs[len(segs)-1]
		var dirPrefix string
		if len(rawSegs) > 1 {
			dirPrefix = strings.Join(rawSegs[:len(rawSegs)-1], "/") + "/"
		}
		return compiledPattern{
			kind:    patKindSuffixWildcard,
			prefix:  dirPrefix,
			wildPre: last.pre,
			wildSuf: last.suf,
		}
	}
	return compiledPattern{
		kind:       patKindSegments,
		segs:       segs,
		paramCount: paramCount,
	}
}

func splitPathInto(req string, buf []string) []string {
	if req == "" {
		buf = append(buf[:0], "")
		return buf
	}
	out := buf[:0]
	for {
		i := strings.IndexByte(req, '/')
		if i < 0 {
			out = append(out, req)
			return out
		}
		out = append(out, req[:i])
		req = req[i+1:]
	}
}

// matchCompiled evaluates cp against reqPath (with reqTrimmed == strings.TrimPrefix(reqPath, "/")).
// reqSegs is lazily populated via getSegs only when patKindSegments is encountered.
func matchCompiled(cp *compiledPattern, reqPath, reqTrimmed string, getSegs func() []string, paramBuf []paramKV) ([]paramKV, string, bool) {
	switch cp.kind {
	case patKindRoot:
		return nil, "", reqPath == "/"
	case patKindCatchAll:
		return nil, reqTrimmed, true
	case patKindExact:
		return nil, "", reqTrimmed == cp.exact
	case patKindPrefixSplat:
		if !strings.HasPrefix(reqTrimmed, cp.prefix) {
			return nil, "", false
		}
		n := len(cp.prefix)
		if len(reqTrimmed) == n {
			return nil, "", true
		}
		if reqTrimmed[n] == '/' {
			return nil, reqTrimmed[n+1:], true
		}
		return nil, "", false
	case patKindSuffixWildcard:
		rest := reqTrimmed
		if cp.prefix != "" {
			if !strings.HasPrefix(rest, cp.prefix) {
				return nil, "", false
			}
			rest = rest[len(cp.prefix):]
		}
		if len(rest) >= len(cp.wildPre)+len(cp.wildSuf) && strings.HasPrefix(rest, cp.wildPre) && strings.HasSuffix(rest, cp.wildSuf) {
			return nil, rest[len(cp.wildPre) : len(rest)-len(cp.wildSuf)], true
		}
		return nil, "", false
	default:
		reqSegs := getSegs()
		params := paramBuf[:0]
		for i := range cp.segs {
			ps := &cp.segs[i]
			if ps.isSplat {
				if i > len(reqSegs) {
					return nil, "", false
				}
				return params, joinRemaining(reqSegs[i:]), true
			}
			if i >= len(reqSegs) {
				return nil, "", false
			}
			rs := reqSegs[i]
			if ps.isWildcard {
				rest := joinRemaining(reqSegs[i:])
				if len(rest) >= len(ps.pre)+len(ps.suf) && strings.HasPrefix(rest, ps.pre) && strings.HasSuffix(rest, ps.suf) {
					return params, rest[len(ps.pre) : len(rest)-len(ps.suf)], true
				}
				return nil, "", false
			}
			if ps.isParam {
				if rs == "" {
					return nil, "", false
				}
				params = append(params, paramKV{k: ps.paramName, v: rs})
				continue
			}
			if ps.raw != rs {
				return nil, "", false
			}
		}
		if len(reqSegs) != len(cp.segs) {
			return nil, "", false
		}
		return params, "", true
	}
}

func joinRemaining(segs []string) string {
	switch len(segs) {
	case 0:
		return ""
	case 1:
		return segs[0]
	default:
		return strings.Join(segs, "/")
	}
}

func expandTargetKVs(target string, params []paramKV, splat string) string {
	if !strings.ContainsRune(target, ':') {
		return target
	}
	var b strings.Builder
	b.Grow(len(target) + len(splat))
	for i := 0; i < len(target); {
		if target[i] == ':' {
			j := i + 1
			for j < len(target) && isIdentChar(target[j]) {
				j++
			}
			name := target[i+1 : j]
			if name == "splat" {
				b.WriteString(splat)
				i = j
				continue
			}
			matched := false
			for k := len(params) - 1; k >= 0; k-- {
				if params[k].k == name {
					b.WriteString(params[k].v)
					i = j
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}
		b.WriteByte(target[i])
		i++
	}
	return b.String()
}

// ParseRedirects parses Netlify / Cloudflare Pages style _redirects content.
func ParseRedirects(data []byte) ([]RedirectRule, error) {
	if len(data) > MaxRuleFileBytes {
		return nil, fmt.Errorf("file exceeds %d KiB", MaxRuleFileBytes>>10)
	}
	var out []RedirectRule
	sc := bufio.NewScanner(bytes.NewReader(data))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields) > 3 {
			return nil, fmt.Errorf("line %d: expected '<from> <to> [status[!]]'", lineNo)
		}
		from, to := fields[0], fields[1]
		status := http.StatusMovedPermanently // 301 default in _redirects
		force := false
		if len(fields) == 3 {
			rawStatus := fields[2]
			if strings.HasSuffix(rawStatus, "!") {
				force = true
				rawStatus = strings.TrimSuffix(rawStatus, "!")
			}
			code, err := strconv.Atoi(rawStatus)
			if err != nil {
				return nil, fmt.Errorf("line %d: invalid status %q", lineNo, fields[2])
			}
			status = code
		}
		rule, err := validateRedirectRule(RedirectRule{From: from, To: to, Status: status, Force: force})
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		out = append(out, rule)
		if len(out) > MaxRedirects {
			return nil, fmt.Errorf("exceeds maximum of %d redirect rules", MaxRedirects)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CompileRedirects validates declarative redirects from service config / berth.json.
func CompileRedirects(in []core.StaticRedirect) ([]RedirectRule, error) {
	if len(in) > MaxRedirects {
		return nil, fmt.Errorf("exceeds maximum of %d redirect rules", MaxRedirects)
	}
	out := make([]RedirectRule, 0, len(in))
	for i, r := range in {
		status := r.Status
		if status == 0 {
			status = http.StatusFound // 302 default for declarative rules
		}
		rule, err := validateRedirectRule(RedirectRule{
			From:   strings.TrimSpace(r.From),
			To:     strings.TrimSpace(r.To),
			Status: status,
			Force:  r.Force,
		})
		if err != nil {
			return nil, fmt.Errorf("rule %d: %w", i, err)
		}
		out = append(out, rule)
	}
	return out, nil
}

func validateRedirectRule(r RedirectRule) (RedirectRule, error) {
	if err := validateRulePattern(r.From, false); err != nil {
		return RedirectRule{}, fmt.Errorf("invalid source pattern %q: %w", r.From, err)
	}
	switch r.Status {
	case http.StatusOK, http.StatusMovedPermanently, http.StatusFound,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusNotFound:
	default:
		return RedirectRule{}, fmt.Errorf("unsupported status %d (allowed: 200, 301, 302, 307, 308, 404)", r.Status)
	}
	if r.To == "" || len(r.To) > 2048 {
		return RedirectRule{}, errors.New("target must be non-empty and under 2048 bytes")
	}
	if strings.ContainsFunc(r.To, func(c rune) bool { return c < 0x20 || c == 0x7f || c == '\\' }) {
		return RedirectRule{}, errors.New("target contains forbidden control characters")
	}
	if r.Status == http.StatusOK || r.Status == http.StatusNotFound {
		// Same-site static rewrite ONLY — NEVER allow external URL proxying (prevents SSRF).
		if !strings.HasPrefix(r.To, "/") || strings.HasPrefix(r.To, "//") {
			return RedirectRule{}, fmt.Errorf("status %d rewrite target %q must be a same-site path starting with / (external URL proxying is forbidden)", r.Status, r.To)
		}
		targetPath, _, _ := strings.Cut(r.To, "?")
		for seg := range strings.SplitSeq(targetPath, "/") {
			if seg == ".." {
				return RedirectRule{}, fmt.Errorf("rewrite target %q must not contain '..'", r.To)
			}
		}
	} else {
		// 301/302/307/308 redirect: allow same-site path or explicit http(s) URL.
		if strings.HasPrefix(r.To, "/") {
			if strings.HasPrefix(r.To, "//") {
				return RedirectRule{}, fmt.Errorf("redirect target %q must not be protocol-relative", r.To)
			}
		} else {
			u, err := url.Parse(r.To)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return RedirectRule{}, fmt.Errorf("redirect target %q must be a path starting with / or an http(s) URL", r.To)
			}
		}
	}
	r.compile()
	return r, nil
}

func validateRulePattern(pat string, allowSuffixWildcard bool) error {
	if pat == "" || len(pat) > 512 {
		return errors.New("pattern must be 1..512 bytes")
	}
	if !strings.HasPrefix(pat, "/") || strings.HasPrefix(pat, "//") {
		return errors.New("pattern must start with a single /")
	}
	if strings.ContainsAny(pat, "\\\x00?#") || strings.ContainsFunc(pat, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errors.New("pattern contains forbidden characters")
	}
	if pat == "/" {
		return nil
	}
	segs := strings.Split(strings.TrimPrefix(pat, "/"), "/")
	for i, seg := range segs {
		if seg == ".." || seg == "." {
			return errors.New("pattern must not contain '.' or '..'")
		}
		if seg == "" && i < len(segs)-1 {
			return errors.New("pattern must not contain empty segments")
		}
		if seg == "*" {
			if i != len(segs)-1 {
				return errors.New("wildcard '*' is only allowed as the final segment")
			}
			continue
		}
		if strings.Contains(seg, "*") {
			if !allowSuffixWildcard || i != len(segs)-1 || strings.Count(seg, "*") > 1 {
				return errors.New("wildcard '*' is only allowed once in the final segment")
			}
			continue
		}
		if strings.HasPrefix(seg, ":") {
			name := seg[1:]
			if !validParamName(name) {
				return fmt.Errorf("invalid parameter name %q", seg)
			}
		}
	}
	return nil
}

func validParamName(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i, r := range s {
		if i == 0 && !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_') {
			return false
		}
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// MatchPattern checks whether reqPath matches pattern (without regexes) and returns captured
// :param values and optional * splat value.
func MatchPattern(pattern, reqPath string, allowSuffixWildcard bool) (params map[string]string, splat string, ok bool) {
	if pattern == "/" {
		return nil, "", reqPath == "/"
	}
	pat := strings.TrimPrefix(pattern, "/")
	req := strings.TrimPrefix(reqPath, "/")

	// Special fast path for catch-all /*.
	if pat == "*" {
		return nil, req, true
	}

	patSegs := strings.Split(pat, "/")
	reqSegs := strings.Split(req, "/")
	if req == "" {
		reqSegs = []string{""}
	}

	// Trailing slash normalization when pattern doesn't end with "*" or "/".
	for i := 0; i < len(patSegs); i++ {
		ps := patSegs[i]
		if ps == "*" {
			// Matches zero or more remaining segments.
			if i > len(reqSegs) {
				return nil, "", false
			}
			splat = strings.Join(reqSegs[i:], "/")
			return params, splat, true
		}
		if i >= len(reqSegs) {
			return nil, "", false
		}
		rs := reqSegs[i]
		if allowSuffixWildcard && i == len(patSegs)-1 && strings.Contains(ps, "*") {
			pre, suf, _ := strings.Cut(ps, "*")
			rest := strings.Join(reqSegs[i:], "/")
			if len(rest) >= len(pre)+len(suf) && strings.HasPrefix(rest, pre) && strings.HasSuffix(rest, suf) {
				return params, rest[len(pre) : len(rest)-len(suf)], true
			}
			return nil, "", false
		}
		if strings.HasPrefix(ps, ":") {
			if rs == "" {
				return nil, "", false
			}
			if params == nil {
				params = map[string]string{}
			}
			params[ps[1:]] = rs
			continue
		}
		if ps != rs {
			return nil, "", false
		}
	}
	if len(reqSegs) != len(patSegs) {
		return nil, "", false
	}
	return params, "", true
}

// ExpandTarget substitutes :splat and :param placeholders into target.
func ExpandTarget(target string, params map[string]string, splat string) string {
	if !strings.Contains(target, ":") {
		return target
	}
	var b strings.Builder
	b.Grow(len(target) + len(splat))
	for i := 0; i < len(target); {
		if target[i] == ':' {
			j := i + 1
			for j < len(target) && isIdentChar(target[j]) {
				j++
			}
			name := target[i+1 : j]
			if name == "splat" {
				b.WriteString(splat)
				i = j
				continue
			}
			if val, ok := params[name]; ok {
				b.WriteString(val)
				i = j
				continue
			}
		}
		b.WriteByte(target[i])
		i++
	}
	return b.String()
}

func isIdentChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// EvaluateRedirects finds the first matching rule. fileExists reports whether reqPath maps to an
// existing static asset (so non-forced rules are skipped when a file exists).
func EvaluateRedirects(rules []RedirectRule, reqPath string, fileExists bool) (rule RedirectRule, target string, matched bool) {
	if len(rules) == 0 {
		return RedirectRule{}, "", false
	}
	reqTrimmed := strings.TrimPrefix(reqPath, "/")
	var segBuf [16]string
	var reqSegs []string
	segsReady := false
	getSegs := func() []string {
		if !segsReady {
			reqSegs = splitPathInto(reqTrimmed, segBuf[:0])
			segsReady = true
		}
		return reqSegs
	}
	var paramBuf [8]paramKV
	for i := range rules {
		r := &rules[i]
		if fileExists && !r.Force {
			continue
		}
		var (
			params  []paramKV
			splat   string
			ok      bool
			hasVars bool
		)
		if r.compiled != nil {
			params, splat, ok = matchCompiled(&r.compiled.pat, reqPath, reqTrimmed, getSegs, paramBuf[:0])
			hasVars = r.compiled.hasVars
		} else {
			cp := compilePattern(r.From, false)
			params, splat, ok = matchCompiled(&cp, reqPath, reqTrimmed, getSegs, paramBuf[:0])
			hasVars = strings.ContainsRune(r.To, ':')
		}
		if !ok {
			continue
		}
		expanded := r.To
		if hasVars {
			expanded = expandTargetKVs(r.To, params, splat)
		}
		if !safeExpandedTarget(r.To, expanded) {
			continue
		}
		if r.Status == http.StatusOK || r.Status == http.StatusNotFound {
			targetPath, _, _ := strings.Cut(expanded, "?")
			cleaned := path.Clean(targetPath)
			if !strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "//") {
				continue
			}
			return *r, cleaned, true
		}
		return *r, expanded, true
	}
	return RedirectRule{}, "", false
}

func safeExpandedTarget(template, expanded string) bool {
	if expanded == "" {
		return false
	}
	for _, c := range expanded {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	if strings.HasPrefix(template, "/") && strings.HasPrefix(expanded, "//") {
		return false
	}
	return true
}

// DetectRedirectCycles rejects self-loops and multi-hop redirect/rewrite cycles at build time.
func DetectRedirectCycles(rules []RedirectRule) error {
	const maxHops = 10
	for startIdx, startRule := range rules {
		sample := synthesizeSamplePath(startRule.From)
		visited := map[string]bool{sample: true}
		cur := sample
		for hop := 0; hop < maxHops; hop++ {
			var hit *RedirectRule
			var nextTarget string
			for i := range rules {
				r := &rules[i]
				// A non-forced catch-all 200 rewrite to a concrete file (e.g. "/* /index.html 200")
				// terminates once the concrete file is served; don't treat it as re-entering itself.
				if hop > 0 && r.Status == http.StatusOK && !r.Force && isCatchAll(r.From) && !strings.Contains(r.To, ":") {
					continue
				}
				params, splat, ok := MatchPattern(r.From, cur, false)
				if !ok {
					continue
				}
				hit = r
				nextTarget = ExpandTarget(r.To, params, splat)
				break
			}
			if hit == nil {
				break
			}
			if hit.Status == http.StatusNotFound {
				break
			}
			// External redirects leave this host.
			if !strings.HasPrefix(nextTarget, "/") {
				break
			}
			nextPath, _, _ := strings.Cut(nextTarget, "?")
			nextPath = path.Clean(nextPath)
			if visited[nextPath] {
				return fmt.Errorf("redirect cycle detected starting at rule %d (%s -> %s)", startIdx+1, startRule.From, startRule.To)
			}
			visited[nextPath] = true
			cur = nextPath
			if hop == maxHops-1 {
				return fmt.Errorf("redirect chain too deep (>%d hops) starting at rule %d (%s -> %s)", maxHops, startIdx+1, startRule.From, startRule.To)
			}
		}
	}
	return nil
}

func isCatchAll(pat string) bool {
	return pat == "/*" || strings.HasSuffix(pat, "/*")
}

func synthesizeSamplePath(pattern string) string {
	if pattern == "/" {
		return "/"
	}
	segs := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	out := make([]string, len(segs))
	for i, s := range segs {
		switch {
		case s == "*":
			out[i] = "__splat__"
		case strings.HasPrefix(s, ":"):
			out[i] = "__param__"
		default:
			out[i] = s
		}
	}
	return "/" + strings.Join(out, "/")
}

// DeniedHeader reports whether header name is forbidden in static site _headers rules.
func DeniedHeader(name string) bool {
	n := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "-")
	if n == "" || strings.HasPrefix(n, "x-berth-") {
		return true
	}
	switch n {
	case "set-cookie", "host", "transfer-encoding", "content-length", "content-encoding", "connection",
		"keep-alive", "upgrade", "proxy-authenticate", "proxy-authorization", "te", "trailer",
		"strict-transport-security", "location", "server", "server-timing":
		return true
	}
	return false
}

func validHeaderName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= 0x20 || c >= 0x7f || strings.ContainsRune("()<>@,;:\\\"/[]?={}", rune(c)) {
			return false
		}
	}
	return true
}

func validHeaderValue(val string) bool {
	if len(val) > 4096 {
		return false
	}
	for _, r := range val {
		if r == '\r' || r == '\n' || r == 0 || (r < 0x20 && r != '\t') || r == 0x7f {
			return false
		}
	}
	return true
}

// ParseHeaders parses Netlify / Cloudflare Pages style _headers content.
func ParseHeaders(data []byte) ([]HeaderRule, error) {
	if len(data) > MaxRuleFileBytes {
		return nil, fmt.Errorf("file exceeds %d KiB", MaxRuleFileBytes>>10)
	}
	var out []HeaderRule
	var cur *HeaderRule
	sc := bufio.NewScanner(bytes.NewReader(data))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indented := len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t')
		if !indented {
			if err := validateRulePattern(trimmed, true); err != nil {
				return nil, fmt.Errorf("line %d: invalid path %q: %w", lineNo, trimmed, err)
			}
			out = append(out, HeaderRule{Path: trimmed, Headers: map[string]string{}})
			if len(out) > MaxHeaderGroups {
				return nil, fmt.Errorf("exceeds maximum of %d header rule groups", MaxHeaderGroups)
			}
			cur = &out[len(out)-1]
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("line %d: header before any path pattern", lineNo)
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			return nil, fmt.Errorf("line %d: expected 'Header-Name: value'", lineNo)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !validHeaderName(k) {
			return nil, fmt.Errorf("line %d: invalid header name %q", lineNo, k)
		}
		if DeniedHeader(k) {
			return nil, fmt.Errorf("line %d: header %q is not allowed", lineNo, k)
		}
		if !validHeaderValue(v) {
			return nil, fmt.Errorf("line %d: invalid value for header %q", lineNo, k)
		}
		cur.Headers[http.CanonicalHeaderKey(k)] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// Drop empty groups or reject them? Reject empty groups so typos aren't silently ignored.
	for i := range out {
		if len(out[i].Headers) == 0 {
			return nil, fmt.Errorf("header group %d (%s) has no headers", i+1, out[i].Path)
		}
		out[i].compile()
	}
	return out, nil
}

// CompileHeaders validates declarative header rules from service config / berth.json.
func CompileHeaders(in []core.StaticHeader) ([]HeaderRule, error) {
	if len(in) > MaxHeaderGroups {
		return nil, fmt.Errorf("exceeds maximum of %d header rule groups", MaxHeaderGroups)
	}
	out := make([]HeaderRule, 0, len(in))
	for i, g := range in {
		p := strings.TrimSpace(g.Path)
		if err := validateRulePattern(p, true); err != nil {
			return nil, fmt.Errorf("header group %d: invalid path %q: %w", i, g.Path, err)
		}
		if len(g.Headers) == 0 {
			return nil, fmt.Errorf("header group %d (%s): must specify at least one header", i, p)
		}
		hdrs := make(map[string]string, len(g.Headers))
		for k, v := range g.Headers {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if !validHeaderName(k) {
				return nil, fmt.Errorf("header group %d: invalid header name %q", i, k)
			}
			if DeniedHeader(k) {
				return nil, fmt.Errorf("header group %d: header %q is not allowed", i, k)
			}
			if !validHeaderValue(v) {
				return nil, fmt.Errorf("header group %d: invalid value for header %q", i, k)
			}
			hdrs[http.CanonicalHeaderKey(k)] = v
		}
		hr := HeaderRule{Path: p, Headers: hdrs}
		hr.compile()
		out = append(out, hr)
	}
	return out, nil
}

// ApplyHeaders writes matching compiled header rules onto h, enforcing DeniedHeader defense-in-depth.
func ApplyHeaders(rules []HeaderRule, reqPath string, h http.Header) {
	if len(rules) == 0 {
		return
	}
	reqTrimmed := strings.TrimPrefix(reqPath, "/")
	var segBuf [16]string
	var reqSegs []string
	segsReady := false
	getSegs := func() []string {
		if !segsReady {
			reqSegs = splitPathInto(reqTrimmed, segBuf[:0])
			segsReady = true
		}
		return reqSegs
	}
	var paramBuf [8]paramKV
	for i := range rules {
		r := &rules[i]
		if r.compiled != nil {
			if _, _, ok := matchCompiled(&r.compiled.pat, reqPath, reqTrimmed, getSegs, paramBuf[:0]); !ok {
				continue
			}
			for _, kv := range r.compiled.headers {
				h[kv.k] = []string{kv.v}
			}
			continue
		}
		cp := compilePattern(r.Path, true)
		if _, _, ok := matchCompiled(&cp, reqPath, reqTrimmed, getSegs, paramBuf[:0]); !ok {
			continue
		}
		for k, v := range r.Headers {
			if DeniedHeader(k) || !validHeaderName(k) || !validHeaderValue(v) {
				continue
			}
			h.Set(k, v)
		}
	}
}
