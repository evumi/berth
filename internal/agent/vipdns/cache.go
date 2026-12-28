package vipdns

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
)

const (
	dnsCacheShards      = 16
	dnsCacheMaxPerShard = 1024 // 16 * 1024 = 16,384 bounded entries
	minPositiveTTL      = 1 * time.Second
	maxPositiveTTL      = 300 * time.Second
	minNegativeTTL      = 1 * time.Second
	maxNegativeTTL      = 30 * time.Second
	defaultNegativeTTL  = 15 * time.Second

	udpPoolMaxPerUpstream = 32
	udpPoolIdleTTL        = 30 * time.Second
)

type dnsCacheKey struct {
	qname       string
	qtype       uint16
	qclass      uint16
	do          bool
	upstreamsFP uint64
}

type dnsCacheEntry struct {
	key       dnsCacheKey
	msg       *dns.Msg // immutable cached template (never mutated after insertion)
	storedAt  time.Time
	expiresAt time.Time
	elem      *list.Element
	touchGen  int64
}

type dnsFlight struct {
	done chan struct{}
	msg  *dns.Msg // immutable template response from leader (nil if not shareable)
}

type dnsCacheShard struct {
	mu      sync.RWMutex
	entries map[dnsCacheKey]*dnsCacheEntry
	lru     *list.List
	lruGen  int64
	flights map[dnsCacheKey]*dnsFlight
	_       [64]byte // cache-line pad to avoid false sharing
}

// dnsCache is a 16-shard bounded TTL-respecting external DNS cache with per-key singleflight
// coalescing. It runs strictly AFTER per-network VIP resolution and SearchDomain NXDOMAIN
// rejection so per-environment VIP isolation is never weakened.
type dnsCache struct {
	shards [dnsCacheShards]dnsCacheShard
	now    func() time.Time
	hits   atomic.Uint64
	misses atomic.Uint64
}

func newDNSCache(now func() time.Time) *dnsCache {
	if now == nil {
		now = time.Now
	}
	c := &dnsCache{now: now}
	for i := range c.shards {
		c.shards[i].entries = make(map[dnsCacheKey]*dnsCacheEntry)
		c.shards[i].lru = list.New()
		c.shards[i].flights = make(map[dnsCacheKey]*dnsFlight)
	}
	return c
}

func dnsCacheShardIdx(k dnsCacheKey) int {
	var h uint32 = 2166136261
	for i := 0; i < len(k.qname); i++ {
		h ^= uint32(k.qname[i])
		h *= 16777619
	}
	h ^= uint32(k.qtype)
	h *= 16777619
	h ^= uint32(k.qclass)
	h *= 16777619
	if k.do {
		h ^= 1
		h *= 16777619
	}
	h ^= uint32(k.upstreamsFP) ^ uint32(k.upstreamsFP>>32)
	h ^= h >> 16
	return int(h & (dnsCacheShards - 1))
}

func fingerprintUpstreams(upstreams []string) uint64 {
	var h uint64 = 14695981039346656037
	for _, u := range upstreams {
		for i := 0; i < len(u); i++ {
			h ^= uint64(u[i])
			h *= 1099511628211
		}
		h ^= 0
		h *= 1099511628211
	}
	return h
}

func (c *dnsCache) get(k dnsCacheKey, req *dns.Msg) *dns.Msg {
	now := c.now()
	sh := &c.shards[dnsCacheShardIdx(k)]
	sh.mu.RLock()
	ent := sh.entries[k]
	if ent == nil || !now.Before(ent.expiresAt) {
		sh.mu.RUnlock()
		return nil
	}
	needPromote := ent.elem != nil && sh.lru.Front() != ent.elem && sh.lruGen-ent.touchGen >= 8
	sh.mu.RUnlock()

	if needPromote && sh.mu.TryLock() {
		if sh.entries[k] == ent && ent.elem != nil {
			sh.lruGen++
			ent.touchGen = sh.lruGen
			sh.lru.MoveToFront(ent.elem)
		}
		sh.mu.Unlock()
	}
	c.hits.Add(1)
	return adaptCachedMsg(ent.msg, req, now.Sub(ent.storedAt))
}

