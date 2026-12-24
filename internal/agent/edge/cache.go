package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/errorpage"
)

// CacheHeader says what the cache did with a response (docs/EDGE-CACHE.md "Observability").
const CacheHeader = "X-Berth-Cache"

const (
	cacheHit         = "HIT"
	cacheMiss        = "MISS"
	cacheStale       = "STALE"
	cacheRevalidated = "REVALIDATED"
	cacheBypass      = "BYPASS"
)

// cacheSIEDefault is stale-if-error when the response did not say.
const cacheSIEDefault = 60 * time.Second

// cacheRevalidateTimeout bounds a background revalidation.
const cacheRevalidateTimeout = 30 * time.Second

// cacheRevalidateMax bounds the background revalidations in flight at once (each holds a
// goroutine and an origin connection); past it a stale entry is served without one and the
// next request for the key tries again.
const cacheRevalidateMax = 32

// Hit-for-Pass bounds: negative cache for uncacheable dynamic GET responses so concurrent
// requests bypass singleflight instead of head-of-line blocking on <-f.decided.
const (
	hfpTTL         = 30 * time.Second
	hfpShards      = 16
	hfpMaxPerShard = 256
	hfpMaxKey      = 4 << 10 // a URL can be a megabyte long, and marks stay until replaced
)

type hfpEntry struct {
	host    string
	path    string
	expires int64 // unix nanos
}

type hfpShard struct {
	mu      sync.RWMutex
	entries map[string]hfpEntry
}

// edgeCache is the response cache of one edge: the store, singleflight, Hit-for-Pass, counters.
type edgeCache struct {
	dir     string // the cache directory ("": nothing is kept across restarts)
	st      *cacheStore
	enabled atomic.Bool
	now     func() time.Time
	log     *slog.Logger

	fmu     sync.Mutex
	flights map[string]*cacheFlight
	fetches map[*cacheFetch]struct{} // origin fetches in flight (guarded by fmu)
	// revalidating holds one token per background revalidation in flight.
	revalidating chan struct{}
	// compressing holds the token of the one background compression in flight (cachebr.go).
	compressing chan struct{}
	compressMu  sync.Mutex
	closed      bool
	compressWG  sync.WaitGroup

	hfp [hfpShards]hfpShard

	hits, misses, stale, revalidated, bypass atomic.Int64

	hmu       sync.Mutex
	hosts     map[string]*hostCounters
	hostsSnap atomic.Pointer[map[string]*hostCounters]
}

type hostCounters struct{ hits, misses atomic.Int64 }

// cacheFlight is one in-progress origin fetch other requests for the same key wait for.
// decided closes as soon as the leader knows whether the response will be stored (its
// headers, or a body that outgrew the limit), so followers of an uncacheable or streaming
// response fetch on their own instead of waiting for its end; done closes with the entry.
type cacheFlight struct {
	decided   chan struct{}
	willStore bool
	once      sync.Once
	finished  sync.Once
	done      chan struct{}
	entry     *cacheEntry // nil: the response was not stored
}

func (f *cacheFlight) decide(store bool) {
	f.once.Do(func() {
		f.willStore = store
		close(f.decided)
	})
}

// cacheFetch is one origin fetch in progress. A purge that runs meanwhile marks it, so the
// response, which may predate the purge, is not stored after it.
type cacheFetch struct {
	key, host, deploy, path string
	flight                  *cacheFlight
	purged                  bool // guarded by edgeCache.fmu
}

func (c *edgeCache) track(m *cacheFetch) {
	c.fmu.Lock()
	c.fetches[m] = struct{}{}
	c.fmu.Unlock()
}

func (c *edgeCache) untrack(m *cacheFetch) {
	c.fmu.Lock()
	delete(c.fetches, m)
	c.fmu.Unlock()
}

// invalidate marks the matching fetches in flight, and detaches their flights so a request that
// arrives after the purge does not wait for the old response. Call it before purging the store:
// put checks the mark after storing (see storeFetched), so one of the two always sees the entry.
func (c *edgeCache) invalidate(match func(*cacheFetch) bool) {
	c.fmu.Lock()
	defer c.fmu.Unlock()
	for m := range c.fetches {
		if !match(m) {
			continue
		}
		m.purged = true
		if m.flight != nil && c.flights[m.key] == m.flight {
			delete(c.flights, m.key)
		}
	}
}

// storeFetched stores what m fetched unless a purge covering it ran since the fetch began.
func (c *edgeCache) storeFetched(m *cacheFetch, e *cacheEntry) bool {
	if !c.st.put(e) {
		return false
	}
	c.fmu.Lock()
	purged := m.purged
	c.fmu.Unlock()
	if purged {
		c.st.removeEntry(e)
	}
	return !purged
}

