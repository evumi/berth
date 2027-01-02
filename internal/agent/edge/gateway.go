package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Trusted gateways (docs/WAF.md "Trusted gateway"): a proxy of the customer's own signs the
// address of the visitor it speaks for. Nothing else makes this node believe an address in a
// header that did not come from Cloudflare or a configured proxy.

const (
	gatewayVerified = iota
	gatewayMalformed
	gatewayUnknownKey
	gatewayStale
	gatewayBadSignature
	gatewayReplayed
	gatewayFull
	gatewayResults
)

var gatewayResultNames = [gatewayResults]string{"verified", "malformed", "unknown_key", "stale", "bad_signature", "replayed", "full"}

const (
	// gatewayNonceMax is how many nonces a node remembers; only correctly signed requests get
	// one. Beyond it a request is served for the visitor it names, and not judged.
	gatewayNonceMax = 1_000_000
	// gatewayNonceKeyMax is one key's share: one busy service leaves room for the others.
	gatewayNonceKeyMax = 300_000
)

// hostGateway is a host's keys by ID.
type hostGateway struct{ keys map[string][]byte }

func decodeGateway(raw []byte) (*hostGateway, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var p core.WAFGatewayProfile
	if len(raw) > 4096 || json.Unmarshal(raw, &p) != nil || len(p.Keys) > core.WAFMaxGatewayKeys {
		return nil, errors.New("malformed gateway keys")
	}
	g := &hostGateway{keys: map[string][]byte{}}
	for _, k := range p.Keys {
		if k.ID == "" || len(k.Secret) < 32 {
			return nil, errors.New("malformed gateway key")
		}
		g.keys[k.ID] = []byte(k.Secret)
	}
	return g, nil
}

// gatewayNonces remembers the nonces of the last minutes in two generations: a generation is as
// long as a signature can be replayed, so dropping the older one forgets nothing that matters.
type gatewayNonces struct {
	mu       sync.Mutex
	seed     maphash.Seed
	start    int64 // what was signed before may have been seen by the process before this one
	turned   time.Time
	cur, old map[uint64]struct{}
	perKey   map[string]int // in both generations
	curKeys  map[string]int
	results  [gatewayResults]atomic.Uint64
}

func (n *gatewayNonces) init(now time.Time) {
	n.seed, n.start, n.turned = maphash.MakeSeed(), now.Unix(), now
	n.cur, n.old = map[uint64]struct{}{}, map[uint64]struct{}{}
	n.perKey, n.curKeys = map[string]int{}, map[string]int{}
}

// claim reports whether the nonce is new.
func (n *gatewayNonces) claim(key, nonce string, now time.Time) int {
	h := maphash.String(n.seed, key+"\n"+nonce)
	n.mu.Lock()
	defer n.mu.Unlock()
	// Requests get here a little out of order; only a clock that was set back starts anew.
	if d := now.Sub(n.turned); d >= 2*core.WAFGatewayTolerance || d < -core.WAFGatewayTolerance {
		if d >= 4*core.WAFGatewayTolerance {
			n.cur, n.curKeys = map[uint64]struct{}{}, map[string]int{}
		}
		n.old, n.perKey = n.cur, n.curKeys
		n.cur, n.curKeys, n.turned = map[uint64]struct{}{}, map[string]int{}, now
	}
	if _, seen := n.cur[h]; seen {
		return gatewayReplayed
	}
	if _, seen := n.old[h]; seen {
		return gatewayReplayed
	}
	if len(n.cur)+len(n.old) >= gatewayNonceMax || n.perKey[key]+n.curKeys[key] >= gatewayNonceKeyMax {
		return gatewayFull
	}
	n.cur[h] = struct{}{}
	n.curKeys[key]++
	return gatewayVerified
}

