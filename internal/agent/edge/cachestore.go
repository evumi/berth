package edge

import (
	"bytes"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/maphash"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/atomicfile"
)

// Cache sizing defaults (docs/EDGE-CACHE.md "Storage").
const (
	cacheMemoryDefault    = 256 << 20
	cacheDiskDefault      = 2048 << 20
	cacheMaxObjectDefault = 8 << 20
	// cacheMemoryThreshold: bodies above it live on disk only.
	cacheMemoryThreshold = 512 << 10
)

// cacheEntry is one stored response (one variant of a primary key).
type cacheEntry struct {
	key     string // primary key + the selected Vary values + Content-Encoding
	primary string
	host    string
	deploy  string
	path    string // escaped request path, for prefix purges
	status  int
	header  http.Header
	body    []byte // memory tier; nil on disk
	file    string // disk tier body path
	size    int64

	storedAt time.Time     // response time
	initAge  time.Duration // corrected initial age (RFC 9111 §4.2.3)
	ttl      time.Duration
	swr      time.Duration
	sie      time.Duration // <0: the response did not say
	vary     []string      // canonical header names, Accept-Encoding excluded
	varyVals []string      // the stored request's values, aligned with vary
	encoding string        // Content-Encoding ("" for identity)
	etag     string
	lastMod  string

	elem     *list.Element // in its shard's tier LRU
	disk     bool
	br       *brBody // compressed representation (cachebr.go); nil: not eligible
	touchGen int64   // cacheShard.lruGen when last placed/promoted (guarded by shard.mu)
	touchSeq int64   // global monotonic sequence from cacheStore.lruSeq for cross-shard LRU eviction
	// fixedCost caches cost() for this version of the headers.
	fixedCost int64

	// A storage host's entry (storage.go). storage is persisted; the limits below are the
	// host's at the time the entry is stored and only matter to put.
	storage       bool
	objLimit      int64 // largest body (bytes); 0: the platform's
	maxVariants   int   // most variants of the primary key; 0: unbounded
	hostDiskLimit int64 // most disk-tier bytes of the host; 0: only the node-wide storage share
}

// entryOverhead is an entry's fixed bookkeeping: the struct, its map and list slots, header
// slices. Measured at about 1.3 KiB for a redirect with three headers, keys included.
const entryOverhead = 768

// cost is what a memory-tier entry holds in RAM, its br copy excluded. The fields it reads
// never change once the entry is stored, except the headers a 304 refreshes (see refresh).
func (e *cacheEntry) cost() int64 {
	if e.fixedCost == 0 {
		n := e.size + entryOverhead + int64(len(e.key)+len(e.primary)+len(e.path)+len(e.host))
		for k, vs := range e.header {
			n += int64(len(k))
			for _, v := range vs {
				n += int64(len(v)) + 16
			}
		}
		e.fixedCost = n
	}
	return e.fixedCost
}

// age is the entry's current age (RFC 9111 §4.2.3).
func (e *cacheEntry) age(now time.Time) time.Duration {
	return e.initAge + max(0, now.Sub(e.storedAt))
}

// cloneEntry copies all immutable/metadata fields of e while reading touchSeq atomically
// so refresh and persistMemory never race with lock-free lookup promotions.
func cloneEntry(e *cacheEntry) cacheEntry {
	return cacheEntry{
		key:           e.key,
		primary:       e.primary,
		host:          e.host,
		deploy:        e.deploy,
		path:          e.path,
		status:        e.status,
		header:        e.header,
		body:          e.body,
		file:          e.file,
		size:          e.size,
		storedAt:      e.storedAt,
		initAge:       e.initAge,
		ttl:           e.ttl,
		swr:           e.swr,
		sie:           e.sie,
		vary:          e.vary,
		varyVals:      e.varyVals,
		encoding:      e.encoding,
		etag:          e.etag,
		lastMod:       e.lastMod,
		elem:          e.elem,
		disk:          e.disk,
		br:            e.br,
		touchGen:      e.touchGen,
		touchSeq:      atomic.LoadInt64(&e.touchSeq),
		fixedCost:     e.fixedCost,
		storage:       e.storage,
		objLimit:      e.objLimit,
		maxVariants:   e.maxVariants,
		hostDiskLimit: e.hostDiskLimit,
	}
}

const cacheShardCount = 32

type cacheShard struct {
	mu      sync.RWMutex
	entries map[string]*cacheEntry   // by key
	primary map[string][]*cacheEntry // variants by primary key
	memLRU  *list.List               // front = most recently used
	diskLRU *list.List
	lruGen  int64
	_       [64]byte // cache-line padding to avoid false sharing across cores
}

