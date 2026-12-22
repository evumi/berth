package auth

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// MaxEmailLen is the longest email address accepted anywhere (RFC 5321 path limit). Longer
// login emails are refused before they reach the limiter.
const MaxEmailLen = 254

// Login limits.
//
// Clients are keyed by address block, not by address: an IPv4 client by its /32, an IPv6 client
// by its /64 (one subscriber's allocation; rotating addresses inside it buys nothing). A
// (client, email) pair gets loginFree attempts, then has to wait 1s, 2s, 4s, ... (up to
// loginMaxBackoff) between attempts; the pair is forgotten after loginForget without attempts
// or on a successful login. Every client has a cap across all emails (loginIPCap), and every
// wider block (IPv4 /24, IPv6 /48) a higher one (loginSubnetCap).
//
// Every email has a cap across all clients (loginEmailCap per loginCapWindow). Once it is
// reached the email is throttled for the rest of the window: a client must wait
// loginThrottleWait before its first attempt, then twice as long before each following one
// (up to loginMaxBackoff). So an attacker rotating clients gets a handful of guesses per
// client and window, while the owner from a fresh browser waits at most loginThrottleWait.
// A browser that logged in to the account before carries a signed known-device cookie
// (device.go) and is exempt from the per-email cap; it is still subject to its pair backoff.
const (
	loginFree         = 10
	loginMaxBackoff   = 15 * time.Minute
	loginForget       = 15 * time.Minute
	loginEmailCap     = 100
	loginIPCap        = 300
	loginSubnetCap    = 1000
	loginCapWindow    = 15 * time.Minute
	loginThrottleWait = 30 * time.Second
	// DefaultMaxKeys bounds each of the limiter's tables.
	DefaultMaxKeys = 50000
)

type key [sha256.Size]byte

func hashKey(parts ...string) key {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	var k key
	copy(k[:], h.Sum(nil))
	return k
}

type pairState struct {
	n    int       // attempts since the pair was last forgotten
	last time.Time // last attempt (or the first refused one)
	slow int       // attempts made while the email was throttled
	next time.Time // while the email is throttled: earliest next attempt
}

type capWindow struct {
	start time.Time
	n     int
}

// Limiter rate-limits by key. Keys are stored as SHA-256 hashes and every table is bounded,
// so arbitrary client input cannot grow memory. NewLimiter gives a plain sliding window per
// key (Allow); NewLoginLimiter adds login backoff (AllowLogin, LoginSucceeded).
type Limiter struct {
	limit   int
	window  time.Duration
	now     func() time.Time
	maxKeys int

	mu      sync.Mutex
	trusted []netip.Prefix
	// trustedFn adds peers the panel resolves at request time (its own ingress nodes).
	trustedFn func() []netip.Prefix
	hits      map[key][]time.Time
	pairs     map[key]*pairState
	emails    map[key]*capWindow
	ips       map[key]*capWindow
	subnets   map[key]*capWindow
	ops       int
}

// NewLimiter allows limit events per key per window. now may be nil.
func NewLimiter(limit int, window time.Duration, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		limit: limit, window: window, now: now, maxKeys: DefaultMaxKeys,
		trusted: DefaultTrustedProxies(),
		hits:    map[key][]time.Time{}, pairs: map[key]*pairState{},
		emails: map[key]*capWindow{}, ips: map[key]*capWindow{}, subnets: map[key]*capWindow{},
	}
}

// NewLoginLimiter is the login limiter (see the login constants).
func NewLoginLimiter(now func() time.Time) *Limiter { return NewLimiter(loginFree, time.Minute, now) }

// DefaultTrustedProxies are the peers whose X-Forwarded-For is believed: loopback, where
// Traefik (host network, same host) connects from.
func DefaultTrustedProxies() []netip.Prefix {
	return []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
}

