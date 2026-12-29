package edge

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/andybalholm/brotli"
)

// A cached body the application sent uncompressed is compressed once, in the background, and
// served that way from then on. Without it Traefik's compress middleware compresses the whole
// body again on every hit: far more CPU than the rest of the request together.
//
// One coding is enough: every current browser accepts br. Other clients get the stored body
// and Traefik still compresses it for them.
const (
	cacheBrMin   = 1 << 10              // Traefik's own minimum (routing.compressSettings)
	cacheBrMax   = 8 << 20
	brMaxBody    = cacheMemoryThreshold // cap stored compressed copies (512 KiB)
	cacheBrLevel = 5                    // as staticbundle's pre-compressed files
)

var errBrTooLarge = errors.New("brotli compressed output exceeds limit")

// brotliWriterPool reuses brotli.Writer encoder state across background compressions so each
// compression does not allocate a fresh multi-megabyte ring buffer and hash table.
var brotliWriterPool = sync.Pool{
	New: func() any {
		return brotli.NewWriterLevel(io.Discard, cacheBrLevel)
	},
}

type brLimitWriter struct {
	buf   bytes.Buffer
	limit int64
}

func (w *brLimitWriter) Write(p []byte) (int, error) {
	if int64(w.buf.Len())+int64(len(p)) > w.limit {
		return 0, errBrTooLarge
	}
	return w.buf.Write(p)
}

// brBody is shared across 304 refreshes while the headers still allow compression.
type brBody struct {
	claimed   atomic.Bool
	minBudget atomic.Int64 // minimum tier budget required after a budget rejection; 0: none
	body      atomic.Pointer[[]byte]
}

// brEligibleHeaders reports whether the response headers allow edge br compression, independent
// of final body length (used on MISS before streaming the body).
func brEligibleHeaders(status int, h http.Header, encoding string) bool {
	return status == http.StatusOK && encoding == "" &&
		compressibleType(h.Get("Content-Type")) && !noTransform(h) &&
		h.Get("Content-Md5") == "" && h.Get("Digest") == "" && h.Get("Content-Digest") == "" && h.Get("Repr-Digest") == ""
}

// brEligible: the stored representation may be compressed (RFC 9110 §8.4, RFC 9111 §5.2.2.6).
func brEligible(status int, h http.Header, size int64, encoding string) bool {
	return size >= cacheBrMin && size <= cacheBrMax && brEligibleHeaders(status, h, encoding)
}

// A 304 may change Cache-Control or supply a digest. A fresh slot when compression
// becomes legal again keeps an old in-flight compressor from publishing into it.
func (e *cacheEntry) updateBrEligibility() {
	if !brEligible(e.status, e.header, e.size, e.encoding) {
		e.br = nil
	} else if e.br == nil {
		e.br = &brBody{}
	}
}

func compressibleType(ct string) bool {
	mt, _, _ := strings.Cut(ct, ";")
	mt = strings.ToLower(strings.TrimSpace(mt))
	switch mt {
	case "text/event-stream":
		return false
	case "application/json", "application/javascript", "application/x-javascript", "application/xml", "application/wasm",
		"application/manifest+json", "application/graphql-response+json", "image/svg+xml", "font/ttf", "font/otf",
		"application/vnd.ms-fontobject", "application/x-ndjson":
		return true
	}
	return strings.HasPrefix(mt, "text/") || strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml")
}

// brPreferredWeight reports whether the request explicitly accepts br without no-transform
// and does not strictly prefer identity or another encoding Traefik can serve on the plain
// body (zstd, gzip).
func brPreferredWeight(h http.Header) (q float64, ok bool) {
	if len(h["Accept-Encoding"]) == 0 {
		return 0, false
	}
	if len(h["Cache-Control"]) > 0 && noTransform(h) {
		return 0, false
	}
	bq, explicit, bok := encodingWeightHeader(h, "br")
	if !bok || !explicit {
		return 0, false
	}
	if bq < 1.0 {
		for _, other := range [3]string{"", "zstd", "gzip"} {
			if oq, _, ook := encodingWeightHeader(h, other); ook && oq > bq {
				return 0, false
			}
		}
	}
	return bq, true
}