func (c *dnsCache) put(k dnsCacheKey, resp *dns.Msg) {
	ttl, ok := cacheTTLForResponse(resp)
	if !ok {
		return
	}
	now := c.now()
	tpl := cloneTemplateMsg(resp)
	ent := &dnsCacheEntry{
		key:       k,
		msg:       tpl,
		storedAt:  now,
		expiresAt: now.Add(ttl),
	}
	sh := &c.shards[dnsCacheShardIdx(k)]
	sh.mu.Lock()
	if old := sh.entries[k]; old != nil {
		if old.elem != nil {
			sh.lru.Remove(old.elem)
		}
		delete(sh.entries, k)
	}
	// Evict expired tail entries first, then LRU tail if at capacity.
	for len(sh.entries) >= dnsCacheMaxPerShard && sh.lru.Len() > 0 {
		back := sh.lru.Back()
		victim := back.Value.(*dnsCacheEntry)
		sh.lru.Remove(back)
		delete(sh.entries, victim.key)
	}
	sh.lruGen++
	ent.touchGen = sh.lruGen
	ent.elem = sh.lru.PushFront(ent)
	sh.entries[k] = ent
	sh.mu.Unlock()
}

// joinFlight returns an active singleflight for k or registers a new one (lead == true).
func (c *dnsCache) joinFlight(k dnsCacheKey) (f *dnsFlight, lead bool) {
	sh := &c.shards[dnsCacheShardIdx(k)]
	sh.mu.Lock()
	if cur := sh.flights[k]; cur != nil {
		sh.mu.Unlock()
		return cur, false
	}
	f = &dnsFlight{done: make(chan struct{})}
	sh.flights[k] = f
	sh.mu.Unlock()
	return f, true
}

func (c *dnsCache) finishFlight(k dnsCacheKey, f *dnsFlight, resp *dns.Msg) {
	if resp != nil && !resp.Truncated && (resp.Rcode == dns.RcodeSuccess || resp.Rcode == dns.RcodeNameError) {
		f.msg = cloneTemplateMsg(resp)
	}
	sh := &c.shards[dnsCacheShardIdx(k)]
	sh.mu.Lock()
	if sh.flights[k] == f {
		delete(sh.flights, k)
	}
	sh.mu.Unlock()
	close(f.done)
}

func cacheTTLForResponse(resp *dns.Msg) (time.Duration, bool) {
	if resp == nil || resp.Truncated {
		return 0, false
	}
	switch resp.Rcode {
	case dns.RcodeSuccess:
		if len(resp.Answer) > 0 {
			minSec := ^uint32(0)
			for _, rr := range resp.Answer {
				if rr == nil {
					continue
				}
				if h := rr.Header(); h.Ttl < minSec {
					minSec = h.Ttl
				}
			}
			if minSec == ^uint32(0) {
				return minPositiveTTL, true
			}
			d := time.Duration(minSec) * time.Second
			if d < minPositiveTTL {
				d = minPositiveTTL
			}
			if d > maxPositiveTTL {
				d = maxPositiveTTL
			}
			return d, true
		}
		// NODATA (NOERROR with empty Answer section): negative cache clamped to [1s, 30s].
		return negativeCacheTTL(resp), true
	case dns.RcodeNameError:
		// NXDOMAIN: negative cache clamped to [1s, 30s].
		return negativeCacheTTL(resp), true
	default:
		return 0, false
	}
}

func negativeCacheTTL(resp *dns.Msg) time.Duration {
	minSec := ^uint32(0)
	for _, rr := range resp.Ns {
		if rr == nil {
			continue
		}
		if soa, ok := rr.(*dns.SOA); ok {
			t := min(soa.Hdr.Ttl, soa.Minttl)
			if t < minSec {
				minSec = t
			}
		} else if h := rr.Header(); h.Ttl < minSec {
			minSec = h.Ttl
		}
	}
	if minSec == ^uint32(0) {
		return defaultNegativeTTL
	}
	d := time.Duration(minSec) * time.Second
	if d < minNegativeTTL {
		d = minNegativeTTL
	}
	if d > maxNegativeTTL {
		d = maxNegativeTTL
	}
	return d
}