// cacheStore holds entries in a 32-shard memory LRU and disk LRU partitioned by FNV hash
// of the primary key. An entry is in exactly one tier and one shard. Every method is safe
// for concurrent use. Disk writes and file unlinks execute outside shard locks, and cross-
// shard evictions lock at most one shard at a time so deadlocks are impossible.
type cacheStore struct {
	shards [cacheShardCount]cacheShard

	memBytes    atomic.Int64
	diskBytes   atomic.Int64
	// brBytes is the total bytes of live br copies held in RAM (both memory-tier and disk-tier).
	brBytes atomic.Int64
	// memCost is what the memory tier really holds: bodies, br copies, and each entry's headers,
	// keys and bookkeeping. Eviction goes by it: a redirect or 404 without a body costs over a
	// kilobyte, and counting bodies alone let such entries pile up without any limit.
	memCost     atomic.Int64
	diskBrCost  atomic.Int64 // the part of memCost that is br copies of disk-tier entries
	memEntries  atomic.Int64
	diskEntries atomic.Int64
	_           [112]byte    // isolate lruSeq on its own 128B cache line for hot read-only hits
	lruSeq      atomic.Int64 // global monotonic sequence for cross-shard LRU victim selection
	_           [120]byte

	// transfers are the buffers of responses still being received or sent (cachewriter.go). They
	// may take half of memLimit, and entries make room for them.
	transferMu      sync.Mutex
	transfers       int64
	transfersAtomic atomic.Int64

	// storageDisk are the disk-tier bytes of storage-host entries, in all and per host: they
	// share half of the disk tier, so a busy bucket cannot push the applications' pages out.
	storageDisk    atomic.Int64
	storageEvictMu sync.Mutex // serializes storage-host disk budget reservation + eviction
	diskBrMu       sync.Mutex // serializes disk-tier brotli 25% cap trim + attach
	hostDiskMu     sync.Mutex
	hostDisk       map[string]int64

	configureMu     sync.Mutex
	memLimitAtomic  atomic.Int64
	diskLimitAtomic atomic.Int64
	maxObjectAtomic atomic.Int64
	threshold       int64
	dir             string // "" : no disk tier
	runID           string
	fileSeq         atomic.Uint64
	evictions       atomic.Int64
	log             *slog.Logger
}

var cacheShardSeed = maphash.MakeSeed()

func cacheShardIndex(primary string) int {
	return int(maphash.String(cacheShardSeed, primary) & (cacheShardCount - 1))
}

func newCacheStore(dir string, log *slog.Logger) *cacheStore {
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	s := &cacheStore{
		hostDisk:  map[string]int64{},
		threshold: cacheMemoryThreshold,
		dir:       dir,
		runID:     hex.EncodeToString(nonce[:]),
		log:       log,
	}
	for i := range s.shards {
		s.shards[i].entries = map[string]*cacheEntry{}
		s.shards[i].primary = map[string][]*cacheEntry{}
		s.shards[i].memLRU = list.New()
		s.shards[i].diskLRU = list.New()
	}
	s.memLimitAtomic.Store(cacheMemoryDefault)
	s.diskLimitAtomic.Store(cacheDiskDefault)
	s.maxObjectAtomic.Store(cacheMaxObjectDefault)
	return s
}

// configure sets the tier limits (bytes) and evicts down to them. diskLimit 0 turns the disk
// tier off (its entries go).
func (s *cacheStore) configure(memLimit, diskLimit, maxObject int64) {
	var toRemove []string
	s.configureMu.Lock()
	s.memLimitAtomic.Store(memLimit)
	s.diskLimitAtomic.Store(diskLimit)
	s.maxObjectAtomic.Store(maxObject)
	s.configureMu.Unlock()
	s.trimDiskBr()
	s.evictGlobal(&toRemove)
	removeFiles(toRemove)
}

func (s *cacheStore) limits() (memLimit, diskLimit, maxObject int64) {
	return s.memLimitAtomic.Load(), s.diskLimitAtomic.Load(), s.maxObjectAtomic.Load()
}

// cacheKey is the primary key: host, deployment, method and the canonical path?query (query
// pairs sorted by name, so parameter order does not split the cache). Pairs of the same name
// keep their order: it means something to the application (?sort=name&sort=date).
func cacheKey(host, deploy, method, path, rawQuery string) string {
	var b strings.Builder
	b.Grow(len(host) + len(deploy) + len(method) + len(path) + len(rawQuery) + 4)
	b.WriteString(host)
	b.WriteByte(0)
	b.WriteString(deploy)
	b.WriteByte(0)
	b.WriteString(method)
	b.WriteByte(0)
	b.WriteString(path)
	if rawQuery != "" {
		pairs := strings.Split(rawQuery, "&")
		if len(pairs) > 1 {
			slices.SortStableFunc(pairs, func(a, b string) int { return strings.Compare(queryName(a), queryName(b)) })
		}
		b.WriteByte('?')
		b.WriteString(strings.Join(pairs, "&"))
	}
	return b.String()
}

// queryName is the decoded name of a query pair, as the application compares names.
func queryName(pair string) string {
	name, _, _ := strings.Cut(pair, "=")
	if strings.ContainsAny(name, "%+") {
		if n, err := url.QueryUnescape(name); err == nil {
			return n
		}
	}
	return name
}

// varyValues are the request's values of the Vary names, joined the way a cache compares them.
func varyValues(h http.Header, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, len(names))
	for i, n := range names {
		vs := h[n]
		if len(vs) == 1 {
			out[i] = vs[0]
		} else if len(vs) > 1 {
			out[i] = strings.Join(vs, ", ")
		}
	}
	return out
}

func varyMatches(h http.Header, names, vals []string) bool {
	if len(names) != len(vals) {
		return false
	}
	if len(names) == 0 {
		return true
	}
	for i, n := range names {
		var vs []string
		if h != nil {
			vs = h[n]
		}
		switch len(vs) {
		case 0:
			if vals[i] != "" {
				return false
			}
		case 1:
			if vs[0] != vals[i] {
				return false
			}
		default:
			if strings.Join(vs, ", ") != vals[i] {
				return false
			}
		}
	}
	return true
}

func varyKey(primary string, names, vals []string) string {
	return varyKeyEnc(primary, names, vals, "")
}

func varyKeyEnc(primary string, names, vals []string, encoding string) string {
	if len(names) == 0 && encoding == "" {
		return primary
	}
	var b strings.Builder
	b.WriteString(primary)
	for i := range names {
		b.WriteByte(0)
		b.WriteString(names[i])
		b.WriteByte('=')
		b.WriteString(vals[i])
	}
	if encoding != "" {
		b.WriteByte(0)
		b.WriteString("enc=")
		b.WriteString(encoding)
	}
	return b.String()
}