// brFor returns ent's br body when the client names br and does not prefer another encoding.
// The first hit that could use one starts the compression and is served as stored.
func (c *edgeCache) brFor(r *http.Request, ent *cacheEntry) []byte {
	if ent.br == nil {
		return nil
	}
	if _, ok := brPreferredWeight(r.Header); !ok {
		return nil
	}
	if b := ent.br.body.Load(); b != nil {
		return *b
	}
	if minB := ent.br.minBudget.Load(); minB > 0 {
		budget := c.st.memLimitAtomic.Load()
		if ent.disk {
			budget /= 4
		}
		if budget < minB {
			return nil
		}
	}
	if !ent.br.claimed.CompareAndSwap(false, true) {
		return nil
	}
	select {
	case c.compressing <- struct{}{}:
	default:
		ent.br.claimed.Store(false) // busy: a later hit tries again
		return nil
	}
	c.compressMu.Lock()
	if c.closed {
		c.compressMu.Unlock()
		<-c.compressing
		ent.br.claimed.Store(false)
		return nil
	}
	c.compressWG.Add(1)
	c.compressMu.Unlock()
	go func() {
		defer c.compressWG.Done()
		defer func() { <-c.compressing }()
		c.compress(ent)
	}()
	return nil
}

func (c *edgeCache) compress(ent *cacheEntry) {
	body, err := c.st.open(ent)
	if err != nil {
		return
	}
	defer body.Close()
	limit := min(ent.size*9/10, min(c.st.threshold, brMaxBody))
	if limit <= 0 {
		return
	}
	lw := brLimitWriter{limit: limit}
	w := brotliWriterPool.Get().(*brotli.Writer)
	w.Reset(&lw)
	_, err = io.Copy(w, body)
	if err == nil {
		err = w.Close()
	}
	w.Reset(io.Discard)
	brotliWriterPool.Put(w)
	// Not worth a second copy (or exceeded brMaxBody): the claim stays so it is not tried again.
	if err != nil {
		return
	}
	b := bytes.Clone(lw.buf.Bytes())
	c.st.attachBr(ent, b)
}

// attachBr publishes the br body of ent and counts it in the memory tier.
func (s *cacheStore) attachBr(ent *cacheEntry, b []byte) {
	var toRemove []string
	n := int64(len(b))
	sh := &s.shards[cacheShardIndex(ent.primary)]

	// Check whether ent is still live and eligible BEFORE evicting any cold disk-br copies,
	// so a stale background compressor (after refresh/eviction) can never evict live entries.
	sh.mu.RLock()
	cur := sh.entries[ent.key]
	stillValid := cur != nil && cur.br == ent.br && ent.br.body.Load() == nil
	isDisk := stillValid && cur.disk
	sh.mu.RUnlock()
	if !stillValid {
		return
	}

	if isDisk {
		// Serialize disk-br cap checks + trimming + publish so concurrent disk-br compressors
		// cannot race and overcommit the 25% memLimit cap.
		s.diskBrMu.Lock()
		memLim := s.memLimitAtomic.Load()
		budget := memLim / 4
		if n > budget {
			ent.br.minBudget.Store(n)
			ent.br.claimed.Store(false)
			s.diskBrMu.Unlock()
			return
		}
		// Re-verify liveness under diskBrMu before trimming cold entries.
		sh.mu.RLock()
		cur = sh.entries[ent.key]
		stillValid = cur != nil && cur.disk && cur.br == ent.br && ent.br.body.Load() == nil
		sh.mu.RUnlock()
		if !stillValid {
			s.diskBrMu.Unlock()
			return
		}
		if s.diskBrCost.Load()+n > budget {
			s.trimDiskBrToLocked(budget - n)
		}
		sh.mu.Lock()
		cur = sh.entries[ent.key]
		attached := false
		if cur != nil && cur.disk && cur.br == ent.br && ent.br.body.Load() == nil {
			budget = s.memLimitAtomic.Load() / 4
			if n > budget {
				ent.br.minBudget.Store(n)
				ent.br.claimed.Store(false)
			} else if s.diskBrCost.Load()+n <= budget {
				ent.br.minBudget.Store(0)
				ent.br.body.Store(&b)
				s.brBytes.Add(n)
				s.memCost.Add(n)
				s.diskBrCost.Add(n)
				attached = true
			} else {
				ent.br.claimed.Store(false)
			}
		}
		sh.mu.Unlock()
		s.diskBrMu.Unlock()
		if attached {
			s.evictGlobal(&toRemove)
			removeFiles(toRemove)
		}
		return
	}

	sh.mu.Lock()
	cur = sh.entries[ent.key]
	memLim := s.memLimitAtomic.Load()
	attached := false
	if cur != nil && !cur.disk && cur.br == ent.br && ent.br.body.Load() == nil {
		if cur.cost()+n > memLim {
			ent.br.minBudget.Store(cur.cost() + n)
			ent.br.claimed.Store(false)
		} else {
			ent.br.minBudget.Store(0)
			ent.br.body.Store(&b)
			s.brBytes.Add(n)
			s.memCost.Add(n)
			attached = true
		}
	}
	sh.mu.Unlock()
	if attached {
		s.evictGlobal(&toRemove)
		removeFiles(toRemove)
	}
}

