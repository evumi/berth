package edge

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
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
	key     string // primary key + the selected Vary values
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

	elem *list.Element // in its tier's LRU
	disk bool

	// A storage host's entry (storage.go). storage is persisted; the limits below are the
	// host's at the time the entry is stored and only matter to put.
	storage       bool
	objLimit      int64 // largest body (bytes); 0: the platform's
	maxVariants   int   // most variants of the primary key; 0: unbounded
	hostDiskLimit int64 // most disk-tier bytes of the host; 0: only the node-wide storage share
}

// age is the entry's current age (RFC 9111 §4.2.3).
func (e *cacheEntry) age(now time.Time) time.Duration {
	return e.initAge + max(0, now.Sub(e.storedAt))
}

// cacheStore holds entries in a memory LRU and a disk LRU. An entry is in exactly one tier.
// Every method is safe for concurrent use.
type cacheStore struct {
	mu        sync.RWMutex
	entries   map[string]*cacheEntry   // by key
	primary   map[string][]*cacheEntry // variants by primary key
	memLRU    *list.List               // front = most recently used
	diskLRU   *list.List
	memBytes  int64
	diskBytes int64
	// storageDisk are the disk-tier bytes of storage-host entries, in all and per host: they
	// share half of the disk tier, so a busy bucket cannot push the applications' pages out.
	storageDisk int64
	hostDisk    map[string]int64
	memLimit    int64
	diskLimit   int64
	maxObject   int64
	threshold   int64
	dir         string // "" : no disk tier
	evictions   atomic.Int64
	log         *slog.Logger
}

func newCacheStore(dir string, log *slog.Logger) *cacheStore {
	return &cacheStore{entries: map[string]*cacheEntry{}, primary: map[string][]*cacheEntry{}, memLRU: list.New(), diskLRU: list.New(), hostDisk: map[string]int64{},
		memLimit: cacheMemoryDefault, diskLimit: cacheDiskDefault, maxObject: cacheMaxObjectDefault, threshold: cacheMemoryThreshold, dir: dir, log: log}
}

// configure sets the tier limits (bytes) and evicts down to them. diskLimit 0 turns the disk
// tier off (its entries go).
func (s *cacheStore) configure(memLimit, diskLimit, maxObject int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memLimit, s.diskLimit, s.maxObject = memLimit, diskLimit, maxObject
	s.evict()
}

func (s *cacheStore) limits() (memLimit, diskLimit, maxObject int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.memLimit, s.diskLimit, s.maxObject
}

// cacheKey is the primary key: host, deployment, method and the canonical path?query (query
// pairs sorted, so parameter order does not split the cache).
func cacheKey(host, deploy, method, path, rawQuery string) string {
	var b strings.Builder
	b.WriteString(host)
	b.WriteByte(0)
	b.WriteString(deploy)
	b.WriteByte(0)
	b.WriteString(method)
	b.WriteByte(0)
	b.WriteString(path)
	if rawQuery != "" {
		pairs := strings.Split(rawQuery, "&")
		sort.Strings(pairs)
		b.WriteByte('?')
		b.WriteString(strings.Join(pairs, "&"))
	}
	return b.String()
}

// varyValues are the request's values of the Vary names, joined the way a cache compares them.
func varyValues(h http.Header, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.Join(h.Values(n), ", ")
	}
	return out
}

func varyKey(primary string, names, vals []string) string {
	var b strings.Builder
	b.WriteString(primary)
	for i := range names {
		b.WriteByte(0)
		b.WriteString(names[i])
		b.WriteByte('=')
		b.WriteString(vals[i])
	}
	return b.String()
}