// entryEncodingWeight returns the best acceptable (q, explicit, rank) that e can serve to req,
// considering both its stored encoding and any ready synthesized br copy.
func entryEncodingWeight(req http.Header, e *cacheEntry) (q float64, exp bool, rank int, ok bool) {
	q, exp, ok = encodingWeightHeader(req, e.encoding)
	if ok {
		rank = encodingRank(e.encoding)
	}
	if e.br != nil && e.br.body.Load() != nil {
		if bq, bok := brPreferredWeight(req); bok {
			brRank := encodingRank("br")
			if !ok || bq > q || (bq == q && (!exp || brRank > rank)) {
				return bq, true, brRank, true
			}
		}
	}
	return q, exp, rank, ok
}

// lookup returns the best variant of primary whose Vary values and Content-Encoding match the
// request, marking it used. Runs under a single shard's RLock so concurrent cache hits scale
// linearly across CPU cores, skipping LRU promotion for hot front/recent entries to avoid
// TryLock contention.
func (s *cacheStore) lookup(primary string, req http.Header) *cacheEntry {
	sh := &s.shards[cacheShardIndex(primary)]
	sh.mu.RLock()
	variants := sh.primary[primary]
	var found *cacheEntry
	if len(variants) == 1 {
		e := variants[0]
		if varyMatches(req, e.vary, e.varyVals) {
			if _, _, _, ok := entryEncodingWeight(req, e); ok {
				found = e
			}
		}
	} else if len(variants) > 1 {
		var bestQ float64
		var bestExp bool
		var bestRank int
		for _, e := range variants {
			if !varyMatches(req, e.vary, e.varyVals) {
				continue
			}
			q, exp, rank, ok := entryEncodingWeight(req, e)
			if !ok {
				continue
			}
			if found == nil || q > bestQ || (q == bestQ && (exp && !bestExp || exp == bestExp && rank > bestRank)) {
				found = e
				bestQ, bestExp, bestRank = q, exp, rank
			}
		}
	}
	needPromote := false
	if found != nil && found.elem != nil {
		var front *list.Element
		if found.disk {
			front = sh.diskLRU.Front()
		} else {
			front = sh.memLRU.Front()
		}
		if front == found.elem {
			// Invariant: touchSeq stays strictly monotonic from Front -> Back inside every shard.
			// Fast path: if found already holds the latest global touchSeq, return with zero
			// writes and zero extra atomic loads so parallel hot-key reads stay L1-shared.
			if curSeq := s.lruSeq.Load(); curSeq != atomic.LoadInt64(&found.touchSeq) {
				totalTier := s.memEntries.Load()
				if found.disk {
					totalTier = s.diskEntries.Load()
				}
				globalThreshold := min(int64(16), max(int64(1), totalTier/2))
				if curSeq-atomic.LoadInt64(&found.touchSeq) >= globalThreshold {
					atomic.StoreInt64(&found.touchSeq, s.lruSeq.Add(1))
				}
			}
		} else {
			var back *list.Element
			var lruLen int
			if found.disk {
				back, lruLen = sh.diskLRU.Back(), sh.diskLRU.Len()
			} else {
				back, lruLen = sh.memLRU.Back(), sh.memLRU.Len()
			}
			// Only update touchSeq alongside MoveToFront inside touchLocked so Back() is ALWAYS
			// the minimum touchSeq in its shard. Always promote a hit on the LRU tail.
			threshold := int64(min(16, max(1, lruLen/2)))
			needPromote = found.elem == back || sh.lruGen-found.touchGen >= threshold
		}
	}
	sh.mu.RUnlock()
	if needPromote && sh.mu.TryLock() {
		if sh.entries[found.key] == found {
			s.touchLocked(sh, found)
		}
		sh.mu.Unlock()
	}
	return found
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *cacheStore) touchLocked(sh *cacheShard, e *cacheEntry) {
	if e.elem == nil {
		return
	}
	sh.lruGen++
	e.touchGen = sh.lruGen
	atomic.StoreInt64(&e.touchSeq, s.lruSeq.Add(1))
	if e.disk {
		sh.diskLRU.MoveToFront(e.elem)
	} else {
		sh.memLRU.MoveToFront(e.elem)
	}
}