func newEdgeCache(dir string, log *slog.Logger, now func() time.Time) *edgeCache {
	c := &edgeCache{st: newCacheStore(dir, log), now: now, log: log, flights: map[string]*cacheFlight{}, fetches: map[*cacheFetch]struct{}{}, hosts: map[string]*hostCounters{},
		revalidating: make(chan struct{}, cacheRevalidateMax), compressing: make(chan struct{}, 1)}
	for i := range c.hfp {
		c.hfp[i].entries = map[string]hfpEntry{}
	}
	empty := map[string]*hostCounters{}
	c.hostsSnap.Store(&empty)
	c.enabled.Store(true)
	c.st.load()
	c.dir = dir
	c.loadCounters()
	return c
}

func hfpShardIdx(key string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h & (hfpShards - 1))
}

func (c *edgeCache) isHitForPass(key string, now time.Time) bool {
	sh := &c.hfp[hfpShardIdx(key)]
	sh.mu.RLock()
	e, ok := sh.entries[key]
	sh.mu.RUnlock()
	return ok && now.UnixNano() < e.expires
}

func (c *edgeCache) markHitForPass(key, host, path string, now time.Time) {
	if len(key) > hfpMaxKey {
		return // still correct without the mark: such requests wait for one another
	}
	sh := &c.hfp[hfpShardIdx(key)]
	nowNS := now.UnixNano()
	sh.mu.RLock()
	if e, exists := sh.entries[key]; exists && e.expires-nowNS > int64(hfpTTL/2) {
		sh.mu.RUnlock()
		return
	}
	sh.mu.RUnlock()
	exp := now.Add(hfpTTL).UnixNano()
	sh.mu.Lock()
	if _, exists := sh.entries[key]; !exists && len(sh.entries) >= hfpMaxPerShard {
		for k, v := range sh.entries {
			if nowNS >= v.expires {
				delete(sh.entries, k)
			}
		}
		if len(sh.entries) >= hfpMaxPerShard {
			var oldestKey string
			var oldestExp int64
			first := true
			for k, v := range sh.entries {
				if first || v.expires < oldestExp {
					oldestKey, oldestExp, first = k, v.expires, false
				}
			}
			if !first {
				delete(sh.entries, oldestKey)
			}
		}
	}
	sh.entries[key] = hfpEntry{host: host, path: strings.Clone(path), expires: exp}
	sh.mu.Unlock()
}

func (c *edgeCache) clearHitForPass(key string) {
	sh := &c.hfp[hfpShardIdx(key)]
	sh.mu.RLock()
	_, ok := sh.entries[key]
	sh.mu.RUnlock()
	if !ok {
		return
	}
	sh.mu.Lock()
	delete(sh.entries, key)
	sh.mu.Unlock()
}

func (c *edgeCache) purgeHitForPass(keep func(hfpEntry) bool) {
	for i := range c.hfp {
		sh := &c.hfp[i]
		sh.mu.Lock()
		for k, v := range sh.entries {
			if !keep(v) {
				delete(sh.entries, k)
			}
		}
		sh.mu.Unlock()
	}
}

func (c *edgeCache) publishHostsLocked() {
	snap := make(map[string]*hostCounters, len(c.hosts))
	maps.Copy(snap, c.hosts)
	c.hostsSnap.Store(&snap)
}

// cacheCountersFile holds the request counters across agent restarts, in the cache directory.
const cacheCountersFile = "counters.json"

type cacheCounters struct {
	Hits, Misses, Stale, Revalidated, Bypass int64
	Hosts                                    map[string][2]int64 // host: hits, misses
}

// loadCounters restores the counters the last process saved: the node page's hit rate is the
// cache's history, not the time since the agent's last upgrade.
func (c *edgeCache) loadCounters() {
	if c.dir == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(c.dir, cacheCountersFile))
	if err != nil {
		return
	}
	var s cacheCounters
	if json.Unmarshal(b, &s) != nil || s.Hits < 0 || s.Misses < 0 {
		return
	}
	c.hits.Store(s.Hits)
	c.misses.Store(s.Misses)
	c.stale.Store(s.Stale)
	c.revalidated.Store(s.Revalidated)
	c.bypass.Store(s.Bypass)
	c.hmu.Lock()
	for h, v := range s.Hosts {
		hc := &hostCounters{}
		hc.hits.Store(v[0])
		hc.misses.Store(v[1])
		c.hosts[h] = hc
	}
	c.publishHostsLocked()
	c.hmu.Unlock()
}

