package edge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math/bits"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	powBase            = "berth_pow"
	powProbeBase       = "berth_pow_probe"
	powWasmPath        = "/_berth/pow.wasm"
	powVerifyPath      = "/_berth/pow/verify"
	powChallengeTTL    = 2 * time.Minute
	powProbeTTL        = 10 * time.Minute // outlives the challenge, so a late answer is "expired", not "no cookies"
	powMaxProfileBytes = 16 << 10
	powMaxVerifyBody   = 4 << 10
	powMaxUALen        = 512
	powMaxNonceLen     = 32
	powClearanceMax    = 24 * time.Hour // since the check was passed, however often it is renewed
	powAutoEngageTTL   = 10 * time.Minute
	powAutoWindowSecs  = 10
	powAutoMaxHosts    = 4096
)

// PoWStats reports Attack Mode PoW counters for node metrics and heartbeats.
type PoWStats struct {
	Issued            uint64
	Passed            uint64
	Failed            uint64
	BlockedNonBrowser uint64
	AutoTriggered     uint64
}

// PoWMetrics returns the cumulative Attack Mode PoW counters of this edge server.
func (s *Server) PoWMetrics() PoWStats {
	return PoWStats{
		Issued:            s.powIssued.Load(),
		Passed:            s.powPassed.Load(),
		Failed:            s.powFailed.Load(),
		BlockedNonBrowser: s.powBlockedNonBrowser.Load(),
		AutoTriggered:     s.powAutoTriggered.Load(),
	}
}

type powAutoHost struct {
	slots [powAutoWindowSecs]struct {
		sec   int64
		count int
	}
	engagedUntil time.Time
	lastSeen     time.Time
}

const (
	powAutoShards      = 32
	powAutoMaxPerShard = powAutoMaxHosts / powAutoShards
)

type powAutoShard struct {
	mu    sync.Mutex
	hosts map[string]*powAutoHost
}

type powAutoTracker struct {
	shards [powAutoShards]powAutoShard
}

func newPoWAutoTracker() *powAutoTracker {
	tr := &powAutoTracker{}
	for i := range tr.shards {
		tr.shards[i].hosts = map[string]*powAutoHost{}
	}
	return tr
}

func (tr *powAutoTracker) shardFor(host string) *powAutoShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	return &tr.shards[h.Sum32()%powAutoShards]
}

// observe records one incoming request for host against thresholdRPS and returns (active, newlyTriggered).
// Traffic continues to be tallied while engaged so sustained floods seamlessly re-arm engagedUntil
// without dropping protection at the 10-minute boundary.
func (tr *powAutoTracker) observe(host string, thresholdRPS int, now time.Time) (active bool, newlyTriggered bool) {
	if tr == nil || thresholdRPS <= 0 {
		return false, false
	}
	sh := tr.shardFor(host)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	st := sh.hosts[host]
	if st == nil {
		if len(sh.hosts) >= powAutoMaxPerShard {
			for k, v := range sh.hosts {
				if now.After(v.engagedUntil) && now.Sub(v.lastSeen) > 2*time.Minute {
					delete(sh.hosts, k)
				}
			}
		}
		if len(sh.hosts) >= powAutoMaxPerShard {
			return false, false
		}
		st = &powAutoHost{}
		sh.hosts[host] = st
	}
	st.lastSeen = now
	wasEngaged := now.Before(st.engagedUntil)

	sec := now.Unix()
	idx := int(((sec % powAutoWindowSecs) + powAutoWindowSecs) % powAutoWindowSecs)
	if st.slots[idx].sec != sec {
		st.slots[idx].sec = sec
		st.slots[idx].count = 0
	}
	st.slots[idx].count++
	curSec := st.slots[idx].count
	total := 0
	cutoff := sec - powAutoWindowSecs + 1
	for i := range st.slots {
		if st.slots[i].sec >= cutoff && st.slots[i].sec <= sec {
			total += st.slots[i].count
		}
	}
	above := curSec >= thresholdRPS || total >= thresholdRPS*powAutoWindowSecs
	if above {
		if !wasEngaged {
			st.engagedUntil = now.Add(powAutoEngageTTL)
			return true, true
		}
		// Seamlessly re-arm while still under sustained flood without double-counting triggers.
		if st.engagedUntil.Sub(now) < powAutoEngageTTL/2 {
			st.engagedUntil = now.Add(powAutoEngageTTL)
		}
		return true, false
	}
	return wasEngaged, false
}