// trimDiskBr releases only the compressed copies on a budget cut, keeping the
// originals on disk. Readers may still hold a reference to the previous bytes.
func (s *cacheStore) trimDiskBr() {
	s.diskBrMu.Lock()
	defer s.diskBrMu.Unlock()
	s.trimDiskBrToLocked(s.memLimitAtomic.Load() / 4)
}

// trimDiskBrToLocked evicts cold LRU disk-tier br copies across all 32 shards until
// diskBrCost <= target, locking at most one shard at a time. Caller holds s.diskBrMu.
func (s *cacheStore) trimDiskBrToLocked(target int64) {
	if target < 0 {
		target = 0
	}
	for s.diskBrCost.Load() > target {
		victimShard := -1
		var victimSeq int64
		var victim *cacheEntry
		for i := range s.shards {
			sh := &s.shards[i]
			sh.mu.RLock()
			for el := sh.diskLRU.Back(); el != nil; el = el.Prev() {
				e := el.Value.(*cacheEntry)
				if e.brBytes() > 0 {
					seq := atomic.LoadInt64(&e.touchSeq)
					if victimShard < 0 || seq < victimSeq {
						victimShard = i
						victimSeq = seq
						victim = e
					}
					break
				}
			}
			sh.mu.RUnlock()
		}
		if victimShard < 0 {
			break
		}
		sh := &s.shards[victimShard]
		sh.mu.Lock()
		if sh.entries[victim.key] == victim && victim.brBytes() > 0 {
			s.unchargeBr(victim)
			victim.br.body.Store(nil)
			victim.br.minBudget.Store(0)
			victim.br.claimed.Store(false)
		}
		sh.mu.Unlock()
	}
}

func (s *cacheStore) unchargeBr(e *cacheEntry) {
	n := e.brBytes()
	if n == 0 {
		return
	}
	s.brBytes.Add(-n)
	s.memCost.Add(-n)
	if e.disk {
		s.diskBrCost.Add(-n)
	}
}

// brBytes is what an entry's br body adds to the memory tier.
func (e *cacheEntry) brBytes() int64 {
	if e.br == nil {
		return 0
	}
	if b := e.br.body.Load(); b != nil {
		return int64(len(*b))
	}
	return 0
}

// brHeader turns a stored response's headers into those of its br representation. The ETag
// becomes weak: the bytes differ, the content does not (what nginx does), and every
// If-None-Match comparison is a weak one.
func brHeader(h http.Header, n int) {
	h.Set("Content-Encoding", "br")
	h.Set("Content-Length", strconv.Itoa(n))
	h.Del("Accept-Ranges")
	weakenETag(h)
}

func weakenETag(h http.Header) {
	if et := h.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
		h.Set("ETag", "W/"+et)
	}
}