// saveCounters writes the counters for loadCounters (periodically and when the edge stops).
func (c *edgeCache) saveCounters() {
	if c.dir == "" {
		return
	}
	s := cacheCounters{Hits: c.hits.Load(), Misses: c.misses.Load(), Stale: c.stale.Load(), Revalidated: c.revalidated.Load(), Bypass: c.bypass.Load(), Hosts: map[string][2]int64{}}
	c.hmu.Lock()
	for h, hc := range c.hosts {
		s.Hosts[h] = [2]int64{hc.hits.Load(), hc.misses.Load()}
	}
	c.hmu.Unlock()
	// An edge that served nothing has nothing to keep (and creates no directory for it).
	if s.Hits+s.Misses+s.Stale+s.Revalidated+s.Bypass == 0 {
		return
	}
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	if err := atomicfile.Write(filepath.Join(c.dir, cacheCountersFile), b, 0o600); err != nil {
		c.log.Warn("edge cache: save counters", "err", err)
	}
}

// close waits for any in-flight background compression and keeps what a restart would lose:
// the memory tier's entries and the counters.
func (c *edgeCache) close() {
	c.compressMu.Lock()
	c.closed = true
	c.compressMu.Unlock()
	c.compressWG.Wait()
	c.saveCounters()
	if !c.enabled.Load() {
		return
	}
	if n := c.st.persistMemory(); n > 0 {
		c.log.Info("edge cache: memory entries saved for the next start", "count", n)
	}
}

// Upper bounds the agent holds the platform setting to, whatever the panel sent (the same
// maxima core.EdgeCachePlatform.Validate enforces): a value past them would let the cache
// take the node's memory or disk.
const (
	cacheMemoryMax    = int64(65536) << 20
	cacheDiskMax      = int64(1<<20) << 20
	cacheMaxObjectMax = int64(256) << 20
)

// configure applies the platform settings from ApplyEdge (nil: defaults).
func (c *edgeCache) configure(cfg *agentpb.EdgeCacheConfig) {
	mem, disk, obj := int64(cacheMemoryDefault), int64(cacheDiskDefault), int64(cacheMaxObjectDefault)
	enabled := true
	if cfg != nil {
		enabled = cfg.GetEnabled()
		if v := cfg.GetMemoryMb(); v > 0 {
			mem = min(int64(v)<<20, cacheMemoryMax)
		}
		switch v := cfg.GetDiskMb(); {
		case v > 0:
			disk = min(int64(v)<<20, cacheDiskMax)
		case v < 0:
			disk = 0
		}
		if v := cfg.GetMaxObjectMb(); v > 0 {
			obj = min(int64(v)<<20, cacheMaxObjectMax)
		}
	}
	c.enabled.Store(enabled)
	if !enabled {
		c.invalidate(func(*cacheFetch) bool { return true })
		c.st.purgeAll()
		c.purgeHitForPass(func(hfpEntry) bool { return false })
	}
	c.st.configure(mem, disk, obj)
	if !enabled {
		mem = 0
	}
	raiseMemoryLimit(mem + maxHotStaticCacheBytes)
}

// systemMemoryBytes detects total available host/cgroup memory (0 when unknown); overridable in tests.
var systemMemoryBytes = detectSystemMemory

// raiseMemoryLimit makes room for the edge's caches in the process's soft memory limit, bounded
// against available system/cgroup memory so an oversized cache setting never disables Go's soft
// limit. An operator's GOMEMLIMIT stays as set.
var raiseMemoryLimit = func(caches int64) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	if base := agentMemoryBase(); base > 0 {
		if limit := computeMemoryLimit(base, caches, systemMemoryBytes()); limit > 0 {
			debug.SetMemoryLimit(limit)
		}
	}
}

// agentMemoryBase is the limit the process started with; 0: leave the limit alone.
var agentMemoryBase = sync.OnceValue(func() int64 {
	if os.Getenv("GOMEMLIMIT") != "" {
		return 0
	}
	if l := debug.SetMemoryLimit(-1); l < math.MaxInt64 {
		return l
	}
	return 0
})