func decodeAttackMode(raw []byte) (*core.AttackModeProfile, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > powMaxProfileBytes {
		return nil, fmt.Errorf("attack mode profile too large (%d bytes)", len(raw))
	}
	var p core.AttackModeProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if !p.V2 || p.Adaptive != core.AttackModeAdaptiveObserve && p.Adaptive != core.AttackModeAdaptiveOn {
		p.Adaptive = "" // also what only a newer panel knows
	}
	if !p.Enabled && p.AutoTriggerRPS <= 0 && p.Adaptive == "" {
		return nil, nil
	}
	if p.AutoTriggerRPS != 0 && (p.AutoTriggerRPS < core.AttackModeMinAutoTriggerRPS || p.AutoTriggerRPS > core.AttackModeMaxAutoTriggerRPS) {
		return nil, fmt.Errorf("attack mode auto_trigger_rps %d out of range", p.AutoTriggerRPS)
	}
	if p.Difficulty == 0 {
		p.Difficulty = core.AttackModeDefaultDifficulty
	}
	if p.Difficulty < core.AttackModeMinDifficulty || p.Difficulty > core.AttackModeMaxDifficulty {
		return nil, fmt.Errorf("attack mode difficulty %d out of range", p.Difficulty)
	}
	if p.TTLSeconds == 0 {
		p.TTLSeconds = core.AttackModeDefaultTTLMinutes * 60
	}
	minTTL := core.AttackModeMinTTLMinutes * 60
	maxTTL := core.AttackModeMaxTTLMinutes * 60
	if p.TTLSeconds < minTTL || p.TTLSeconds > maxTTL {
		return nil, fmt.Errorf("attack mode ttl %d out of range", p.TTLSeconds)
	}
	if len(p.BypassPaths) > core.AttackModeMaxBypassPaths {
		return nil, fmt.Errorf("attack mode bypass_paths exceeds %d", core.AttackModeMaxBypassPaths)
	}
	for _, bp := range p.BypassPaths {
		if !strings.HasPrefix(bp, "/") || bp == "/" || len(bp) > core.AttackModeMaxPathLen ||
			strings.ContainsAny(bp, "\r\n\x00\\*?") || strings.Contains(bp, "..") {
			return nil, fmt.Errorf("invalid attack mode bypass path %q", bp)
		}
	}
	return &p, nil
}

var errPoWExpired = errors.New("challenge expired")

func powBindingHash(host, clientIP, ua string) string {
	if len(ua) > powMaxUALen {
		ua = ua[:powMaxUALen]
	}
	h := sha256.New()
	h.Write([]byte("berth-pow-bind\x00"))
	h.Write([]byte(host))
	h.Write([]byte{0})
	h.Write([]byte(clientIP))
	h.Write([]byte{0})
	h.Write([]byte(ua))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:8])
}

// powBinds ties a token to the visitor. The first is for new tokens, all of them are accepted: what
// binds to a whole IPv6 address is from before every ingress node understood the other. A device
// changes its address within its /64 all the time, and detection takes a /64 for one client too.
func powBinds(host, clientIP, ua string, v2 bool) []string {
	a, err := netip.ParseAddr(clientIP)
	if err == nil {
		clientIP = a.Unmap().String()
	}
	whole := powBindingHash(host, clientIP, ua)
	if err != nil || !a.Unmap().Is6() {
		return []string{whole}
	}
	net := powBindingHash(host, core.WAFBanPrefix(a).String(), ua)
	if v2 {
		return []string{net, whole}
	}
	return []string{whole, net}
}

func powBound(got string, binds []string) bool {
	ok := 0
	for _, b := range binds {
		ok |= subtle.ConstantTimeCompare([]byte(got), []byte(b))
	}
	return ok == 1
}