// cloneTemplateMsg stores a clean copy of resp without OPT pseudo-records (which are rebuilt
// per client request so EDNS0 presence/DO bits always match the requesting client).
func cloneTemplateMsg(resp *dns.Msg) *dns.Msg {
	cp := resp.Copy()
	if len(cp.Extra) > 0 {
		out := cp.Extra[:0]
		for _, rr := range cp.Extra {
			if rr != nil && rr.Header().Rrtype != dns.TypeOPT {
				out = append(out, rr)
			}
		}
		cp.Extra = out
	}
	return cp
}

// adaptCachedMsg copies tpl for req, adjusting TTLs by elapsed, echoing req.Id and exact
// question case, and matching req's EDNS0 presence and DO bit.
func adaptCachedMsg(tpl, req *dns.Msg, elapsed time.Duration) *dns.Msg {
	m := tpl.Copy()
	m.Id = req.Id
	if len(req.Question) == 1 && len(m.Question) == 1 {
		m.Question[0] = req.Question[0]
	}
	if elapsedSec := uint32(max(elapsed/time.Second, 0)); elapsedSec > 0 {
		decRR := func(rrs []dns.RR) {
			for _, rr := range rrs {
				if rr == nil {
					continue
				}
				h := rr.Header()
				if h.Rrtype == dns.TypeOPT {
					continue
				}
				if h.Ttl > elapsedSec {
					h.Ttl -= elapsedSec
				} else {
					h.Ttl = 1
				}
			}
		}
		decRR(m.Answer)
		decRR(m.Ns)
		decRR(m.Extra)
	}
	if opt := req.IsEdns0(); opt != nil {
		m.SetEdns0(udpBufSize, opt.Do())
	}
	return m
}

type pooledUDPConn struct {
	conn   *dns.Conn
	idleAt time.Time
}

// udpConnPool reuses connected UDP sockets per upstream to avoid per-query ephemeral socket
// churn. A socket is only returned to the pool after a clean, non-error, ID-matching reply;
// timeouts or errors always close the socket so late replies can never poison another query.
type udpConnPool struct {
	mu     sync.Mutex
	closed bool
	idle   map[string][]pooledUDPConn
}

func newUDPConnPool() *udpConnPool {
	return &udpConnPool{idle: map[string][]pooledUDPConn{}}
}

func (p *udpConnPool) get(ctx context.Context, client *dns.Client, upstream string) (*dns.Conn, error) {
	now := time.Now()
	p.mu.Lock()
	if !p.closed {
		list := p.idle[upstream]
		for len(list) > 0 {
			last := list[len(list)-1]
			list = list[:len(list)-1]
			if now.Sub(last.idleAt) <= udpPoolIdleTTL {
				if len(list) == 0 {
					delete(p.idle, upstream)
				} else {
					p.idle[upstream] = list
				}
				p.mu.Unlock()
				return last.conn, nil
			}
			_ = last.conn.Close()
		}
		if len(list) == 0 {
			delete(p.idle, upstream)
		}
	}
	p.mu.Unlock()
	return client.DialContext(ctx, upstream)
}

func (p *udpConnPool) put(upstream string, conn *dns.Conn) {
	if conn == nil {
		return
	}
	p.mu.Lock()
	if p.closed || len(p.idle[upstream]) >= udpPoolMaxPerUpstream {
		p.mu.Unlock()
		_ = conn.Close()
		return
	}
	p.idle[upstream] = append(p.idle[upstream], pooledUDPConn{conn: conn, idleAt: time.Now()})
	p.mu.Unlock()
}

func (p *udpConnPool) close() {
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, list := range idle {
		for _, pc := range list {
			_ = pc.conn.Close()
		}
	}
}