// sync follows a table change: hosts that left, changed deployment, went to sleep or turned
// the cache off lose their entries; purges not run before are executed; host counters follow
// the table.
func (c *edgeCache) sync(t *table, prevPurged map[string]bool, purges []*agentpb.EdgePurge) {
	c.invalidate(func(m *cacheFetch) bool {
		h := t.hosts[m.host]
		return h == nil || !h.cache || m.deploy != deploymentOf(h)
	})
	n := c.st.purge(func(e *cacheEntry) bool {
		h := t.hosts[e.host]
		return h != nil && h.cache && e.deploy == deploymentOf(h)
	})
	c.purgeHitForPass(func(e hfpEntry) bool {
		h := t.hosts[e.host]
		return h != nil && h.cache
	})
	for _, p := range purges {
		if prevPurged[p.GetId()] {
			continue
		}
		host := hostOnly(p.GetHost())
		c.invalidate(func(m *cacheFetch) bool { return m.host == host && strings.HasPrefix(m.path, p.GetPrefix()) })
		if p.GetPrefix() == "" {
			n += c.st.purgeHost(host)
			c.purgeHitForPass(func(e hfpEntry) bool { return e.host != host })
		} else {
			prefix := p.GetPrefix()
			n += c.st.purgePrefix(host, prefix)
			c.purgeHitForPass(func(e hfpEntry) bool { return e.host != host || !strings.HasPrefix(e.path, prefix) })
		}
	}
	if n > 0 {
		c.log.Info("edge cache: entries purged", "count", n)
	}
	c.hmu.Lock()
	changed := false
	for h := range c.hosts {
		if t.hosts[h] == nil {
			delete(c.hosts, h)
			changed = true
		}
	}
	if changed {
		c.publishHostsLocked()
	}
	c.hmu.Unlock()
}

func (c *edgeCache) host(host string) *hostCounters {
	if snap := c.hostsSnap.Load(); snap != nil {
		if h := (*snap)[host]; h != nil {
			return h
		}
	}
	c.hmu.Lock()
	h := c.hosts[host]
	if h == nil {
		h = &hostCounters{}
		c.hosts[host] = h
		c.publishHostsLocked()
	}
	c.hmu.Unlock()
	return h
}

func (c *edgeCache) count(host, result string) {
	hc := c.host(host)
	switch result {
	case cacheHit:
		c.hits.Add(1)
		hc.hits.Add(1)
	case cacheStale:
		c.stale.Add(1)
		hc.hits.Add(1)
	case cacheRevalidated:
		c.revalidated.Add(1)
		hc.hits.Add(1)
	case cacheMiss:
		c.misses.Add(1)
		hc.misses.Add(1)
	default:
		c.bypass.Add(1)
	}
}

// Status is EdgeStatus.cache for Hello and Heartbeat.
func (c *edgeCache) status() *agentpb.EdgeCacheStatus {
	st := c.st.stats()
	out := &agentpb.EdgeCacheStatus{Enabled: c.enabled.Load(), Hits: c.hits.Load(), Misses: c.misses.Load(), Stale: c.stale.Load(), Revalidated: c.revalidated.Load(),
		Bypass: c.bypass.Load(), MemoryBytes: st.memBytes, DiskBytes: st.diskBytes, Entries: int64(st.memEntries + st.diskEntries), Evictions: st.evictions}
	storage := c.st.storageHosts()
	c.hmu.Lock()
	for h, hc := range c.hosts {
		eh := &agentpb.EdgeCacheHost{Host: h, Hits: hc.hits.Load(), Misses: hc.misses.Load()}
		if sh, ok := storage[h]; ok {
			eh.Storage, eh.Bytes, eh.Entries = true, sh.bytes, sh.entries
			delete(storage, h)
		}
		out.Hosts = append(out.Hosts, eh)
	}
	c.hmu.Unlock()
	// Entries restored from disk before the host's first request.
	for h, sh := range storage {
		out.Hosts = append(out.Hosts, &agentpb.EdgeCacheHost{Host: h, Storage: true, Bytes: sh.bytes, Entries: sh.entries})
	}
	sort.Slice(out.Hosts, func(i, j int) bool { return out.Hosts[i].Host < out.Hosts[j].Host })
	return out
}

