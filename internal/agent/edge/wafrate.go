package edge

import (
	"hash/maphash"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The edge rate limiter for custom WAF rules that carry core.WAFRate. It is per node: each
// ingress node counts on its own, so a client that reaches N nodes can make N times the limit
// (docs/WAF.md "Rate limiting"). Nothing is shared between nodes and nothing is written to disk;
// an agent restart starts every count again.
//
// The count is a sliding window approximated from two fixed windows (the current and the one
// before it, the earlier weighted by how much of it still lies inside the sliding window). That
// keeps one small record per key and has no burst at the window edge, which a plain fixed window
// does. Requests the limiter refuses are not counted, so a client that keeps hammering is let
// through again at the limit rate, not locked out for as long as it keeps trying.
//
// Memory is bounded: wafRateMaxKeys keys over wafRateShards shards. A full shard first drops
// the records no window can still need; if it is still full, a key it does not know is let
// through and counted in Overflow (fail-open, like the response-slot overflow: an attacker with
// more addresses than this cannot make the node refuse everyone else, and a flood from that
// many addresses is not what a per-client limit is for).

const (
	wafRateShards  = 64
	wafRateMaxKeys = 100_000
)

// wafRateKey is what is counted: one rule of one environment, one limit and one client. The scope
// is there because rule codes are assigned per project, all from the same first number: without
// it two projects' first rules would share one count, and so would production and a preview. A
// code is never given to another rule of its project, so scope and code name one rule for good.
// The limit and the window are part of the key so that editing the rule starts a fresh count
// instead of reading the old one under the new numbers.
type wafRateKey struct {
	scope                  string // rateScope of the host; the limiters that are not WAF rules pass ""
	code, requests, window int
	client                 netip.Addr // IPv4 as is, IPv6 masked to its /56
}

type wafRateRecord struct {
	index     int64 // the window this record's cur belongs to (unix seconds / window)
	cur, prev int
}

type wafRateShard struct {
	mu        sync.Mutex
	records   map[wafRateKey]*wafRateRecord
	lastPurge int64 // unix seconds
}

type wafRateLimiter struct {
	now          func() time.Time
	seed         maphash.Seed
	shards       [wafRateShards]wafRateShard
	perShard     int
	overflow     atomic.Uint64
	denyOverflow bool // state requests fail closed, unlike WAF rules
}

func newWAFRateLimiter(now func() time.Time) *wafRateLimiter {
	l := &wafRateLimiter{now: now, seed: maphash.MakeSeed(), perShard: (wafRateMaxKeys + wafRateShards - 1) / wafRateShards}
	for i := range l.shards {
		l.shards[i].records = map[wafRateKey]*wafRateRecord{}
	}
	return l
}

// rateScope is whose counts a host's requests belong to: its environment. All the hosts and
// services of one environment share a rule's count (a client does not get a second budget by
// using the other hostname); production and every preview count apart. An environment belongs to
// one project, so this separates projects too. A host without an environment counts alone.
func rateScope(h *agentpb.EdgeHost, host string) string {
	if h.GetEnvId() == "" {
		return h.GetOrgId() + "\x00host\x00" + host
	}
	return h.GetOrgId() + "\x00" + h.GetEnvId()
}

// wafRateIPv6Bits is the IPv6 prefix a client is counted under. Providers hand a subscriber a
// /64 up to a /48 (a /56 is the common residential size), and the holder controls every /64
// inside it: counting per /64 would let a /56 holder multiply the limit by 256 for free. A /56
// groups the usual allocations; a /48 holder still gets up to 256 counts, which is the
// deliberate bound (a wider mask would merge unrelated subscribers of one provider pool).
const wafRateIPv6Bits = 56

// wafRateClient is the address a request is counted under: an IPv6 client is a whole /56, so
// rotating the low bits of an address (or hopping /64s inside an allocation) does not reset
// the count.
func wafRateClient(ip netip.Addr) netip.Addr {
	ip = ip.Unmap()
	if ip.Is6() {
		if p, err := ip.Prefix(wafRateIPv6Bits); err == nil {
			return p.Addr()
		}
	}
	return ip
}

// Overflow is how many requests found no room for their key since the process started.
func (l *wafRateLimiter) Overflow() uint64 { return l.overflow.Load() }

// Keys is the number of records held (tests, metrics).
func (l *wafRateLimiter) Keys() int {
	n := 0
	for i := range l.shards {
		sh := &l.shards[i]
		sh.mu.Lock()
		n += len(sh.records)
		sh.mu.Unlock()
	}
	return n
}

// hit counts one request of client against a rule's limit and reports whether it is over it,
// with the seconds after which a retry can succeed. An invalid client is never limited: with no
// address to tell clients apart, one shared count would let a single caller lock out the rest.
func (l *wafRateLimiter) hit(scope string, code, requests, windowSeconds int, ip netip.Addr) (limited bool, retryAfter int) {
	if !ip.IsValid() || requests < 1 || windowSeconds < 1 {
		return false, 0
	}
	key := wafRateKey{scope: scope, code: code, requests: requests, window: windowSeconds, client: wafRateClient(ip)}
	sh := &l.shards[maphash.Comparable(l.seed, key)%wafRateShards]
	now := l.now()
	window := int64(windowSeconds) * int64(time.Second)
	index := now.UnixNano() / window
	elapsed := float64(now.UnixNano()-index*window) / float64(window) // 0..1 into the current window

	sh.mu.Lock()
	defer sh.mu.Unlock()
	rec := sh.records[key]
	if rec == nil {
		if len(sh.records) >= l.perShard {
			sh.purge(now)
		}
		if len(sh.records) >= l.perShard {
			l.overflow.Add(1)
			if l.denyOverflow {
				return true, windowSeconds
			}
			return false, 0
		}
		rec = &wafRateRecord{index: index}
		sh.records[key] = rec
	}
	switch {
	case rec.index == index:
	case rec.index == index-1:
		rec.prev, rec.cur, rec.index = rec.cur, 0, index
	default:
		rec.prev, rec.cur, rec.index = 0, 0, index
	}
	// The sliding window ends now: the earlier window counts for the part of it still inside.
	if float64(rec.cur)+float64(rec.prev)*(1-elapsed)+1 <= float64(requests) {
		rec.cur++
		return false, 0
	}
	return true, wafRateRetryAfter(rec, requests, windowSeconds, elapsed)
}

// wafRateRetryAfter is when the next request would be admitted, in whole seconds and never
// below one.
func wafRateRetryAfter(rec *wafRateRecord, requests, windowSeconds int, elapsed float64) int {
	w := float64(windowSeconds)
	var wait float64 // in windows
	if rec.cur+1 <= requests && rec.prev > 0 {
		// Room is only held back by the earlier window's weight, which falls as this one goes on:
		// cur + prev*(1-f) + 1 <= requests  =>  f >= 1 - (requests-cur-1)/prev.
		need := 1 - float64(requests-rec.cur-1)/float64(rec.prev)
		wait = need - elapsed
	} else {
		// This window is full: the next one starts with it as its earlier window, and the
		// first admission there needs prev*(1-f) + 1 <= requests, f >= 1/requests when
		// prev == requests.
		wait = (1 - elapsed) + 1/float64(requests)
	}
	// Rounded up to the next whole second, never down: the float arithmetic above sits right on
	// the boundary at a whole number of seconds, and a Retry-After that is a hair short sends
	// the client back to be refused again.
	s := int(wait*w) + 1
	return min(max(s, 1), 2*windowSeconds)
}

// purge drops the records no sliding window can still use: a record's earlier window stops
// mattering once two whole windows have passed since its last one. At most once a second per
// shard, so a node under a flood of new keys does not scan its shard on every request.
func (sh *wafRateShard) purge(now time.Time) {
	if sec := now.Unix(); sec == sh.lastPurge {
		return
	} else {
		sh.lastPurge = sec
	}
	for k, rec := range sh.records {
		window := int64(k.window) * int64(time.Second)
		if rec.index < now.UnixNano()/window-1 {
			delete(sh.records, k)
		}
	}
}