// lookup returns the variant of primary whose Vary values match the request, marking it used.
// Runs under RLock so concurrent cache hits scale linearly across CPU cores, promoting LRU
// order with a non-blocking TryLock.
func (s *cacheStore) lookup(primary string, req http.Header) *cacheEntry {
	s.mu.RLock()
	var found *cacheEntry
	for _, e := range s.primary[primary] {
		if slicesEqual(varyValues(req, e.vary), e.varyVals) {
			found = e
			break
		}
	}
	s.mu.RUnlock()
	if found != nil && s.mu.TryLock() {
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
	if e.disk {
		s.diskLRU.MoveToFront(e.elem)
	} else {
		s.memLRU.MoveToFront(e.elem)
	}
}

// put stores e (replacing the same variant). Bodies above the memory threshold go to disk;
// without a disk tier they are not stored. e.body must be set; put decides the tier.
func (s *cacheStore) put(e *cacheEntry) bool {
	e.key = varyKey(e.primary, e.vary, e.varyVals)
	e.size = int64(len(e.body))
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := s.maxObject
	if e.objLimit > 0 {
		limit = e.objLimit
	}
	if e.size > limit {
		return false
	}
	// The old variant goes first: its files sit at the same hashed path the new body is
	// written to, and removing it after the write would unlink the new body.
	if old := s.entries[e.key]; old != nil {
		s.remove(old)
	}
	if e.maxVariants > 0 {
		n := 0
		for _, v := range s.primary[e.primary] {
			if v.key != e.key {
				n++
			}
		}
		if n >= e.maxVariants {
			return false
		}
	}
	if e.size > s.threshold {
		if s.dir == "" || s.diskLimit <= 0 || e.size > s.diskLimit {
			return false
		}
		if e.storage && !s.makeRoomStorage(e) {
			return false
		}
		if !s.writeDisk(e) {
			return false
		}
		e.body = nil
		e.disk = true
	}
	s.entries[e.key] = e
	s.primary[e.primary] = append(s.primary[e.primary], e)
	if e.disk {
		e.elem = s.diskLRU.PushFront(e)
		s.diskBytes += e.size
		s.countStorageDisk(e, 1)
	} else {
		e.elem = s.memLRU.PushFront(e)
		s.memBytes += e.size
	}
	s.evict()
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
func (s *cacheStore) makeRoomStorage(e *cacheEntry) bool {
	share, hostCap := s.storageShare(), e.hostDiskLimit
	if e.size > share || hostCap > 0 && e.size > hostCap {
		return false
	}
	evict := func(over func() bool, only string) {
		for el := s.diskLRU.Back(); el != nil && over(); {
			prev := el.Prev()
			if x := el.Value.(*cacheEntry); x.storage && (only == "" || x.host == only) {
				s.remove(x)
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
	ne := *e
	ne.header, ne.storedAt, ne.initAge, ne.ttl, ne.swr, ne.sie, ne.etag, ne.lastMod = header, storedAt, p.initAge, p.ttl, p.swr, p.sie, p.etag, p.lastMod
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[e.key] != e {
		ne.elem = nil
		return &ne
	}
	s.entries[e.key] = &ne
	vs := s.primary[e.primary]
	for i, v := range vs {
		if v == e {
			vs[i] = &ne
		}
	}
	if e.elem != nil {
		e.elem.Value = &ne
	}
	if ne.disk {
		s.writeMeta(&ne)
	}
	return &ne
}

// remove drops e (s.mu held).
func (s *cacheStore) remove(e *cacheEntry) {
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
	if e.disk {
		s.diskLRU.Remove(e.elem)
		s.diskBytes -= e.size
		s.countStorageDisk(e, -1)
		_ = os.Remove(e.file)
		_ = os.Remove(strings.TrimSuffix(e.file, ".body") + ".meta")
	} else {
		s.memLRU.Remove(e.elem)
		s.memBytes -= e.size
	}
	e.elem = nil
}

// evict trims both tiers to their limits, least recently used first (s.mu held).
func (s *cacheStore) evict() {
	for s.memBytes > s.memLimit && s.memLRU.Len() > 0 {
		s.remove(s.memLRU.Back().Value.(*cacheEntry))
		s.evictions.Add(1)
	}
	for s.diskBytes > s.diskLimit && s.diskLRU.Len() > 0 {
		s.remove(s.diskLRU.Back().Value.(*cacheEntry))
		s.evictions.Add(1)
	}
}

// purge drops every entry keep returns false for; it returns how many went.
func (s *cacheStore) purge(keep func(*cacheEntry) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var gone []*cacheEntry
	for _, e := range s.entries {
		if !keep(e) {
			gone = append(gone, e)
		}
	}
	for _, e := range gone {
		s.remove(e)
	}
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
	memEntries, diskEntries int
	evictions               int64
}

func (s *cacheStore) stats() cacheStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cacheStats{memBytes: s.memBytes, diskBytes: s.diskBytes, memEntries: s.memLRU.Len(), diskEntries: s.diskLRU.Len(), evictions: s.evictions.Load()}
}

// storageHostStats is what one storage host's entries hold now, both tiers.
type storageHostStats struct{ bytes, entries int64 }

// storageHosts totals the storage-host entries per host. It walks the index, so it is for the
// heartbeat (every few seconds), not for a request.
func (s *cacheStore) storageHosts() map[string]storageHostStats {
	s.mu.Lock()
	defer s.mu.Unlock()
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
		return io.NopCloser(strings.NewReader(string(e.body))), nil
	}
	return os.Open(e.file)
}

// Disk tier. <dir>/<hash>.body holds the body, <dir>/<hash>.meta the JSON metadata; the meta
// is written last, so a meta file means a complete body. Files are 0600 in a 0700 directory.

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
	h := sha256.Sum256([]byte(key))
	return filepath.Join(s.dir, hex.EncodeToString(h[:16]))
}

// writeDisk writes body then meta (s.mu held; e.body set).
func (s *cacheStore) writeDisk(e *cacheEntry) bool {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		s.log.Warn("edge cache: disk tier unavailable", "err", err)
		return false
	}
	base := s.base(e.key)
	e.file = base + ".body"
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

func (s *cacheStore) writeMeta(e *cacheEntry) bool {
	m := cacheMeta{Key: e.key, Primary: e.primary, Host: e.host, Deploy: e.deploy, Path: e.path, Status: e.status, Header: e.header, Size: e.size,
		StoredAt: e.storedAt, InitAge: int64(e.initAge), TTL: int64(e.ttl), SWR: int64(e.swr), SIE: int64(e.sie), Vary: e.vary, VaryVals: e.varyVals,
		Encoding: e.encoding, ETag: e.etag, LastMod: e.lastMod, Storage: e.storage}
	b, err := json.Marshal(m)
	if err == nil {
		err = atomicfile.Write(strings.TrimSuffix(e.file, ".body")+".meta", b, 0o600)
	}
	if err != nil {
		s.log.Warn("edge cache: write metadata", "err", err)
		return false
	}
	return true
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
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range es {
		if old := s.entries[e.key]; old != nil {
			s.remove(old)
		}
		// A body small enough for the memory tier was saved by persistMemory when the last
		// process stopped: it goes back to memory, and its files go (an entry is in one tier).
		if e.size <= s.threshold {
			body, err := os.ReadFile(e.file)
			_ = os.Remove(e.file)
			_ = os.Remove(strings.TrimSuffix(e.file, ".body") + ".meta")
			if err != nil || int64(len(body)) != e.size {
				continue
			}
			e.body, e.file, e.disk = body, "", false
			s.entries[e.key] = e
			s.primary[e.primary] = append(s.primary[e.primary], e)
			e.elem = s.memLRU.PushFront(e)
			s.memBytes += e.size
			continue
		}
		s.entries[e.key] = e
		s.primary[e.primary] = append(s.primary[e.primary], e)
		e.elem = s.diskLRU.PushFront(e)
		s.diskBytes += e.size
		s.countStorageDisk(e, 1)
	}
	s.evict()
}

// persistMemory saves the memory tier next to the disk tier when the edge stops, so an agent
// restart (every upgrade is one) does not start with an empty cache: load puts the entries
// back. Least recently used first, so the files' order is the LRU order load rebuilds. It
// returns how many entries were saved; without a cache directory nothing is.
func (s *cacheStore) persistMemory() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		return 0
	}
	n := 0
	for el := s.memLRU.Back(); el != nil; el = el.Prev() {
		e := el.Value.(*cacheEntry)
		// A copy: requests still being answered read e without the lock.
		saved := *e
		if s.writeDisk(&saved) {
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
	if m.Key != varyKey(m.Primary, m.Vary, m.VaryVals) || s.base(m.Key)+".meta" != metaPath {
		return nil, false
	}
	return &cacheEntry{key: m.Key, primary: m.Primary, host: m.Host, deploy: m.Deploy, path: m.Path, status: m.Status, header: m.Header, file: bodyPath, size: m.Size,
		storedAt: m.StoredAt, initAge: time.Duration(m.InitAge), ttl: time.Duration(m.TTL), swr: time.Duration(m.SWR), sie: time.Duration(m.SIE),
		vary: m.Vary, varyVals: m.VaryVals, encoding: m.Encoding, etag: m.ETag, lastMod: m.LastMod, disk: true, storage: m.Storage}, true
}