// put stores e (replacing the same variant). Bodies above the memory threshold go to disk;
// without a disk tier they are not stored. e.body must be set; put decides the tier.
// Disk writes and evicted file unlinks run outside shard locks so readers are never stalled.
func (s *cacheStore) put(e *cacheEntry) bool {
	e.key = varyKeyEnc(e.primary, e.vary, e.varyVals, e.encoding)
	e.size = int64(len(e.body))
	e.updateBrEligibility()

	sh := &s.shards[cacheShardIndex(e.primary)]

	// Fast pre-check using atomic limits + single-shard RLock so unstoreable objects never touch disk.
	limit := s.maxObjectAtomic.Load()
	if e.objLimit > 0 {
		limit = e.objLimit
	}
	if e.size > limit {
		return false
	}
	if e.maxVariants > 0 {
		sh.mu.RLock()
		tooMany := sh.entries[e.key] == nil && len(sh.primary[e.primary]) >= e.maxVariants
		sh.mu.RUnlock()
		if tooMany {
			return false
		}
	}
	needDisk := e.size > s.threshold
	dir := s.dir
	diskLimit := s.diskLimitAtomic.Load()
	storageShare := s.storageShare()
	if needDisk {
		if dir == "" || diskLimit <= 0 || e.size > diskLimit {
			return false
		}
		if e.storage && (e.size > storageShare || (e.hostDiskLimit > 0 && e.size > e.hostDiskLimit)) {
			return false
		}
		// Write body and meta to a unique generation path completely outside shard locks.
		if !s.writeDiskUnique(e, dir) {
			return false
		}
		e.body = nil
		e.disk = true
	}

	var toRemove []string
	storageLocked := false
	if e.disk && e.storage {
		// Serialize storage-host disk eviction + insertion so concurrent storage writers
		// cannot race and overcommit the 50% storage share or per-host disk cap.
		s.storageEvictMu.Lock()
		storageLocked = true
		if !s.makeRoomStorage(e, &toRemove) {
			s.storageEvictMu.Unlock()
			removeEntryFiles(e.file)
			removeFiles(toRemove)
			return false
		}
	}

	sh.mu.Lock()
	limit = s.maxObjectAtomic.Load()
	if e.objLimit > 0 {
		limit = e.objLimit
	}
	if e.size > limit {
		sh.mu.Unlock()
		if storageLocked {
			s.storageEvictMu.Unlock()
		}
		if e.disk {
			removeEntryFiles(e.file)
		}
		removeFiles(toRemove)
		return false
	}
	if e.disk {
		if s.dir == "" || s.diskLimitAtomic.Load() <= 0 || e.size > s.diskLimitAtomic.Load() {
			sh.mu.Unlock()
			if storageLocked {
				s.storageEvictMu.Unlock()
			}
			removeEntryFiles(e.file)
			removeFiles(toRemove)
			return false
		}
	}
	if e.maxVariants > 0 {
		n := 0
		for _, v := range sh.primary[e.primary] {
			if v.key != e.key {
				n++
			}
		}
		if n >= e.maxVariants {
			sh.mu.Unlock()
			if storageLocked {
				s.storageEvictMu.Unlock()
			}
			if e.disk {
				removeEntryFiles(e.file)
			}
			removeFiles(toRemove)
			return false
		}
	}
	if old := sh.entries[e.key]; old != nil {
		s.removeLocked(sh, old, &toRemove)
	}
	sh.entries[e.key] = e
	sh.primary[e.primary] = append(sh.primary[e.primary], e)
	sh.lruGen++
	e.touchGen = sh.lruGen
	atomic.StoreInt64(&e.touchSeq, s.lruSeq.Add(1))
	if e.disk {
		e.elem = sh.diskLRU.PushFront(e)
		s.diskBytes.Add(e.size)
		s.diskEntries.Add(1)
		s.countStorageDisk(e, 1)
	} else {
		e.elem = sh.memLRU.PushFront(e)
		s.memBytes.Add(e.size)
		s.memCost.Add(e.cost())
		s.memEntries.Add(1)
	}
	sh.mu.Unlock()
	if storageLocked {
		s.storageEvictMu.Unlock()
	}

	s.evictGlobal(&toRemove)
	removeFiles(toRemove)
	return true
}

// storageShare is the node-wide disk-tier bytes storage-host entries may hold.
func (s *cacheStore) storageShare() int64 { return s.diskLimitAtomic.Load() / 2 }

func (s *cacheStore) countStorageDisk(e *cacheEntry, sign int64) {
	if !e.disk || !e.storage {
		return
	}
	s.storageDisk.Add(sign * e.size)
	s.hostDiskMu.Lock()
	if s.hostDisk[e.host] += sign * e.size; s.hostDisk[e.host] <= 0 {
		delete(s.hostDisk, e.host)
	}
	s.hostDiskMu.Unlock()
}

func (s *cacheStore) hostDiskUsed(host string) int64 {
	s.hostDiskMu.Lock()
	n := s.hostDisk[host]
	s.hostDiskMu.Unlock()
	return n
}

// evictOldestStorage removes the globally least-recently-used storage-host disk entry
// (filtered to onlyHost when non-empty) by locking at most one shard at a time.
func (s *cacheStore) evictOldestStorage(onlyHost string, toRemove *[]string) bool {
	for {
		victimShard := -1
		var victimSeq int64
		var victim *cacheEntry
		for i := range s.shards {
			sh := &s.shards[i]
			sh.mu.RLock()
			for el := sh.diskLRU.Back(); el != nil; el = el.Prev() {
				x := el.Value.(*cacheEntry)
				if x.storage && (onlyHost == "" || x.host == onlyHost) {
					seq := atomic.LoadInt64(&x.touchSeq)
					if victimShard < 0 || seq < victimSeq {
						victimShard = i
						victimSeq = seq
						victim = x
					}
					break // LRU tail first: earlier entries in this shard are newer
				}
			}
			sh.mu.RUnlock()
		}
		if victimShard < 0 {
			return false
		}
		sh := &s.shards[victimShard]
		sh.mu.Lock()
		if sh.entries[victim.key] == victim {
			s.removeLocked(sh, victim, toRemove)
			s.evictions.Add(1)
			sh.mu.Unlock()
			return true
		}
		sh.mu.Unlock()
	}
}

// makeRoomStorage evicts the least recently used storage-host entries (the host's own first)
// until e fits its host's cap and the node-wide storage share; false when it never could.
func (s *cacheStore) makeRoomStorage(e *cacheEntry, toRemove *[]string) bool {
	share, hostCap := s.storageShare(), e.hostDiskLimit
	if e.size > share || hostCap > 0 && e.size > hostCap {
		return false
	}
	if hostCap > 0 {
		for s.hostDiskUsed(e.host)+e.size > hostCap {
			if !s.evictOldestStorage(e.host, toRemove) {
				break
			}
		}
	}
	for s.storageDisk.Load()+e.size > share {
		if !s.evictOldestStorage("", toRemove) {
			break
		}
	}
	return true
}