// writeMetrics writes the Prometheus text exposition.
func (c *edgeCache) writeMetrics(w http.ResponseWriter) {
	st := c.st.stats()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintln(w, "# HELP edge_cache_requests_total Requests by cache result.")
	fmt.Fprintln(w, "# TYPE edge_cache_requests_total counter")
	for _, r := range []struct {
		name string
		v    int64
	}{{"hit", c.hits.Load()}, {"miss", c.misses.Load()}, {"stale", c.stale.Load()}, {"revalidated", c.revalidated.Load()}, {"bypass", c.bypass.Load()}} {
		fmt.Fprintf(w, "edge_cache_requests_total{result=%q} %d\n", r.name, r.v)
	}
	fmt.Fprintln(w, "# HELP edge_cache_bytes Bytes held per tier.")
	fmt.Fprintln(w, "# TYPE edge_cache_bytes gauge")
	fmt.Fprintf(w, "edge_cache_bytes{tier=\"memory\"} %d\nedge_cache_bytes{tier=\"disk\"} %d\n", st.memBytes, st.diskBytes)
	fmt.Fprintln(w, "# HELP edge_cache_memory_cost_bytes Total memory budget charged (bodies, compressed copies, headers and bookkeeping).")
	fmt.Fprintln(w, "# TYPE edge_cache_memory_cost_bytes gauge")
	fmt.Fprintf(w, "edge_cache_memory_cost_bytes %d\n", st.memCost)
	fmt.Fprintln(w, "# HELP edge_cache_br_bytes Compressed Brotli copies held in memory by entry tier.")
	fmt.Fprintln(w, "# TYPE edge_cache_br_bytes gauge")
	fmt.Fprintf(w, "edge_cache_br_bytes{tier=\"memory\"} %d\nedge_cache_br_bytes{tier=\"disk\"} %d\n", st.brBytes-st.diskBrBytes, st.diskBrBytes)
	fmt.Fprintln(w, "# HELP edge_cache_entries Entries held per tier.")
	fmt.Fprintln(w, "# TYPE edge_cache_entries gauge")
	fmt.Fprintf(w, "edge_cache_entries{tier=\"memory\"} %d\nedge_cache_entries{tier=\"disk\"} %d\n", st.memEntries, st.diskEntries)
	fmt.Fprintln(w, "# HELP edge_cache_evictions_total Entries evicted to stay within the tier limits.")
	fmt.Fprintln(w, "# TYPE edge_cache_evictions_total counter")
	fmt.Fprintf(w, "edge_cache_evictions_total %d\n", st.evictions)
}

// join returns the flight for key, and whether the caller leads it (must call finish).
func (c *edgeCache) join(key string) (*cacheFlight, bool) {
	c.fmu.Lock()
	defer c.fmu.Unlock()
	if f := c.flights[key]; f != nil {
		return f, false
	}
	f := &cacheFlight{decided: make(chan struct{}), done: make(chan struct{})}
	c.flights[key] = f
	return f, true
}

// finish ends the flight; only the first call counts. fetch calls it as soon as the entry is
// stored, before the leader's own client has read the body.
func (c *edgeCache) finish(key string, f *cacheFlight, e *cacheEntry) {
	f.finished.Do(func() {
		c.fmu.Lock()
		if c.flights[key] == f {
			delete(c.flights, key)
		}
		c.fmu.Unlock()
		f.entry = e
		f.decide(e != nil)
		close(f.done)
	})
}

// cacheAction is what the writer does with an origin response once its status is known.
type cacheAction int

const (
	actPass    cacheAction = iota // to the client, not stored
	actTee                        // to the client and into the store
	actDiscard                    // dropped; the caller answers from the store instead
)

// cacheApplies: the host's responses may be cached at all.
func (s *Server) cacheApplies(e *hostEntry) bool {
	return s.cache != nil && s.cache.enabled.Load() && e.cache
}

// serveCached answers r from the cache, or through the origin with the result stored
// (docs/EDGE-CACHE.md "Freshness").
func (s *Server) serveCached(w http.ResponseWriter, r *http.Request, e *hostEntry, v *visitor, rid string) {
	c := s.cache
	host := hostOnly(r.Host)
	// A storage host never caches a request with query parameters (S3 response overrides).
	if !requestCacheable(r) || e.storage != nil && r.URL.RawQuery != "" {
		c.count(host, cacheBypass)
		w.Header().Set(CacheHeader, cacheBypass)
		s.reverseProxy(r, e, v, rid).ServeHTTP(w, s.withPool(r, e))
		return
	}
	deploy := deploymentOf(e)
	key := cacheKey(host, deploy, http.MethodGet, r.URL.EscapedPath(), r.URL.RawQuery)
	now := s.cfg.Now()
	ent := c.st.lookup(key, r.Header)
	if ent != nil {
		if slices.ContainsFunc(ent.vary, isBerthClientHeader) {
			ent = nil // old entries used untrusted inbound headers as Vary values
		}
	}
	if ent != nil && e.analytics != nil && isHTML(ent.header) {
		ent = nil // stored before analytics was on: a hit would skip the snippet
	}
	if ent != nil && !requestNoCache(r) {
		age := ent.age(now)
		switch {
		case age < ent.ttl:
			if s.serveEntry(w, r, ent, cacheHit, rid) {
				return
			}
		case age < ent.ttl+ent.swr && !inspectsResponses(e):
			if s.serveEntry(w, r, ent, cacheStale, rid) {
				s.revalidateAsync(r, e, key, ent, rid)
				return
			}
		}
	}
	if ent == nil && (acceptsEventStream(r) || c.isHitForPass(key, now)) {
		s.fetch(w, r, e, v, rid, key, nil, nil)
		return
	}
	f, lead := c.join(key)
	if !lead {
		if ent != nil && !requestNoCache(r) && ent.age(now) < ent.ttl+ent.swr && s.serveEntry(w, r, ent, cacheStale, rid) {
			return // the leader is already revalidating (see inspectsResponses)
		}
		select {
		case <-f.decided:
		case <-r.Context().Done():
			return
		}
		if f.willStore {
			select {
			case <-f.done:
			case <-r.Context().Done():
				return
			}
			if fe := f.entry; fe != nil && slicesEqual(varyValues(r.Header, fe.vary), fe.varyVals) && entryAcceptsEncoding(r, fe) {
				if s.serveEntry(w, r, fe, cacheHit, rid) {
					return
				}
			}
		}
		f = nil
	}
	if !lead {
		s.fetch(w, r, e, v, rid, key, ent, nil)
		return
	}
	// Deferred: the reverse proxy panics with http.ErrAbortHandler when the client goes away
	// mid-body (or the origin's body breaks), and a flight nobody finishes would hold every
	// later request for the key until its own context ends.
	var stored *cacheEntry
	defer func() { c.finish(key, f, stored) }()
	stored = s.fetch(w, r, e, v, rid, key, ent, f)
}