// ParseTrustedProxies reads the --trusted-proxy value: a comma-separated list of CIDRs or bare
// addresses (a /32 or /128). Loopback is always included, because Traefik on the panel host
// connects from there; "" is loopback only and "none" (alone) trusts no proxy at all.
// IPv4-mapped IPv6 prefixes (::ffff:10.0.0.0/104) are stored as their IPv4 form, which is how
// peers are compared.
func ParseTrustedProxies(v string) ([]netip.Prefix, error) {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "none") {
		return []netip.Prefix{}, nil
	}
	out := DefaultTrustedProxies()
	for f := range strings.SplitSeq(v, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if strings.EqualFold(f, "none") {
			return nil, fmt.Errorf("%q: none cannot be combined with other entries", v)
		}
		var p netip.Prefix
		if strings.Contains(f, "/") {
			var err error
			if p, err = netip.ParsePrefix(f); err != nil {
				return nil, err
			}
		} else {
			a, err := netip.ParseAddr(f)
			if err != nil {
				return nil, err
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Addr().Zone() != "" {
			return nil, fmt.Errorf("%q: zones are not allowed", f)
		}
		if a := p.Addr(); a.Is4In6() {
			if p.Bits() < 96 {
				return nil, fmt.Errorf("%q: an IPv4-mapped prefix must be /96 or longer", f)
			}
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// SetTrustedProxies replaces the peers whose X-Forwarded-For is believed (use
// ParseTrustedProxies, which keeps loopback). Empty: none.
func (l *Limiter) SetTrustedProxies(p []netip.Prefix) {
	l.mu.Lock()
	l.trusted = append([]netip.Prefix(nil), p...)
	l.mu.Unlock()
}

// SetTrustedProxySource adds proxies resolved on every request, next to SetTrustedProxies:
// the panel's online ingress nodes, whose Traefik forwards panel requests from another host.
// Without it every client behind such a node shares that node's address. fn runs with the
// limiter locked and must not call back into it.
func (l *Limiter) SetTrustedProxySource(fn func() []netip.Prefix) {
	l.mu.Lock()
	l.trustedFn = fn
	l.mu.Unlock()
}

// SetMaxKeys bounds each table (tests).
func (l *Limiter) SetMaxKeys(n int) {
	l.mu.Lock()
	l.maxKeys = n
	l.mu.Unlock()
}

// Allow records an event for key and reports whether it is within the limit.
func (l *Limiter) Allow(k string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	l.maybeSweep(t)
	cut := t.Add(-l.window)
	hk := hashKey("allow", k)
	h := l.hits[hk]
	i := 0
	for i < len(h) && !h[i].After(cut) {
		i++
	}
	h = h[i:]
	if len(h) >= l.limit {
		l.hits[hk] = h
		return false
	}
	if _, ok := l.hits[hk]; !ok && len(l.hits) >= l.maxKeys {
		evictHits(l.hits, l.maxKeys, cut)
	}
	l.hits[hk] = append(h, t)
	return true
}

// NormalizeEmail is the form emails are keyed by.
func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// clientKeys maps a client address to the block it is keyed by (IPv4 /32, IPv6 /64) and the
// wider block of the secondary cap (IPv4 /24, IPv6 /48). Unparsable input keys as itself.
func clientKeys(ip string) (client, subnet string) {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip, ip
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String(), netip.PrefixFrom(a, 24).Masked().String()
	}
	return netip.PrefixFrom(a, 64).Masked().String(), netip.PrefixFrom(a, 48).Masked().String()
}

// ClientBlock is the block an address is limited as (IPv4 /32, IPv6 /64), for limits kept
// outside this package.
func ClientBlock(ip string) string {
	client, _ := clientKeys(ip)
	return client
}

// AllowLogin records a login attempt for (client, email) and reports whether it may go ahead,
// and if not, how long to wait. knownDevice is true when the request carries a valid
// known-device cookie for this email (VerifyDeviceToken). The caller refuses emails longer
// than MaxEmailLen first.
func (l *Limiter) AllowLogin(r *http.Request, email string, knownDevice bool) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	l.maybeSweep(t)
	client, subnet := clientKeys(l.clientIPLocked(r))
	e := NormalizeEmail(email)
	pk, ek := hashKey("pair", client, e), hashKey("email", e)
	ik, sk := hashKey("ip", client), hashKey("subnet", subnet)

	p := l.pairs[pk]
	if p != nil && t.Sub(p.last) > loginForget {
		*p = pairState{last: p.last}
	}
	var wait time.Duration
	deny := func(d time.Duration) { wait = max(wait, d) }
	if p != nil && p.n >= loginFree {
		b := min(time.Second<<min(p.n-loginFree, 20), loginMaxBackoff)
		if el := t.Sub(p.last); el < b {
			deny(b - el)
		}
	}
	ipw := window(l.ips, ik, t)
	if ipw != nil && ipw.n >= loginIPCap {
		deny(ipw.start.Add(loginCapWindow).Sub(t))
	}
	sw := window(l.subnets, sk, t)
	if sw != nil && sw.n >= loginSubnetCap {
		deny(sw.start.Add(loginCapWindow).Sub(t))
	}
	ew := window(l.emails, ek, t)
	throttled := !knownDevice && ew != nil && ew.n >= loginEmailCap
	if throttled {
		switch {
		case p == nil:
			// First sight of this client while the email is throttled: remember it and make it
			// wait. Retrying early does not move the deadline, so the wait is bounded.
			p = l.newPair(pk, t)
			p.next = t.Add(loginThrottleWait)
		case p.next.IsZero() || p.next.Before(ew.start):
			p.next = p.last.Add(loginThrottleWait)
		}
		if t.Before(p.next) {
			deny(p.next.Sub(t))
		}
	}
	if wait > 0 {
		return false, wait
	}

	if p == nil {
		p = l.newPair(pk, t)
	}
	p.n++
	p.last = t
	if throttled {
		p.slow++
		p.next = t.Add(min(loginThrottleWait<<min(p.slow, 20), loginMaxBackoff))
	}
	l.count(l.ips, ik, ipw, t)
	l.count(l.subnets, sk, sw, t)
	l.count(l.emails, ek, ew, t)
	return true, 0
}

func (l *Limiter) newPair(k key, t time.Time) *pairState {
	if len(l.pairs) >= l.maxKeys {
		evictPairs(l.pairs, l.maxKeys)
	}
	p := &pairState{last: t}
	l.pairs[k] = p
	return p
}

// LoginSucceeded forgets the backoff of (client, email).
func (l *Limiter) LoginSucceeded(r *http.Request, email string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	client, _ := clientKeys(l.clientIPLocked(r))
	delete(l.pairs, hashKey("pair", client, NormalizeEmail(email)))
}

// window returns the current fixed window of k, or nil when it expired or does not exist.
func window(m map[key]*capWindow, k key, t time.Time) *capWindow {
	w := m[k]
	if w == nil || t.Sub(w.start) >= loginCapWindow {
		return nil
	}
	return w
}

func (l *Limiter) count(m map[key]*capWindow, k key, w *capWindow, t time.Time) {
	if w == nil {
		if _, ok := m[k]; !ok && len(m) >= l.maxKeys {
			evictWindows(m, l.maxKeys, t)
		}
		w = &capWindow{start: t}
		m[k] = w
	}
	w.n++
}

func (l *Limiter) maybeSweep(t time.Time) {
	l.ops++
	if l.ops%1024 != 0 {
		return
	}
	cut := t.Add(-l.window)
	for k, v := range l.hits {
		if len(v) == 0 || !v[len(v)-1].After(cut) {
			delete(l.hits, k)
		}
	}
	for k, p := range l.pairs {
		if t.Sub(p.last) > loginForget {
			delete(l.pairs, k)
		}
	}
	for _, m := range []map[key]*capWindow{l.emails, l.ips, l.subnets} {
		for k, w := range m {
			if t.Sub(w.start) >= loginCapWindow {
				delete(m, k)
			}
		}
	}
}

// Eviction when a table is full: drop expired entries, then the least recently used until
// the table is at 90%. A client cannot evict its own fresh entry without making the table
// churn through max/10 newer ones first, which the per-IP cap prevents.
func evictPairs(m map[key]*pairState, max int) {
	type kv struct {
		k key
		t time.Time
	}
	all := make([]kv, 0, len(m))
	for k, p := range m {
		all = append(all, kv{k, p.last})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := 0; i < len(all) && len(m) >= max*9/10; i++ {
		delete(m, all[i].k)
	}
}

func evictWindows(m map[key]*capWindow, max int, t time.Time) {
	for k, w := range m {
		if t.Sub(w.start) >= loginCapWindow {
			delete(m, k)
		}
	}
	if len(m) < max {
		return
	}
	type kv struct {
		k key
		t time.Time
	}
	all := make([]kv, 0, len(m))
	for k, w := range m {
		all = append(all, kv{k, w.start})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := 0; i < len(all) && len(m) >= max*9/10; i++ {
		delete(m, all[i].k)
	}
}

func evictHits(m map[key][]time.Time, max int, cut time.Time) {
	for k, v := range m {
		if len(v) == 0 || !v[len(v)-1].After(cut) {
			delete(m, k)
		}
	}
	if len(m) < max {
		return
	}
	type kv struct {
		k key
		t time.Time
	}
	all := make([]kv, 0, len(m))
	for k, v := range m {
		all = append(all, kv{k, v[len(v)-1]})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := 0; i < len(all) && len(m) >= max*9/10; i++ {
		delete(m, all[i].k)
	}
}

// LoginKey builds a limiter key from the client IP (default trusted proxies) and the
// normalized email.
func LoginKey(r *http.Request, email string) string {
	return clientIP(r, DefaultTrustedProxies()) + "|" + NormalizeEmail(email)
}

// ClientIP is the client address of r with the default trusted proxies (loopback).
func ClientIP(r *http.Request) string { return clientIP(r, DefaultTrustedProxies()) }

// ClientIPResolver returns a request IP extractor honoring trusted proxies (plus an optional
// dynamic source such as online ingress nodes) for rate-limiting outside the login Limiter.
func ClientIPResolver(trusted []netip.Prefix, source func() []netip.Prefix) func(*http.Request) string {
	base := append([]netip.Prefix(nil), trusted...)
	return func(r *http.Request) string {
		t := base
		if source != nil {
			if extra := source(); len(extra) > 0 {
				t = append(append(make([]netip.Prefix, 0, len(t)+len(extra)), t...), extra...)
			}
		}
		return clientIP(r, t)
	}
}

func (l *Limiter) clientIPLocked(r *http.Request) string {
	trusted := l.trusted
	if l.trustedFn != nil {
		if extra := l.trustedFn(); len(extra) > 0 {
			trusted = append(append(make([]netip.Prefix, 0, len(trusted)+len(extra)), trusted...), extra...)
		}
	}
	return clientIP(r, trusted)
}

// clientIP is the connection's remote IP, unless that peer is a trusted proxy (Traefik on the
// same host): then the right-most X-Forwarded-For entry that is not itself a trusted proxy,
// i.e. the address the proxy saw. Entries further left are client supplied and ignored, so a
// client cannot pick its key; a direct client's X-Forwarded-For is ignored entirely.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !inPrefixes(peer.Unmap(), trusted) {
		return host
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for _, hop := range slices.Backward(hops) {
		a, err := netip.ParseAddr(strings.TrimSpace(hop))
		if err != nil {
			return host // malformed: do not guess
		}
		a = a.Unmap().WithZone("")
		if !inPrefixes(a, trusted) {
			return a.String()
		}
	}
	return host
}

func inPrefixes(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Client is the client block (IPv4 /32, IPv6 /64) r is limited as, with the limiter's trusted
// proxies. Other per-client limits (starting a passkey or SSO sign-in) key on it.
func (l *Limiter) Client(r *http.Request) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	client, _ := clientKeys(l.clientIPLocked(r))
	return client
}

// ClientAddr returns the exact client IP address of r using the limiter's trusted proxies.
func (l *Limiter) ClientAddr(r *http.Request) (netip.Addr, bool) {
	l.mu.Lock()
	ip := l.clientIPLocked(r)
	l.mu.Unlock()
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap().WithZone(""), true
}