// admitGateway reads the gateway header once, at the very start of a request, and takes it off: no
// later stage, the WAF or the application sees it. A verified one decides the client's address
// for everything that follows. Any other changes nothing: the request is served as what it is,
// one from the address that sent it.
//
// A signature that holds but may have been used before (no room for its nonce, or signed just
// before this process started) still says who the visitor is. Taking the gateway's own address
// instead would put everyone behind it into one; but nothing is held against a visitor for it.
func (s *Server) admitGateway(r *http.Request, e *hostEntry, st *reqState) {
	var v []string
	for k, vals := range r.Header {
		if equalFoldDash(k, "x-berth-gateway") {
			v = append(v, vals...)
			delete(r.Header, k)
		}
	}
	if len(v) == 0 || e.gateway == nil || st == nil {
		return
	}
	res, ip := gatewayMalformed, netip.Addr{}
	if len(v) == 1 {
		res, ip = s.verifyGateway(r, e.gateway, v[0])
	}
	s.gateways.results[res].Add(1)
	st.gatewayResult = uint8(res) + 1
	st.gatewayUnsure = res != gatewayVerified && ip.IsValid()
	if ip.IsValid() {
		st.ipCache.gateway = ip
	}
}

func (s *Server) verifyGateway(r *http.Request, g *hostGateway, header string) (int, netip.Addr) {
	c, ok := core.ParseWAFGateway(header)
	if !ok {
		return gatewayMalformed, netip.Addr{}
	}
	secret := g.keys[c.Key]
	if secret == nil {
		return gatewayUnknownKey, netip.Addr{}
	}
	now := s.cfg.Now()
	if now.Sub(time.Unix(c.At, 0)).Abs() > core.WAFGatewayTolerance {
		return gatewayStale, netip.Addr{}
	}
	if !c.Verify(secret, r.Method, hostOnly(r.Host), r.RequestURI) {
		return gatewayBadSignature, netip.Addr{}
	}
	if c.At < s.gateways.start {
		return gatewayStale, c.IP
	}
	res := s.gateways.claim(c.Key, c.Nonce, now)
	if res == gatewayReplayed {
		return res, netip.Addr{}
	}
	return res, c.IP
}

func (n *gatewayNonces) writeMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP edge_waf_gateway_requests_total Requests with a gateway signature, by what became of it.")
	fmt.Fprintln(w, "# TYPE edge_waf_gateway_requests_total counter")
	for i, name := range gatewayResultNames {
		fmt.Fprintf(w, "edge_waf_gateway_requests_total{result=%q} %d\n", name, n.results[i].Load())
	}
	n.mu.Lock()
	held := len(n.cur) + len(n.old)
	n.mu.Unlock()
	fmt.Fprintln(w, "# HELP edge_waf_gateway_nonces Gateway nonces remembered against replays.")
	fmt.Fprintln(w, "# TYPE edge_waf_gateway_nonces gauge")
	fmt.Fprintf(w, "edge_waf_gateway_nonces %d\n", held)
}

// clientSource says where client, as the WAF resolved it (e.wafIP; cf: from a verified Cloudflare
// peer), comes from, and which address connected.
func clientSource(r *http.Request, e *hostEntry, client netip.Addr, cf bool) (source string, peer netip.Addr) {
	cache := clientIPCacheOf(r)
	_, peer, _, _, ok := cachedVantage(r, cache)
	if !ok || !client.IsValid() {
		return "", netip.Addr{}
	}
	own := func(a netip.Addr) bool { return cloudflarePolicy.trusts(a) || e.wafIP.trusts(a) }
	switch {
	case core.WAFCloudflareWorker(client):
		// Also from a gateway: it passed on what it was told, and that is nobody.
		return core.WAFSourceShared, peer
	case cache != nil && cache.gateway.IsValid():
		return core.WAFSourceGateway, peer
	case cf && own(client):
		return core.WAFSourceShared, peer
	case cf:
		return core.WAFSourceCloudflare, peer
	case client != peer:
		return core.WAFSourceForwarded, peer
	case own(peer):
		return core.WAFSourceProxy, peer
	}
	return core.WAFSourceDirect, peer
}