// refresh replaces e with a copy carrying a 304's headers and freshness and returns it. An
// entry is never written once stored: requests serving e concurrently read its fields
// without the lock. The copy keeps e's body or file and its place in the LRU. When e is no
// longer in the store (evicted or replaced meanwhile) the copy is returned but not stored.
func (s *cacheStore) refresh(e *cacheEntry, header http.Header, storedAt time.Time, p cacheParams) *cacheEntry {
	sh := &s.shards[cacheShardIndex(e.primary)]
	sh.mu.Lock()
	ne := cloneEntry(e)
	ne.header, ne.storedAt, ne.initAge, ne.ttl, ne.swr, ne.sie, ne.etag, ne.lastMod = header, storedAt, p.initAge, p.ttl, p.swr, p.sie, p.etag, p.lastMod
	ne.fixedCost = 0
	ne.updateBrEligibility()
	if sh.entries[e.key] != e {
		ne.elem = nil
		sh.mu.Unlock()
		return &ne
	}
	sh.entries[e.key] = &ne
	vs := sh.primary[e.primary]
	for i, v := range vs {
		if v == e {
			vs[i] = &ne
		}
	}
	if ne.elem != nil {
		ne.elem.Value = &ne
	}
	if ne.br != e.br {
		s.unchargeBr(e)
	}
	if !ne.disk {
		s.memCost.Add(ne.cost() - e.cost())
	}
	sh.mu.Unlock()
	if !ne.disk {
		s.evictMemoryGlobal()
	} else {
		s.writeMetaRefresh(&ne)
	}
	return &ne
}

// removeLocked drops e from sh's index and records its disk file for deferred unlink (sh.mu held).
func (s *cacheStore) removeLocked(sh *cacheShard, e *cacheEntry, toRemove *[]string) {
	if sh.entries[e.key] != e {
		return
	}
	delete(sh.entries, e.key)
	vs := sh.primary[e.primary]
	for i, v := range vs {
		if v == e {
			vs = append(vs[:i], vs[i+1:]...)
			break
		}
	}
	if len(vs) == 0 {
		delete(sh.primary, e.primary)
	} else {
		sh.primary[e.primary] = vs
	}
	s.unchargeBr(e)
	if e.disk {
		sh.diskLRU.Remove(e.elem)
		s.diskBytes.Add(-e.size)
		s.diskEntries.Add(-1)
		s.countStorageDisk(e, -1)
		if toRemove != nil && e.file != "" {
			*toRemove = append(*toRemove, e.file)
		}
	} else {
		sh.memLRU.Remove(e.elem)
		s.memBytes.Add(-e.size)
		s.memCost.Add(-e.cost())
		s.memEntries.Add(-1)
	}
	e.elem = nil
}

// removeKeyPrimary drops a single entry in O(1) using its known primary key.
func (s *cacheStore) removeKeyPrimary(primary, key string) {
	var toRemove []string
	sh := &s.shards[cacheShardIndex(primary)]
	sh.mu.Lock()
	if e := sh.entries[key]; e != nil {
		s.removeLocked(sh, e, &toRemove)
	}
	sh.mu.Unlock()
	removeFiles(toRemove)
}

// removeKey drops a single entry by key, checking the direct primary shard first.
func (s *cacheStore) removeKey(key string) {
	var toRemove []string
	direct := cacheShardIndex(key)
	sh := &s.shards[direct]
	sh.mu.Lock()
	if e := sh.entries[key]; e != nil {
		s.removeLocked(sh, e, &toRemove)
		sh.mu.Unlock()
		removeFiles(toRemove)
		return
	}
	sh.mu.Unlock()
	// Key may include Vary/encoding suffix whose primary hashed to another shard.
	for i := range s.shards {
		if i == direct {
			continue
		}
		sh := &s.shards[i]
		sh.mu.RLock()
		_, ok := sh.entries[key]
		sh.mu.RUnlock()
		if !ok {
			continue
		}
		sh.mu.Lock()
		if e := sh.entries[key]; e != nil {
			s.removeLocked(sh, e, &toRemove)
		}
		sh.mu.Unlock()
		break
	}
	removeFiles(toRemove)
}

// removeEntry drops e if it is still the active entry for e.key in O(1), unlinking outside locks.
func (s *cacheStore) removeEntry(e *cacheEntry) {
	if e == nil {
		return
	}
	var toRemove []string
	sh := &s.shards[cacheShardIndex(e.primary)]
	sh.mu.Lock()
	if sh.entries[e.key] == e {
		s.removeLocked(sh, e, &toRemove)
	}
	sh.mu.Unlock()
	removeFiles(toRemove)
}

// evictGlobal trims both tiers to their limits, globally least recently used first across
// all 32 shards, locking at most one shard at a time.
func (s *cacheStore) evictGlobal(toRemove *[]string) {
	for s.diskBytes.Load() > s.diskLimitAtomic.Load() && s.diskEntries.Load() > 0 {
		victimShard := -1
		var victimSeq int64
		for i := range s.shards {
			sh := &s.shards[i]
			sh.mu.RLock()
			if el := sh.diskLRU.Back(); el != nil {
				seq := atomic.LoadInt64(&el.Value.(*cacheEntry).touchSeq)
				if victimShard < 0 || seq < victimSeq {
					victimShard = i
					victimSeq = seq
				}
			}
			sh.mu.RUnlock()
		}
		if victimShard < 0 {
			break
		}
		sh := &s.shards[victimShard]
		sh.mu.Lock()
		if el := sh.diskLRU.Back(); el != nil && s.diskBytes.Load() > s.diskLimitAtomic.Load() {
			s.removeLocked(sh, el.Value.(*cacheEntry), toRemove)
			s.evictions.Add(1)
		}
		sh.mu.Unlock()
	}
	s.evictMemoryGlobal()
}