// fetch goes to the origin for r, conditionally when ent has validators, and stores a
// cacheable answer. A 304 refreshes ent; an origin failure inside stale-if-error serves ent.
// It returns what was stored (nil: nothing).
func (s *Server) fetch(w http.ResponseWriter, r *http.Request, e *hostEntry, v *visitor, rid, key string, ent *cacheEntry, f *cacheFlight) *cacheEntry {
	c := s.cache
	host := hostOnly(r.Host)
	out := r
	// conditional: the origin request carries the entry's validators, so a 304 answers them.
	// Without them a 304 answers the client's own If-None-Match / If-Modified-Since and says
	// nothing about the entry; it passes through.
	conditional := ent != nil && (ent.etag != "" || ent.lastMod != "")
	if conditional {
		out = r.Clone(r.Context())
		out.Header.Del("If-None-Match")
		out.Header.Del("If-Modified-Since")
		if ent.etag != "" {
			out.Header.Set("If-None-Match", ent.etag)
		}
		if ent.lastMod != "" {
			out.Header.Set("If-Modified-Since", ent.lastMod)
		}
	}
	start := s.cfg.Now()
	var params cacheParams
	var respTime time.Time // when the origin's headers arrived (RFC 9111 response_time)
	verdict := cacheMiss
	hasCookie := hasRequestCookie(r)
	track := &cacheFetch{key: key, host: host, deploy: deploymentOf(e), path: strings.Clone(r.URL.EscapedPath()), flight: f}
	c.track(track)
	defer c.untrack(track)
	// A body that breaks off must not be stored. Under the HTTP server the reverse proxy panics
	// for one; a background revalidation has no server and would carry on as if it were complete.
	broken := new(atomic.Bool)
	out = out.WithContext(context.WithValue(out.Context(), brokenBodyKey{}, broken))
	_, _, maxObject := c.st.limits()
	if e.storage != nil {
		maxObject = e.storage.maxObject
	}
	cw := newCacheWriter(w, maxObject, f, func(status int, h http.Header) cacheAction {
		now := s.cfg.Now()
		respTime = now
		if ent != nil {
			switch {
			case status == http.StatusNotModified && conditional:
				verdict = cacheRevalidated
				return actDiscard
			case status >= 500:
				sie := ent.sie
				if sie < 0 {
					sie = cacheSIEDefault
				}
				if ent.age(now) < ent.ttl+sie { // RFC 5861 §4: staleness up to stale-if-error
					verdict = cacheStale
					return actDiscard
				}
			}
		}
		if (e.toolbar != nil || e.analytics != nil) && isHTML(h) {
			verdict = cacheBypass // injected output is never stored
		}
		if r.Method != http.MethodGet || verdict == cacheBypass {
			h.Set(CacheHeader, verdict)
			return actPass
		}
		p, ok := responsePolicy(status, h, start, now)
		if e.storage != nil && !storageStatusCacheable(status) {
			ok = false
		}
		if cl, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); ok && err == nil && cl > maxObject {
			ok = false
		}
		// A response the cache may not store could never have been a hit: counting it as a miss
		// buried the hit rate under dynamic traffic. A 304 to the client's own validators stays
		// a miss: the resource may be cacheable, the edge just has no entry for it.
		if !ok && status != http.StatusNotModified {
			verdict = cacheBypass
		}
		h.Set(CacheHeader, verdict)
		if !ok {
			if !hasCookie && status < 500 && status != http.StatusNotModified {
				c.markHitForPass(key, host, r.URL.EscapedPath(), now)
			}
			return actPass
		}
		if brEligibleHeaders(status, h, p.encoding) {
			if cl, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err != nil || (cl >= cacheBrMin && cl <= cacheBrMax) {
				addVary(h, "Accept-Encoding")
			}
		}
		params = p
		return actTee
	})
	cw.room = c.st
	proxied := false
	defer func() {
		if f != nil && cw.act == actTee {
			c.finish(key, f, nil) // not stored (a no-op if it was): nobody waits for this client
		}
		cw.close(proxied)
	}()
	s.reverseProxy(out, e, v, rid).ServeHTTP(cw, s.withPool(out, e))
	proxied = true
	cw.checkTrailers()
	if cw.act == actTee && broken.Load() {
		return nil // ent, if any, stays: this response says nothing reliable
	}
	switch {
	case !cw.wrote:
		return nil // nothing was written (client gone)
	case cw.act == actDiscard && verdict == cacheRevalidated:
		h := refreshedHeader(ent.header, storedHeader(cw.hdr))
		p, ok := responsePolicy(ent.status, h, start, respTime)
		if !ok || !sameVarySet(p.vary, ent.vary) {
			// A 304 can forbid storage or change the fields in the variant key.
			// Only a foreground request still needs an answer from the origin.
			c.st.removeKey(ent.key)
			if w != nil {
				s.reverseProxy(r, e, v, rid).ServeHTTP(w, s.withPool(r, e))
			}
			return nil
		}
		ent = c.st.refresh(ent, h, respTime, p)
		c.clearHitForPass(key)
		if s.serveEntry(w, r, ent, cacheRevalidated, rid) {
			return ent
		}
		s.reverseProxy(r, e, v, rid).ServeHTTP(w, s.withPool(r, e)) // the entry vanished: plain
		return nil
	case cw.act == actDiscard:
		if s.serveEntry(w, r, ent, cacheStale, rid) {
			return nil
		}
		s.reverseProxy(r, e, v, rid).ServeHTTP(w, s.withPool(r, e))
		return nil
	case cw.stored():
		ne := &cacheEntry{primary: key, host: host, deploy: track.deploy, path: track.path, status: cw.status, header: storedHeader(cw.hdr), body: cw.buf,
			storedAt: respTime, initAge: params.initAge, ttl: params.ttl, swr: params.swr, sie: params.sie, vary: params.vary, varyVals: varyValues(r.Header, params.vary),
			encoding: params.encoding, etag: params.etag, lastMod: params.lastMod}
		ne.header.Set("Content-Length", strconv.Itoa(len(ne.body)))
		if sh := e.storage; sh != nil {
			if !storageVaryStorable(ne.varyVals) {
				if w != nil {
					c.count(host, verdict)
				}
				return nil
			}
			ne.storage, ne.objLimit, ne.maxVariants, ne.hostDiskLimit = true, sh.maxObject, storageMaxVariants, sh.diskShare
		}
		if w != nil {
			c.count(host, verdict)
		}
		if int64(len(ne.body)) <= c.st.threshold {
			cw.release() // the entry is charged to the memory tier from here on
		}
		if !c.storeFetched(track, ne) {
			return nil
		}
		c.clearHitForPass(key)
		if f != nil {
			c.finish(key, f, ne) // before the deferred close, which waits for this client
		}
		return ne
	default:
		if cw.act == actTee && cw.overflow && !cw.noRoom {
			// The body outgrew the object limit (or carried trailers) after MISS was sent: it
			// was never storable, so it counts as a bypass like a declared oversize body.
			verdict = cacheBypass
			if r.Method == http.MethodGet && !hasCookie {
				c.markHitForPass(key, host, r.URL.EscapedPath(), respTime)
			}
		}
		if w != nil {
			c.count(host, verdict)
		}
		if ent != nil && r.Method == http.MethodGet && cw.status != http.StatusNotModified && cw.status < 500 {
			// A full response that was not stored supersedes the entry (RFC 9111 §4.3.3): it
			// is not served stale any more.
			c.st.removeKey(ent.key)
		}
		return nil
	}
}