func powSign(payload string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	sig := mac.Sum(nil)[:16]
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func powVerifyToken(tok string, keys [][]byte) (string, bool) {
	if tok == "" || len(tok) > 512 || len(keys) == 0 {
		return "", false
	}
	pB64, sB64, ok := strings.Cut(tok, ".")
	if !ok || pB64 == "" || sB64 == "" || strings.ContainsRune(sB64, '.') {
		return "", false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(pB64)
	if err != nil {
		return "", false
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(sB64)
	if err != nil || len(sigBytes) != 16 {
		return "", false
	}
	for _, k := range keys {
		if len(k) == 0 {
			continue
		}
		mac := hmac.New(sha256.New, k)
		mac.Write(payloadBytes)
		expected := mac.Sum(nil)[:16]
		if subtle.ConstantTimeCompare(sigBytes, expected) == 1 {
			return string(payloadBytes), true
		}
	}
	return "", false
}

func leadingZeroBits(sum [sha256.Size]byte) int {
	n := 0
	for _, b := range sum {
		if b == 0 {
			n += 8
			continue
		}
		return n + bits.LeadingZeros8(b)
	}
	return n
}

func powPathExempt(r *http.Request, bypass []string) bool {
	if r == nil || r.URL == nil {
		return false
	}
	rawPath := r.URL.Path
	escPath := strings.ToLower(r.URL.EscapedPath())
	// Refuse exemption on any path carrying traversal, backslashes, path parameters, NUL, or
	// percent-encoded dot/slash/backslash sequences so /healthz/%2e%2e/admin never bypasses PoW.
	if strings.Contains(rawPath, "..") || strings.ContainsAny(rawPath, "\\;\x00") ||
		strings.Contains(escPath, "..") || strings.ContainsAny(escPath, "\\;\x00") ||
		strings.Contains(escPath, "%2e") || strings.Contains(escPath, "%2f") || strings.Contains(escPath, "%5c") {
		return false
	}
	clean := path.Clean(rawPath)
	if !strings.HasPrefix(clean, "/") {
		return false
	}
	if strings.HasPrefix(clean, "/.well-known/acme-challenge/") {
		return true
	}
	for _, p := range bypass {
		if p == "" || p == "/" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			if strings.HasPrefix(clean, p) || clean+"/" == p {
				return true
			}
		} else if clean == p || strings.HasPrefix(clean, p+"/") {
			return true
		}
	}
	return false
}

// powHealthCheck reports whether r is exactly the service's own health check, query included, so
// outside monitoring keeps working. Unlike bypass paths this needs no setting, so it covers nothing
// below the path and never the home page.
func powHealthCheck(r *http.Request, healthPath string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p, _, _ := strings.Cut(healthPath, "?")
	return p != "" && path.Clean(p) != "/" && r.URL.RequestURI() == healthPath
}

func (s *Server) powKeysOf(t *table) [][]byte {
	if t != nil && len(t.powKeys) > 0 {
		return t.powKeys
	}
	if len(s.localPowKey) > 0 {
		return [][]byte{s.localPowKey}
	}
	return nil
}

// powClearance is what a visitor got for passing the check.
type powClearance struct {
	expires, passed time.Time // passed is zero for the first format
	difficulty      int
}

func powReadClearance(tok string, keys [][]byte, now time.Time, binds []string) (powClearance, bool) {
	payload, ok := powVerifyToken(tok, keys)
	if !ok {
		return powClearance{}, false
	}
	// c:<expUnix>:<difficulty>:<bindHex>, or c2 with :<passedUnix> at the end.
	parts := strings.Split(payload, ":")
	if !(len(parts) == 4 && parts[0] == "c" || len(parts) == 5 && parts[0] == "c2") {
		return powClearance{}, false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || exp <= now.Unix() {
		return powClearance{}, false
	}
	c := powClearance{expires: time.Unix(exp, 0)}
	if c.difficulty, err = strconv.Atoi(parts[2]); err != nil {
		return powClearance{}, false
	}
	if len(parts) == 5 {
		passed, err := strconv.ParseInt(parts[4], 10, 64)
		if err != nil {
			return powClearance{}, false
		}
		c.passed = time.Unix(passed, 0)
	}
	return c, powBound(parts[3], binds)
}

// setPoWClearance sets the clearance cookie for ttl, but not beyond powClearanceMax after passed.
func setPoWClearance(w http.ResponseWriter, keys [][]byte, now, passed time.Time, ttl time.Duration, diff int, bind string, v2, secure bool) {
	if v2 {
		ttl = min(ttl, passed.Add(powClearanceMax).Sub(now))
	}
	payload := fmt.Sprintf("c:%d:%d:%s", now.Add(ttl).Unix(), diff, bind)
	if v2 {
		payload = fmt.Sprintf("c2:%d:%d:%s:%d", now.Add(ttl).Unix(), diff, bind, passed.Unix())
	}
	setCookie(w, powBase, powSign(payload, keys[0]), int(ttl.Seconds()), secure)
}

func (s *Server) issuePoWChallenge(keys [][]byte, now time.Time, diff int, bindHash string) string {
	var salt [8]byte
	_, _ = rand.Read(salt[:])
	exp := now.Add(powChallengeTTL).Unix()
	payload := fmt.Sprintf("q:%d:%d:%s:%s", exp, diff, bindHash, hex.EncodeToString(salt[:]))
	return powSign(payload, keys[0])
}

func (s *Server) verifyPoWChallenge(tok string, keys [][]byte, now time.Time, binds []string) (int, error) {
	payload, ok := powVerifyToken(tok, keys)
	if !ok {
		return 0, errors.New("invalid challenge signature")
	}
	// Format: q:<expUnix>:<difficulty>:<bindHex>:<saltHex>
	parts := strings.Split(payload, ":")
	if len(parts) != 5 || parts[0] != "q" {
		return 0, errors.New("malformed challenge")
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, errors.New("malformed challenge")
	}
	if exp <= now.Unix() {
		return 0, errPoWExpired
	}
	diff, err := strconv.Atoi(parts[2])
	if err != nil || diff < core.AttackModeMinDifficulty || diff > core.AttackModeMaxDifficulty {
		return 0, errors.New("challenge difficulty insufficient")
	}
	if !powBound(parts[3], binds) {
		return 0, errors.New("challenge binding mismatch")
	}
	return diff, nil
}

func validPoWNonce(s string) bool {
	if len(s) == 0 || len(s) > powMaxNonceLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// checkAttackMode asks a visitor to pass the browser check where the environment's setting calls for
// it, before the WAF and the application. Returns true if the request is cleared to continue.
func (s *Server) checkAttackMode(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool, rid string) bool {
	if e == nil || e.attackMode == nil {
		return true
	}
	now, am := s.cfg.Now(), e.attackMode
	everyone := am.Enabled
	if !everyone && am.AutoTriggerRPS > 0 {
		active, triggered := s.powAuto.observe(host, am.AutoTriggerRPS, now)
		if triggered {
			s.powAutoTriggered.Add(1)
			s.log.Warn("edge: attack mode auto-triggered by request spike", "host", host, "threshold_rps", am.AutoTriggerRPS)
		}
		everyone = active
	}
	if !everyone && am.Adaptive == "" {
		return true
	}
	if powPathExempt(r, am.BypassPaths) || powHealthCheck(r, e.cfg.GetHealthPath()) || powPreflight(r) {
		return true
	}
	page := wantsHTML(r)
	if page {
		e.checks.add(checkPages)
		// Without detection nobody could have been asked, which says nothing about "on".
		if !everyone && am.Adaptive == core.AttackModeAdaptiveObserve && e.detect != nil {
			e.checks.add(checkObserved)
		}
	}
	// Only a request that detection judges has a standing: not the exempt paths, addresses that
	// stand for many people, or a host that is waking up.
	need, would := 0, 0
	var det *detRequest
	if st := reqStateOf(r); st != nil && st.det.h != nil {
		det = &st.det
	}
	if am.Adaptive != "" && !am.Enabled && det != nil {
		graded := gradedDifficulty(s.detect.standing(det.h, det.client), am.Difficulty, page)
		if am.Adaptive == core.AttackModeAdaptiveOn {
			need = graded
		} else {
			would = graded
		}
	}
	if everyone {
		need = max(need, am.Difficulty)
	}
	if need == 0 && would == 0 {
		return true
	}
	keys := s.powKeysOf(t)
	if len(keys) == 0 {
		return true
	}
	enough := need // what is only counted must not ask anyone again
	if need == 0 {
		enough = would
	}
	clientIP, _ := resolveClientIP(r, e.clientPolicy())
	binds := powBinds(host, clientIP, r.UserAgent(), am.V2)
	if tok := cookie(r, powBase, secure); tok != "" {
		if c, ok := powReadClearance(tok, keys, now, binds); ok && c.difficulty >= enough {
			ttl := time.Duration(am.TTLSeconds) * time.Second
			if am.V2 && !c.passed.IsZero() && c.expires.Sub(now) < ttl/2 && c.expires.Before(c.passed.Add(powClearanceMax)) && renewable(r) {
				setPoWClearance(w, keys, now, c.passed, ttl, c.difficulty, binds[0], true, secure)
			}
			return true
		}
	}
	if need == 0 {
		switch {
		case !page:
			e.checks.add(checkWouldRefuse)
		case powLight(would, am):
			e.checks.add(checkWouldLight)
		default:
			e.checks.add(checkWouldFull)
		}
		return true
	}
	if det != nil && !everyone {
		det.graded = true
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Berth-Challenge", "pow")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	if !page {
		s.powBlockedNonBrowser.Add(1)
		e.checks.add(checkRefused)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"error":"proof_of_work_required","message":"Browser verification required by Attack Mode"}`))
		}
		return false
	}
	if det != nil && s.detect.pageTurnedAway(det.h, det.client) {
		e.checks.add(checkRefused)
		w.Header().Set("Retry-After", strconv.Itoa(60-int(now.Unix()%60)))
		refuse(w, r, &pageRateLimited, rid)
		return false
	}
	s.powIssued.Add(1)
	if powLight(need, am) {
		e.checks.add(checkLight)
	} else {
		e.checks.add(checkFull)
	}
	setCookie(w, powProbeBase, "1", int(powProbeTTL.Seconds()), secure)
	writePoWChallengePage(w, r, host, s.issuePoWChallenge(keys, now, need, binds[0]), need, rid)
	return false
}

// powLight tells a light check from the configured one. Where both are as hard there is no light one.
func powLight(diff int, am *core.AttackModeProfile) bool {
	return diff == powLightDifficulty && diff < am.Difficulty
}

// powPreflight: a browser sends a CORS preflight without cookies, so it could never pass.
func powPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != ""
}

func (s *Server) servePoWWasm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	data := powWasmBytes()
	w.Header().Set("Content-Type", "application/wasm")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) servePoWVerify(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method_not_allowed"}`))
		return
	}
	now := s.cfg.Now()
	// Whether this node is engaged does not matter: each node counts its own traffic, so the page may
	// come from another one. The signature, checked below, shows that an ingress node asked for it.
	if e == nil || e.attackMode == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"attack_mode_disabled"}`))
		return
	}
	if !sameOrigin(r, secure) {
		s.powFailed.Add(1)
		e.checks.add(checkFailed)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"cross_origin_refused"}`))
		return
	}
	var req struct {
		Challenge string `json:"challenge"`
		Nonce     string `json:"nonce"`
		Probe     bool   `json:"probe"` // the page came with a probe cookie; pages of older agents do not
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, powMaxVerifyBody))
	if err := dec.Decode(&req); err != nil {
		s.powFailed.Add(1)
		e.checks.add(checkFailed)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_json"}`))
		return
	}
	if !validPoWNonce(req.Nonce) {
		s.powFailed.Add(1)
		e.checks.add(checkFailed)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"invalid_nonce"}`))
		return
	}
	keys := s.powKeysOf(t)
	if len(keys) == 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"pow_unavailable"}`))
		return
	}
	clientIP, _ := resolveClientIP(r, e.clientPolicy())
	// A challenge is as hard as its issuer wanted it, and the clearance says how hard it was. Whether
	// that is enough is for the next request to decide.
	binds := powBinds(host, clientIP, r.UserAgent(), e.attackMode.V2)
	diff, err := s.verifyPoWChallenge(req.Challenge, keys, now, binds)
	if err != nil {
		s.powFailed.Add(1)
		e.checks.add(checkFailed)
		w.WriteHeader(http.StatusForbidden)
		if errors.Is(err, errPoWExpired) {
			_, _ = w.Write([]byte(`{"error":"challenge_expired"}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":"invalid_challenge"}`))
		return
	}
	sum := sha256.Sum256([]byte(req.Challenge + ":" + req.Nonce))
	if leadingZeroBits(sum) < diff {
		s.powFailed.Add(1)
		e.checks.add(checkFailed)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"insufficient_work"}`))
		return
	}
	// Without cookies the clearance would be dropped and the reload would end up on the page again.
	// This only picks the message: leaving probe out gains nothing.
	if req.Probe && cookie(r, powProbeBase, secure) == "" && cookie(r, powBase, secure) == "" {
		s.powFailed.Add(1)
		e.checks.add(checkFailed)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"cookies_blocked"}`))
		return
	}
	s.powPassed.Add(1)
	if powLight(diff, e.attackMode) {
		e.checks.add(checkPassedLight)
	} else {
		e.checks.add(checkPassedFull)
	}
	ttl := e.attackMode.TTLSeconds
	if ttl <= 0 {
		ttl = core.AttackModeDefaultTTLMinutes * 60
	}
	setPoWClearance(w, keys, now, now, time.Duration(ttl)*time.Second, diff, binds[0], e.attackMode.V2, secure)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}