// reserveTransfer charges n more bytes to a response buffer that already holds held. One buffer
// is always admitted, so an object larger than the budget (bound for disk) can still be cached.
func (s *cacheStore) reserveTransfer(held, n int64) bool {
	s.transferMu.Lock()
	memLimit := s.memLimitAtomic.Load()
	if s.transfers > held && s.transfers+n > memLimit/2 {
		s.transferMu.Unlock()
		return false
	}
	s.transfers += n
	s.transfersAtomic.Store(s.transfers)
	s.transferMu.Unlock()
	s.evictMemoryGlobal()
	return true
}

func (s *cacheStore) releaseTransfer(n int64) {
	s.transferMu.Lock()
	s.transfers -= n
	s.transfersAtomic.Store(s.transfers)
	s.transferMu.Unlock()
}

func (s *cacheStore) memEffectiveLimit() int64 {
	memLim := s.memLimitAtomic.Load()
	tr := s.transfersAtomic.Load()
	return memLim - min(tr, memLim/2)
}

func (s *cacheStore) evictMemoryGlobal() {
	for s.memCost.Load() > s.memEffectiveLimit() && s.memEntries.Load() > 0 {
		victimShard := -1
		var victimSeq int64
		for i := range s.shards {
			sh := &s.shards[i]
			sh.mu.RLock()
			if el := sh.memLRU.Back(); el != nil {
				seq := atomic.LoadInt64(&el.Value.(*cacheEntry).touchSeq)
				if victimShard < 0 || seq < victimSeq {
					victimShard = i
					victimSeq = seq
				}
			}
			sh.mu.RUnlock()
		}
		if victimShard < 0 {
			break
		}
		sh := &s.shards[victimShard]
		sh.mu.Lock()
		if el := sh.memLRU.Back(); el != nil && s.memCost.Load() > s.memEffectiveLimit() {
			s.removeLocked(sh, el.Value.(*cacheEntry), nil)
			s.evictions.Add(1)
		}
		sh.mu.Unlock()
	}
}

// purge drops every entry keep returns false for; it returns how many went.
func (s *cacheStore) purge(keep func(*cacheEntry) bool) int {
	var toRemove []string
	total := 0
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		var gone []*cacheEntry
		for _, e := range sh.entries {
			if !keep(e) {
				gone = append(gone, e)
			}
		}
		for _, e := range gone {
			s.removeLocked(sh, e, &toRemove)
		}
		total += len(gone)
		sh.mu.Unlock()
	}
	removeFiles(toRemove)
	return total
}

func (s *cacheStore) purgeAll() int { return s.purge(func(*cacheEntry) bool { return false }) }

func (s *cacheStore) purgeHost(host string) int {
	return s.purge(func(e *cacheEntry) bool { return e.host != host })
}

func (s *cacheStore) purgePrefix(host, prefix string) int {
	return s.purge(func(e *cacheEntry) bool { return e.host != host || !strings.HasPrefix(e.path, prefix) })
}

type cacheStats struct {
	memBytes, diskBytes     int64
	memCost, brBytes        int64
	diskBrBytes             int64
	memEntries, diskEntries int
	evictions               int64
}

func (s *cacheStore) stats() cacheStats {
	br := s.brBytes.Load()
	return cacheStats{
		memBytes:    s.memBytes.Load() + br,
		diskBytes:   s.diskBytes.Load(),
		memCost:     s.memCost.Load(),
		brBytes:     br,
		diskBrBytes: s.diskBrCost.Load(),
		memEntries:  int(s.memEntries.Load()),
		diskEntries: int(s.diskEntries.Load()),
		evictions:   s.evictions.Load(),
	}
}

// Helper inspection methods for white-box tests across the 32 shards.
func (s *cacheStore) getEntry(key string) *cacheEntry {
	direct := cacheShardIndex(key)
	sh := &s.shards[direct]
	sh.mu.RLock()
	e := sh.entries[key]
	sh.mu.RUnlock()
	if e != nil {
		return e
	}
	for i := range s.shards {
		if i == direct {
			continue
		}
		sh := &s.shards[i]
		sh.mu.RLock()
		e = sh.entries[key]
		sh.mu.RUnlock()
		if e != nil {
			return e
		}
	}
	return nil
}

func (s *cacheStore) allEntries() []*cacheEntry {
	var out []*cacheEntry
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		for _, e := range sh.entries {
			out = append(out, e)
		}
		sh.mu.RUnlock()
	}
	return out
}

func (s *cacheStore) variantCount() int {
	n := 0
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		for _, vs := range sh.primary {
			n += len(vs)
		}
		sh.mu.RUnlock()
	}
	return n
}

func (s *cacheStore) newestMemEntry() *cacheEntry {
	var best *cacheEntry
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		if el := sh.memLRU.Front(); el != nil {
			e := el.Value.(*cacheEntry)
			if best == nil || atomic.LoadInt64(&e.touchSeq) > atomic.LoadInt64(&best.touchSeq) {
				best = e
			}
		}
		sh.mu.RUnlock()
	}
	return best
}

// storageHostStats is what one storage host's entries hold now, both tiers.
type storageHostStats struct{ bytes, entries int64 }

