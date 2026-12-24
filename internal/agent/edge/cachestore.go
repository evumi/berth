package edge

import (
	"bytes"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	elem     *list.Element // in its tier's LRU
	disk     bool
	br       *brBody // compressed representation (cachebr.go); nil: not eligible
	touchGen int64   // cacheStore.lruGen when last placed/promoted (guarded by cacheStore.mu)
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

// cacheStore holds entries in a memory LRU and a disk LRU. An entry is in exactly one tier.
// Every method is safe for concurrent use. Disk writes and file unlinks execute outside mu.
type cacheStore struct {
	mu        sync.RWMutex
	entries   map[string]*cacheEntry   // by key
	primary   map[string][]*cacheEntry // variants by primary key
	memLRU    *list.List               // front = most recently used
	diskLRU   *list.List
	memBytes  int64
	diskBytes int64
	// brBytes is the total bytes of live br copies held in RAM (both memory-tier and disk-tier).
	brBytes int64
	// memCost is what the memory tier really holds: bodies, br copies, and each entry's headers,
	// keys and bookkeeping. Eviction goes by it: a redirect or 404 without a body costs over a
	// kilobyte, and counting bodies alone let such entries pile up without any limit.
	memCost int64
	// transfers are the buffers of responses still being received or sent (cachewriter.go). They
	// may take half of memLimit, and entries make room for them.
	transfers      int64
	diskBrCost     int64 // the part of memCost that is br copies of disk-tier entries
	lruGen         int64 // monotonic counter for sampled LRU promotion under s.mu
	memLimitAtomic atomic.Int64
	// storageDisk are the disk-tier bytes of storage-host entries, in all and per host: they
	// share half of the disk tier, so a busy bucket cannot push the applications' pages out.
	storageDisk int64
	hostDisk    map[string]int64
	memLimit    int64
	diskLimit   int64
	maxObject   int64
	threshold   int64
	dir         string // "" : no disk tier
	runID       string
	fileSeq     atomic.Uint64
	evictions   atomic.Int64
	log         *slog.Logger
}

func newCacheStore(dir string, log *slog.Logger) *cacheStore {
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	s := &cacheStore{entries: map[string]*cacheEntry{}, primary: map[string][]*cacheEntry{}, memLRU: list.New(), diskLRU: list.New(), hostDisk: map[string]int64{},
		memLimit: cacheMemoryDefault, diskLimit: cacheDiskDefault, maxObject: cacheMaxObjectDefault, threshold: cacheMemoryThreshold, dir: dir, runID: hex.EncodeToString(nonce[:]), log: log}
	s.memLimitAtomic.Store(cacheMemoryDefault)
	return s
}

// configure sets the tier limits (bytes) and evicts down to them. diskLimit 0 turns the disk
// tier off (its entries go).
func (s *cacheStore) configure(memLimit, diskLimit, maxObject int64) {
	var toRemove []string
	s.mu.Lock()
	s.memLimit, s.diskLimit, s.maxObject = memLimit, diskLimit, maxObject
	s.memLimitAtomic.Store(memLimit)
	s.trimDiskBr()
	s.evict(&toRemove)
	s.mu.Unlock()
	removeFiles(toRemove)
}

func (s *cacheStore) limits() (memLimit, diskLimit, maxObject int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.memLimit, s.diskLimit, s.maxObject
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
// request, marking it used. Runs under RLock so concurrent cache hits scale linearly across
// CPU cores, skipping LRU promotion for hot front/recent entries to avoid TryLock contention.
func (s *cacheStore) lookup(primary string, req http.Header) *cacheEntry {
	s.mu.RLock()
	variants := s.primary[primary]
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
		var lruLen int
		if found.disk {
			front, lruLen = s.diskLRU.Front(), s.diskLRU.Len()
		} else {
			front, lruLen = s.memLRU.Front(), s.memLRU.Len()
		}
		if front != found.elem {
			threshold := int64(min(16, max(1, lruLen/2)))
			needPromote = s.lruGen-found.touchGen >= threshold
		}
	}
	s.mu.RUnlock()
	if needPromote && s.mu.TryLock() {
		if s.entries[found.key] == found {
			s.touch(found)
		}
		s.mu.Unlock()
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

func (s *cacheStore) touch(e *cacheEntry) {
	if e.elem == nil {
		return
	}
	s.lruGen++
	e.touchGen = s.lruGen
	if e.disk {
		s.diskLRU.MoveToFront(e.elem)
	} else {
		s.memLRU.MoveToFront(e.elem)
	}
}

// put stores e (replacing the same variant). Bodies above the memory threshold go to disk;
// without a disk tier they are not stored. e.body must be set; put decides the tier.
// Disk writes and evicted file unlinks run outside s.mu so readers are never stalled on I/O.
func (s *cacheStore) put(e *cacheEntry) bool {
	e.key = varyKeyEnc(e.primary, e.vary, e.varyVals, e.encoding)
	e.size = int64(len(e.body))
	e.updateBrEligibility()

	// Fast pre-check under RLock so unstoreable objects never touch disk.
	s.mu.RLock()
	limit := s.maxObject
	if e.objLimit > 0 {
		limit = e.objLimit
	}
	needDisk := e.size > s.threshold
	dir := s.dir
	diskLimit := s.diskLimit
	storageShare := s.storageShare()
	tooManyVariants := false
	if e.maxVariants > 0 && s.entries[e.key] == nil && len(s.primary[e.primary]) >= e.maxVariants {
		tooManyVariants = true
	}
	s.mu.RUnlock()

	if e.size > limit || tooManyVariants {
		return false
	}
	if needDisk {
		if dir == "" || diskLimit <= 0 || e.size > diskLimit {
			return false
		}
		if e.storage && (e.size > storageShare || (e.hostDiskLimit > 0 && e.size > e.hostDiskLimit)) {
			return false
		}
		// Write body and meta to a unique generation path completely outside s.mu.
		if !s.writeDiskUnique(e, dir) {
			return false
		}
		e.body = nil
		e.disk = true
	}

	var toRemove []string
	s.mu.Lock()
	limit = s.maxObject
	if e.objLimit > 0 {
		limit = e.objLimit
	}
	if e.size > limit {
		s.mu.Unlock()
		if e.disk {
			removeEntryFiles(e.file)
		}
		return false
	}
	if e.disk {
		if s.dir == "" || s.diskLimit <= 0 || e.size > s.diskLimit {
			s.mu.Unlock()
			removeEntryFiles(e.file)
			return false
		}
	}
	if e.maxVariants > 0 {
		n := 0
		for _, v := range s.primary[e.primary] {
			if v.key != e.key {
				n++
			}
		}
		if n >= e.maxVariants {
			s.mu.Unlock()
			if e.disk {
				removeEntryFiles(e.file)
			}
			return false
		}
	}
	if e.disk && e.storage && !s.makeRoomStorage(e, &toRemove) {
		s.mu.Unlock()
		removeEntryFiles(e.file)
		removeFiles(toRemove)
		return false
	}
	if old := s.entries[e.key]; old != nil {
		s.remove(old, &toRemove)
	}
	s.entries[e.key] = e
	s.primary[e.primary] = append(s.primary[e.primary], e)
	s.lruGen++
	e.touchGen = s.lruGen
	if e.disk {
		e.elem = s.diskLRU.PushFront(e)
		s.diskBytes += e.size
		s.countStorageDisk(e, 1)
	} else {
		e.elem = s.memLRU.PushFront(e)
		s.memBytes += e.size
		s.memCost += e.cost()
	}
	s.evict(&toRemove)
	s.mu.Unlock()

	removeFiles(toRemove)
	return true
}

// storageShare is the node-wide disk-tier bytes storage-host entries may hold.
func (s *cacheStore) storageShare() int64 { return s.diskLimit / 2 }

func (s *cacheStore) countStorageDisk(e *cacheEntry, sign int64) {
	if !e.disk || !e.storage {
		return
	}
	s.storageDisk += sign * e.size
	if s.hostDisk[e.host] += sign * e.size; s.hostDisk[e.host] <= 0 {
		delete(s.hostDisk, e.host)
	}
}

// makeRoomStorage evicts the least recently used storage-host entries (the host's own first)
// until e fits its host's cap and the node-wide storage share; false when it never could
// (s.mu held).
func (s *cacheStore) makeRoomStorage(e *cacheEntry, toRemove *[]string) bool {
	share, hostCap := s.storageShare(), e.hostDiskLimit
	if e.size > share || hostCap > 0 && e.size > hostCap {
		return false
	}
	evict := func(over func() bool, only string) {
		for el := s.diskLRU.Back(); el != nil && over(); {
			prev := el.Prev()
			if x := el.Value.(*cacheEntry); x.storage && (only == "" || x.host == only) {
				s.remove(x, toRemove)
				s.evictions.Add(1)
			}
			el = prev
		}
	}
	if hostCap > 0 {
		evict(func() bool { return s.hostDisk[e.host]+e.size > hostCap }, e.host)
	}
	evict(func() bool { return s.storageDisk+e.size > share }, "")
	return true
}

// refresh replaces e with a copy carrying a 304's headers and freshness and returns it. An
// entry is never written once stored: requests serving e concurrently read its fields
// without the lock. The copy keeps e's body or file and its place in the LRU. When e is no
// longer in the store (evicted or replaced meanwhile) the copy is returned but not stored.
func (s *cacheStore) refresh(e *cacheEntry, header http.Header, storedAt time.Time, p cacheParams) *cacheEntry {
	s.mu.Lock()
	ne := *e
	ne.header, ne.storedAt, ne.initAge, ne.ttl, ne.swr, ne.sie, ne.etag, ne.lastMod = header, storedAt, p.initAge, p.ttl, p.swr, p.sie, p.etag, p.lastMod
	ne.fixedCost = 0
	ne.updateBrEligibility()
	if s.entries[e.key] != e {
		ne.elem = nil
		s.mu.Unlock()
		return &ne
	}
	s.entries[e.key] = &ne
	vs := s.primary[e.primary]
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
		s.memCost += ne.cost() - e.cost()
		s.evictMemory()
	}
	s.mu.Unlock()
	if ne.disk {
		s.writeMetaRefresh(&ne)
	}
	return &ne
}

// remove drops e from the in-memory index and records its disk file for deferred unlink (s.mu held).
func (s *cacheStore) remove(e *cacheEntry, toRemove *[]string) {
	if s.entries[e.key] != e {
		return
	}
	delete(s.entries, e.key)
	vs := s.primary[e.primary]
	for i, v := range vs {
		if v == e {
			vs = append(vs[:i], vs[i+1:]...)
			break
		}
	}
	if len(vs) == 0 {
		delete(s.primary, e.primary)
	} else {
		s.primary[e.primary] = vs
	}
	s.unchargeBr(e)
	if e.disk {
		s.diskLRU.Remove(e.elem)
		s.diskBytes -= e.size
		s.countStorageDisk(e, -1)
		if toRemove != nil && e.file != "" {
			*toRemove = append(*toRemove, e.file)
		}
	} else {
		s.memLRU.Remove(e.elem)
		s.memBytes -= e.size
		s.memCost -= e.cost()
	}
	e.elem = nil
}

// removeKey drops a single entry by key in O(1), unlinking disk files outside s.mu.
func (s *cacheStore) removeKey(key string) {
	var toRemove []string
	s.mu.Lock()
	if e := s.entries[key]; e != nil {
		s.remove(e, &toRemove)
	}
	s.mu.Unlock()
	removeFiles(toRemove)
}

// removeEntry drops e if it is still the active entry for e.key in O(1), unlinking outside s.mu.
func (s *cacheStore) removeEntry(e *cacheEntry) {
	if e == nil {
		return
	}
	var toRemove []string
	s.mu.Lock()
	if s.entries[e.key] == e {
		s.remove(e, &toRemove)
	}
	s.mu.Unlock()
	removeFiles(toRemove)
}

// evict trims both tiers to their limits, least recently used first (s.mu held).
func (s *cacheStore) evict(toRemove *[]string) {
	for s.diskBytes > s.diskLimit && s.diskLRU.Len() > 0 {
		s.remove(s.diskLRU.Back().Value.(*cacheEntry), toRemove)
		s.evictions.Add(1)
	}
	s.evictMemory()
}

// reserveTransfer charges n more bytes to a response buffer that already holds held. One buffer
// is always admitted, so an object larger than the budget (bound for disk) can still be cached.
func (s *cacheStore) reserveTransfer(held, n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transfers > held && s.transfers+n > s.memLimit/2 {
		return false
	}
	s.transfers += n
	s.evictMemory()
	return true
}

func (s *cacheStore) releaseTransfer(n int64) {
	s.mu.Lock()
	s.transfers -= n
	s.mu.Unlock()
}

func (s *cacheStore) evictMemory() {
	limit := s.memLimit - min(s.transfers, s.memLimit/2)
	for s.memCost > limit && s.memLRU.Len() > 0 {
		s.remove(s.memLRU.Back().Value.(*cacheEntry), nil)
		s.evictions.Add(1)
	}
}

// purge drops every entry keep returns false for; it returns how many went.
func (s *cacheStore) purge(keep func(*cacheEntry) bool) int {
	var toRemove []string
	s.mu.Lock()
	var gone []*cacheEntry
	for _, e := range s.entries {
		if !keep(e) {
			gone = append(gone, e)
		}
	}
	for _, e := range gone {
		s.remove(e, &toRemove)
	}
	s.mu.Unlock()
	removeFiles(toRemove)
	return len(gone)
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cacheStats{
		memBytes:    s.memBytes + s.brBytes,
		diskBytes:   s.diskBytes,
		memCost:     s.memCost,
		brBytes:     s.brBytes,
		diskBrBytes: s.diskBrCost,
		memEntries:  s.memLRU.Len(),
		diskEntries: s.diskLRU.Len(),
		evictions:   s.evictions.Load(),
	}
}

// storageHostStats is what one storage host's entries hold now, both tiers.
type storageHostStats struct{ bytes, entries int64 }

// storageHosts totals the storage-host entries per host. It walks the index, so it is for the
// heartbeat (every few seconds), not for a request.
func (s *cacheStore) storageHosts() map[string]storageHostStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out map[string]storageHostStats
	for _, e := range s.entries {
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
	s.mu.RLock()
	stillActive := s.entries[ne.key] == ne
	if stillActive {
		err = os.Rename(tmpPath, metaPath)
	}
	s.mu.RUnlock()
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
	s.mu.Lock()
	for _, e := range es {
		if old := s.entries[e.key]; old != nil {
			s.remove(old, &toRemove)
		}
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
			s.entries[e.key] = e
			s.primary[e.primary] = append(s.primary[e.primary], e)
			s.lruGen++
			e.touchGen = s.lruGen
			e.elem = s.memLRU.PushFront(e)
			s.memBytes += e.size
			s.memCost += e.cost()
			continue
		}
		s.entries[e.key] = e
		s.primary[e.primary] = append(s.primary[e.primary], e)
		s.lruGen++
		e.touchGen = s.lruGen
		e.elem = s.diskLRU.PushFront(e)
		s.diskBytes += e.size
		s.countStorageDisk(e, 1)
	}
	s.evict(&toRemove)
	s.mu.Unlock()
	removeFiles(toRemove)
}

// persistMemory saves the memory tier next to the disk tier when the edge stops, so an agent
// restart (every upgrade is one) does not start with an empty cache: load puts the entries
// back. Least recently used first, so the files' order is the LRU order load rebuilds. It
// returns how many entries were saved; without a cache directory nothing is.
func (s *cacheStore) persistMemory() int {
	s.mu.RLock()
	dir := s.dir
	if dir == "" {
		s.mu.RUnlock()
		return 0
	}
	snap := make([]cacheEntry, 0, s.memLRU.Len())
	for el := s.memLRU.Back(); el != nil; el = el.Prev() {
		// Copy: requests still being answered read e without the lock.
		snap = append(snap, *el.Value.(*cacheEntry))
	}
	s.mu.RUnlock()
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