// revalidateAsync refreshes ent in the background; one at a time per key, cacheRevalidateMax
// at once in all.
func (s *Server) revalidateAsync(r *http.Request, e *hostEntry, key string, ent *cacheEntry, rid string) {
	c := s.cache
	f, lead := c.join(key)
	if !lead {
		return
	}
	select {
	case c.revalidating <- struct{}{}:
	default:
		c.finish(key, f, nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cacheRevalidateTimeout)
	req := r.Clone(ctx)
	req.Body, req.Header = http.NoBody, r.Header.Clone()
	go func() {
		defer func() { <-c.revalidating }()
		defer cancel()
		c.finish(key, f, s.fetch(nil, req, e, nil, rid, key, ent, f))
	}()
}

// brokenBodyKey carries the flag the reverse proxy sets when reading the origin's body failed.
type brokenBodyKey struct{}

// inspectsResponses: the host's WAF judges response headers. That needs the transaction of an
// inspected request, which a background revalidation does not have, so a stale entry of such a
// host is revalidated by the request that finds it; the others are served stale meanwhile.
func inspectsResponses(e *hostEntry) bool { return e.waf != nil && e.waf.ResponseHeaders }

func hasRequestCookie(r *http.Request) bool {
	for _, v := range r.Header["Cookie"] {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// serveEntry writes ent to the client: its stored headers (Date included), Age for now, a
// fresh X-Berth-Id for this request (the entry's deployment is the host's current one by
// key construction) and X-Berth-Cache; a 304 for a matching conditional request; no body for
// HEAD. false: the body is gone, nothing was written.
func (s *Server) serveEntry(w http.ResponseWriter, r *http.Request, ent *cacheEntry, result, rid string) bool {
	if w == nil {
		return true
	}
	br := s.cache.brFor(r, ent)
	if br == nil && !acceptsEncoding(r, ent.encoding) {
		// Concurrent disk-br eviction removed the only representation this client accepts.
		return false
	}
	unchanged := notModified(r, ent)
	var memBody []byte
	var diskBody io.ReadCloser
	if r.Method == http.MethodGet && !unchanged {
		if br != nil {
			memBody = br
		} else if !ent.disk {
			memBody = ent.body
		} else {
			var err error
			if diskBody, err = s.cache.st.open(ent); err != nil {
				s.cache.st.removeEntry(ent)
				return false
			}
			defer diskBody.Close()
		}
	}
	s.cache.count(ent.host, result)
	h := w.Header()
	status := ent.status
	if unchanged {
		status = http.StatusNotModified
		for _, k := range notModifiedHeaders {
			if v := ent.header.Values(k); len(v) > 0 {
				h[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
			}
		}
		if br != nil {
			weakenETag(h)
		}
	} else {
		for k, vals := range ent.header {
			h[k] = append([]string(nil), vals...)
		}
		if br != nil {
			brHeader(h, len(br))
		}
		// ServeHTTP already set berth-ingress; an entry without Server-Timing leaves it in place.
		if len(h["Server-Timing"]) > 0 {
			stripBerthTiming(h)
		}
		h["Server-Timing"] = append(h["Server-Timing"], s.ingressTiming)
	}
	if ent.br != nil {
		addVary(h, "Accept-Encoding")
	}
	h.Set("Age", strconv.FormatInt(int64(ent.age(s.cfg.Now())/time.Second), 10))
	h.Set("X-Berth-Id", errorpage.ID(s.tag, ent.deploy, rid))
	h.Set(CacheHeader, result)
	w.WriteHeader(status)
	if memBody != nil || diskBody != nil {
		// A hit does not pass the response inspection, which is where a request gives back its
		// WAF response transaction. Give it back before the body: a slow reader of a large
		// cached object otherwise keeps one for as long as it reads.
		if state, _ := r.Context().Value(wafResponseKey{}).(*wafResponseState); state != nil {
			state.finish()
		}
		if memBody != nil {
			_, _ = w.Write(memBody)
		} else {
			_, _ = io.Copy(w, diskBody)
		}
	}
	return true
}

// withPool attaches the host's pool and geo choice to the request's context.
func (s *Server) withPool(r *http.Request, e *hostEntry) *http.Request {
	ctx := context.WithValue(r.Context(), poolKey{}, e.pool)
	ctx, _ = withUpstreamTiming(ctx)
	if e.geo != nil && !e.cfg.GetWake() {
		ctx = context.WithValue(ctx, geoChoiceKey{}, s.geoChoice(r, e.geo))
	}
	return r.WithContext(ctx)
}

var _ http.Flusher = (*cacheWriter)(nil)
var _ = (*httputil.ReverseProxy)(nil)
