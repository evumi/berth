package edge

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"strings"

	"github.com/evumi/berth/internal/core"
)

type reqClientIPKey struct{}

// reqClientIPCache memoizes parsed peer/forwarded vantage and policy lookups for the lifetime
// of one HTTP request so traffic, attack mode, WAF, MoE, geo, and proxy headers do not re-parse
// RemoteAddr, X-Forwarded-For, and CIDR tables repeatedly.
type reqClientIPCache struct {
	vantageDone bool
	rawValid    bool
	raw         netip.Addr
	peer        netip.Addr
	chain       string
	final       bool

	edgeDone   bool
	edgePolicy *clientPolicy
	edgeAddr   netip.Addr
	edgeCF     bool
	edgeOK     bool

	lastDone   bool
	lastPolicy *clientPolicy
	lastAddr   netip.Addr
	lastCF     bool
	lastStr    string

	// latency is the request's latency record (edgeLatencyTracker.track). It rides on this
	// struct so that tracking costs a proxied request no context value of its own.
	latency *latencyRequest

	// gateway is the visitor's address as the service's own gateway signed it (gateway.go). When
	// valid it is the client's address whatever the policy is.
	gateway netip.Addr
}

func clientIPCacheOf(r *http.Request) *reqClientIPCache {
	if st := reqStateOf(r); st != nil {
		return &st.ipCache
	}
	c, _ := r.Context().Value(reqClientIPKey{}).(*reqClientIPCache)
	return c
}

func invalidateClientIPCache(r *http.Request) {
	if cache := clientIPCacheOf(r); cache != nil {
		cache.edgeDone = false
		cache.edgePolicy = nil
		cache.lastDone = false
		cache.lastPolicy = nil
		cache.lastStr = ""
	}
}

func withClientIPCache(r *http.Request) *http.Request {
	if clientIPCacheOf(r) != nil {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), reqClientIPKey{}, &reqClientIPCache{}))
}

func cachedVantage(r *http.Request, cache *reqClientIPCache) (raw, peer netip.Addr, chain string, final, ok bool) {
	if cache != nil && cache.vantageDone {
		return cache.raw, cache.peer, cache.chain, cache.final, cache.rawValid
	}
	raw, ok = remoteAddr(r)
	if ok {
		peer, chain, final = vantage(r, raw)
	}
	if cache != nil {
		cache.vantageDone = true
		cache.rawValid = ok
		cache.raw = raw
		cache.peer = peer
		cache.chain = chain
		cache.final = final
	}
	return raw, peer, chain, final, ok
}

// These are Cloudflare's published IPv4 and IPv6 proxy ranges; keep in sync with
// the panel's built-in ranges when Cloudflare publishes changes.
var cloudflareClientIP = core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13", "104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22", "2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}}

// clientPolicy is a core.WAFClientIP with its trusted CIDRs parsed once, when the profile or
// platform policy is decoded, instead of on every request. An entry that does not parse is
// skipped, exactly as it was when each request parsed the strings itself (Validate already
// rejects such a list upstream; this is the second line).
type clientPolicy struct {
	mode string
	// cidrs is how many entries the configuration listed, parsed or not: the Cloudflare
	// override in clientIP keys on "the panel sent a list", not on how many entries parsed.
	cidrs   int
	trusted []netip.Prefix
	// key is the (canonical) request header that carries the client address; xff is true when
	// that header is a forwarded chain whose hops are walked from the right.
	key string
	xff bool
}

func newClientPolicy(c core.WAFClientIP) clientPolicy {
	p := clientPolicy{mode: c.Mode, cidrs: len(c.TrustedCIDRs)}
	if len(c.TrustedCIDRs) > 0 {
		p.trusted = make([]netip.Prefix, 0, len(c.TrustedCIDRs))
		for _, s := range c.TrustedCIDRs {
			if pf, err := netip.ParsePrefix(s); err == nil {
				p.trusted = append(p.trusted, pf)
			}
		}
	}
	header := c.Header
	if c.Mode == "cloudflare" {
		header = "CF-Connecting-IP"
	}
	p.xff = header == "X-Forwarded-For"
	p.key = textproto.CanonicalMIMEHeaderKey(header)
	return p
}

var (
	directPolicy     = newClientPolicy(core.WAFClientIP{Mode: "direct"})
	cloudflarePolicy = newClientPolicy(cloudflareClientIP)
)

func (p *clientPolicy) trusts(a netip.Addr) bool {
	for i := range p.trusted {
		if p.trusted[i].Contains(a) {
			return true
		}
	}
	return false
}