// storageHosts totals the storage-host entries per host. It walks the index, so it is for the
// heartbeat (every few seconds), not for a request.
func (s *cacheStore) storageHosts() map[string]storageHostStats {
	var out map[string]storageHostStats
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		for _, e := range sh.entries {
			if !e.storage {
				continue
			}
			if out == nil {
				out = map[string]storageHostStats{}
			}
			h := out[e.host]
			h.bytes += e.size
			h.entries++
			out[e.host] = h
		}
		sh.mu.RUnlock()
	}
	return out
}

// open returns the body. A disk body that is gone (evicted meanwhile) is an error.
func (s *cacheStore) open(e *cacheEntry) (io.ReadCloser, error) {
	if !e.disk {
		return io.NopCloser(bytes.NewReader(e.body)), nil
	}
	return os.Open(e.file)
}

// Disk tier. <dir>/<hash>[-<gen>].body holds the body, <dir>/<hash>[-<gen>].meta the JSON
// metadata; the meta is written last, so a meta file means a complete body. Files are 0600
// in a 0700 directory.

type cacheMeta struct {
	Key      string      `json:"key"`
	Primary  string      `json:"primary"`
	Host     string      `json:"host"`
	Deploy   string      `json:"deploy"`
	Path     string      `json:"path"`
	Status   int         `json:"status"`
	Header   http.Header `json:"header"`
	Size     int64       `json:"size"`
	StoredAt time.Time   `json:"stored_at"`
	InitAge  int64       `json:"init_age_ns"`
	TTL      int64       `json:"ttl_ns"`
	SWR      int64       `json:"swr_ns"`
	SIE      int64       `json:"sie_ns"`
	Vary     []string    `json:"vary"`
	VaryVals []string    `json:"vary_vals"`
	Encoding string      `json:"encoding"`
	ETag     string      `json:"etag"`
	LastMod  string      `json:"last_mod"`
	Storage  bool        `json:"storage,omitempty"`
}

func (s *cacheStore) base(key string) string {
	return cacheBase(s.dir, key)
}

func cacheBase(dir, key string) string {
	h := sha256.Sum256([]byte(key))
	return filepath.Join(dir, hex.EncodeToString(h[:16]))
}

func metaPathOf(bodyFile string) string {
	return strings.TrimSuffix(bodyFile, ".body") + ".meta"
}

func removeEntryFiles(bodyFile string) {
	if bodyFile == "" {
		return
	}
	_ = os.Remove(bodyFile)
	_ = os.Remove(metaPathOf(bodyFile))
}

func removeFiles(files []string) {
	for _, f := range files {
		removeEntryFiles(f)
	}
}

// writeDiskUnique writes body then meta to a generation-unique path outside s.mu.
func (s *cacheStore) writeDiskUnique(e *cacheEntry, dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.log.Warn("edge cache: disk tier unavailable", "err", err)
		return false
	}
	seq := s.fileSeq.Add(1)
	stem := cacheBase(dir, e.key) + "-" + s.runID + "-" + strconv.FormatUint(seq, 36)
	e.file = stem + ".body"
	if err := atomicfile.Write(e.file, e.body, 0o600); err != nil {
		s.log.Warn("edge cache: write body", "err", err)
		return false
	}
	if !s.writeMeta(e) {
		_ = os.Remove(e.file)
		return false
	}
	return true
}

func marshalMeta(e *cacheEntry) ([]byte, error) {
	m := cacheMeta{Key: e.key, Primary: e.primary, Host: e.host, Deploy: e.deploy, Path: e.path, Status: e.status, Header: e.header, Size: e.size,
		StoredAt: e.storedAt, InitAge: int64(e.initAge), TTL: int64(e.ttl), SWR: int64(e.swr), SIE: int64(e.sie), Vary: e.vary, VaryVals: e.varyVals,
		Encoding: e.encoding, ETag: e.etag, LastMod: e.lastMod, Storage: e.storage}
	return json.Marshal(m)
}

func (s *cacheStore) writeMeta(e *cacheEntry) bool {
	b, err := marshalMeta(e)
	if err == nil {
		err = atomicfile.Write(metaPathOf(e.file), b, 0o600)
	}
	if err != nil {
		s.log.Warn("edge cache: write metadata", "err", err)
		return false
	}
	return true
}

// writeMetaRefresh stages refreshed metadata outside s.mu, then commits under RLock only if
// ne is still active so a concurrent eviction/removal cannot be left with an orphan .meta file.
func (s *cacheStore) writeMetaRefresh(ne *cacheEntry) {
	b, err := marshalMeta(ne)
	if err != nil {
		s.log.Warn("edge cache: write metadata", "err", err)
		return
	}
	metaPath := metaPathOf(ne.file)
	tmp, err := os.CreateTemp(filepath.Dir(metaPath), ".tmp-meta-*")
	if err != nil {
		s.log.Warn("edge cache: write metadata", "err", err)
		return
	}
	tmpPath := tmp.Name()
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		s.log.Warn("edge cache: write metadata", "err", err)
		return
	}
	sh := &s.shards[cacheShardIndex(ne.primary)]
	sh.mu.RLock()
	stillActive := sh.entries[ne.key] == ne
	if stillActive {
		err = os.Rename(tmpPath, metaPath)
	}
	sh.mu.RUnlock()
	if !stillActive {
		_ = os.Remove(tmpPath)
	} else if err != nil {
		_ = os.Remove(tmpPath)
		s.log.Warn("edge cache: write metadata", "err", err)
	}
}