// remoteAddr is the request's network peer exactly as parsed from RemoteAddr (not unmapped).
func remoteAddr(r *http.Request) (netip.Addr, bool) {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	a, err := netip.ParseAddr(remote)
	return a, err == nil
}

// xForwardedFor is the first X-Forwarded-For value; the key is already canonical, so this is
// Header.Get without the key canonicalisation.
func xForwardedFor(h http.Header) string {
	if v := h["X-Forwarded-For"]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// lastHop is the rightmost element of a comma separated chain (what Split's last element is).
func lastHop(chain string) string {
	if i := strings.LastIndexByte(chain, ','); i >= 0 {
		return chain[i+1:]
	}
	return chain
}

// vantage is the address the edge sees before any policy applies: the network peer, or, when
// that is the node-local Traefik, the last hop of its forwarded chain. final means the answer
// is settled (a direct external caller, or a loopback peer with an unusable chain); the policy
// then decides nothing.
func vantage(r *http.Request, raw netip.Addr) (peer netip.Addr, chain string, final bool) {
	peer = raw.Unmap()
	// Only the node-local Traefik may supply the chain. Never trust an external caller of edge.
	if !peer.IsLoopback() {
		return peer, "", true
	}
	chain = xForwardedFor(r.Header)
	if a, e := netip.ParseAddr(strings.TrimSpace(lastHop(chain))); e == nil {
		return a.Unmap(), chain, false
	}
	return peer, chain, true
}

// pick applies the policy to a vantage that is not final. cf reports a verified Cloudflare
// peer's header was used.
func pick(r *http.Request, peer netip.Addr, chain string, p *clientPolicy) (client netip.Addr, cf bool) {
	if p.mode == "direct" || !p.trusts(peer) {
		return peer, false
	}
	if p.xff {
		// Walk the chain right to left: the first hop that is not itself trusted is the visitor.
		for rest := chain; ; {
			elem := rest
			i := strings.LastIndexByte(rest, ',')
			if i >= 0 {
				elem = rest[i+1:]
			}
			a, e := netip.ParseAddr(strings.TrimSpace(elem))
			if e != nil {
				return peer, false
			}
			a = a.Unmap()
			if !p.trusts(a) {
				return a, false
			}
			if i < 0 {
				return peer, false
			}
			rest = rest[:i]
		}
	}
	v := r.Header[p.key]
	if len(v) != 1 {
		return peer, false
	}
	if a, e := netip.ParseAddr(strings.TrimSpace(v[0])); e == nil {
		return a.Unmap(), p.mode == "cloudflare"
	}
	return peer, false
}

// resolveAddr is the client address under p and whether it came from a verified Cloudflare
// peer. The address is invalid when the request's peer address does not parse.
func resolveAddr(r *http.Request, p *clientPolicy) (netip.Addr, bool) {
	cache := clientIPCacheOf(r)
	if cache != nil && cache.gateway.IsValid() {
		return cache.gateway, false
	}
	if cache != nil && cache.lastDone && cache.lastPolicy == p {
		return cache.lastAddr, cache.lastCF
	}
	_, peer, chain, final, ok := cachedVantage(r, cache)
	if !ok {
		if cache != nil {
			cache.lastDone, cache.lastPolicy, cache.lastAddr, cache.lastCF, cache.lastStr = true, p, netip.Addr{}, false, ""
		}
		return netip.Addr{}, false
	}
	var addr netip.Addr
	var cf bool
	if final {
		addr, cf = peer, false
	} else {
		addr, cf = pick(r, peer, chain, p)
	}
	if cache != nil {
		cache.lastDone, cache.lastPolicy, cache.lastAddr, cache.lastCF, cache.lastStr = true, p, addr, cf, ""
	}
	return addr, cf
}

// resolveClientIP is resolveAddr as text; "" when the peer address is unusable.
func resolveClientIP(r *http.Request, p *clientPolicy) (string, bool) {
	cache := clientIPCacheOf(r)
	if cache != nil && cache.gateway.IsValid() {
		return cache.gateway.String(), false
	}
	if cache != nil && cache.lastDone && cache.lastPolicy == p {
		if !cache.lastAddr.IsValid() {
			return "", false
		}
		if cache.lastStr == "" {
			cache.lastStr = cache.lastAddr.String()
		}
		return cache.lastStr, cache.lastCF
	}
	a, cf := resolveAddr(r, p)
	if !a.IsValid() {
		return "", false
	}
	s := a.String()
	if cache != nil && cache.lastDone && cache.lastPolicy == p {
		cache.lastStr = s
	}
	return s, cf
}