// load rebuilds the disk index from the metadata files. Corrupt or truncated entries and
// stray files are removed. The LRU order after a restart is by stored time.
func (s *cacheStore) load() {
	if s.dir == "" {
		return
	}
	names, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.log.Warn("edge cache: read disk tier", "err", err)
		return
	}
	var es []*cacheEntry
	bodies := map[string]bool{}
	for _, n := range names {
		if !n.IsDir() && strings.HasPrefix(n.Name(), ".tmp-meta-") {
			_ = os.Remove(filepath.Join(s.dir, n.Name()))
			continue
		}
		if strings.HasSuffix(n.Name(), ".body") {
			bodies[n.Name()] = true
		}
	}
	for _, n := range names {
		if !strings.HasSuffix(n.Name(), ".meta") {
			continue
		}
		path := filepath.Join(s.dir, n.Name())
		body := strings.TrimSuffix(path, ".meta") + ".body"
		delete(bodies, filepath.Base(body))
		e, ok := s.readMeta(path, body)
		if !ok {
			_ = os.Remove(path)
			_ = os.Remove(body)
			continue
		}
		es = append(es, e)
	}
	for b := range bodies { // a body without metadata never completed
		_ = os.Remove(filepath.Join(s.dir, b))
	}
	sort.Slice(es, func(i, j int) bool { return es[i].storedAt.Before(es[j].storedAt) })
	var toRemove []string
	for _, e := range es {
		sh := &s.shards[cacheShardIndex(e.primary)]
		// A body small enough for the memory tier was saved by persistMemory when the last
		// process stopped: it goes back to memory, and its files go (an entry is in one tier).
		if e.size <= s.threshold {
			body, err := os.ReadFile(e.file)
			_ = os.Remove(e.file)
			_ = os.Remove(metaPathOf(e.file))
			if err != nil || int64(len(body)) != e.size {
				continue
			}
			e.body, e.file, e.disk = body, "", false
			sh.mu.Lock()
			if old := sh.entries[e.key]; old != nil {
				s.removeLocked(sh, old, &toRemove)
			}
			sh.entries[e.key] = e
			sh.primary[e.primary] = append(sh.primary[e.primary], e)
			sh.lruGen++
			e.touchGen = sh.lruGen
			atomic.StoreInt64(&e.touchSeq, s.lruSeq.Add(1))
			e.elem = sh.memLRU.PushFront(e)
			s.memBytes.Add(e.size)
			s.memCost.Add(e.cost())
			s.memEntries.Add(1)
			sh.mu.Unlock()
			continue
		}
		sh.mu.Lock()
		if old := sh.entries[e.key]; old != nil {
			s.removeLocked(sh, old, &toRemove)
		}
		sh.entries[e.key] = e
		sh.primary[e.primary] = append(sh.primary[e.primary], e)
		sh.lruGen++
		e.touchGen = sh.lruGen
		atomic.StoreInt64(&e.touchSeq, s.lruSeq.Add(1))
		e.elem = sh.diskLRU.PushFront(e)
		s.diskBytes.Add(e.size)
		s.diskEntries.Add(1)
		s.countStorageDisk(e, 1)
		sh.mu.Unlock()
	}
	s.evictGlobal(&toRemove)
	removeFiles(toRemove)
}

// persistMemory saves the memory tier next to the disk tier when the edge stops, so an agent
// restart (every upgrade is one) does not start with an empty cache: load puts the entries
// back. Least recently used first, so the files' order is the LRU order load rebuilds. It
// returns how many entries were saved; without a cache directory nothing is.
func (s *cacheStore) persistMemory() int {
	dir := s.dir
	if dir == "" {
		return 0
	}
	var snap []cacheEntry
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		for el := sh.memLRU.Back(); el != nil; el = el.Prev() {
			// Copy: requests still being answered read e without the lock.
			snap = append(snap, cloneEntry(el.Value.(*cacheEntry)))
		}
		sh.mu.RUnlock()
	}
	// Preserve global LRU order (oldest first) across shards.
	sort.Slice(snap, func(i, j int) bool { return snap[i].touchSeq < snap[j].touchSeq })
	n := 0
	for i := range snap {
		if s.writeDiskUnique(&snap[i], dir) {
			n++
		}
	}
	return n
}

func (s *cacheStore) readMeta(metaPath, bodyPath string) (*cacheEntry, bool) {
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, false
	}
	var m cacheMeta
	if json.Unmarshal(b, &m) != nil || m.Key == "" || m.Primary == "" || m.Host == "" || m.Status == 0 || m.Header == nil || len(m.Vary) != len(m.VaryVals) {
		return nil, false
	}
	st, err := os.Stat(bodyPath)
	if err != nil || st.Size() != m.Size || m.Size < 0 {
		return nil, false
	}
	expectedBase := s.base(m.Key)
	validName := metaPath == expectedBase+".meta" || (strings.HasPrefix(metaPath, expectedBase+"-") && strings.HasSuffix(metaPath, ".meta"))
	if m.Key != varyKeyEnc(m.Primary, m.Vary, m.VaryVals, m.Encoding) || !validName {
		return nil, false
	}
	e := &cacheEntry{key: m.Key, primary: m.Primary, host: m.Host, deploy: m.Deploy, path: m.Path, status: m.Status, header: m.Header, file: bodyPath, size: m.Size,
		storedAt: m.StoredAt, initAge: time.Duration(m.InitAge), ttl: time.Duration(m.TTL), swr: time.Duration(m.SWR), sie: time.Duration(m.SIE),
		vary: m.Vary, varyVals: m.VaryVals, encoding: m.Encoding, etag: m.ETag, lastMod: m.LastMod, disk: true, storage: m.Storage}
	e.updateBrEligibility()
	return e, true
}
