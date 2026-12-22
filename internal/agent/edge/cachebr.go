package edge

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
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
	cacheBrMin   = 1 << 10 // Traefik's own minimum (routing.compressSettings)
	cacheBrMax   = 8 << 20
	cacheBrLevel = 5 // as staticbundle's pre-compressed files
)

// brBody is shared across 304 refreshes while the headers still allow compression.
type brBody struct {
	claimed atomic.Bool
	body    atomic.Pointer[[]byte]
}

// brEligible: the stored representation may be compressed (RFC 9110 §8.4, RFC 9111 §5.2.2.6).
func brEligible(status int, h http.Header, size int64, encoding string) bool {
	return status == http.StatusOK && encoding == "" && size >= cacheBrMin && size <= cacheBrMax &&
		compressibleType(h.Get("Content-Type")) && !noTransform(h) &&
		h.Get("Content-Md5") == "" && h.Get("Digest") == "" && h.Get("Content-Digest") == "" && h.Get("Repr-Digest") == ""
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

// brFor returns ent's br body when the client names br and does not prefer the plain body. The
// first hit that could use one starts the compression and is served as stored.
func (c *edgeCache) brFor(r *http.Request, ent *cacheEntry) []byte {
	if ent.br == nil || noTransform(r.Header) {
		return nil
	}
	q, explicit, ok := encodingWeightHeader(r.Header, "br")
	if !ok || !explicit {
		return nil
	}
	if iq, iexp, iok := encodingWeightHeader(r.Header, ""); iok && iexp && iq > q {
		return nil
	}
	if b := ent.br.body.Load(); b != nil {
		return *b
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
	go func() {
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
	var out bytes.Buffer
	w := brotli.NewWriterLevel(&out, cacheBrLevel)
	if _, err := io.Copy(w, body); err != nil || w.Close() != nil {
		return
	}
	// Not worth a second copy: the claim stays, so it is not tried again.
	if int64(out.Len()) > ent.size*9/10 || int64(out.Len()) > c.st.threshold {
		return
	}
	b := bytes.Clone(out.Bytes())
	c.st.attachBr(ent, b)
}

// attachBr publishes the br body of ent and counts it in the memory tier.
func (s *cacheStore) attachBr(ent *cacheEntry, b []byte) {
	var toRemove []string
	s.mu.Lock()
	cur := s.entries[ent.key]
	n := int64(len(b))
	// Still stored (maybe refreshed), not evicted or replaced meanwhile. The copies of
	// disk-tier entries live in memory but not in its LRU, so they get a fixed share instead.
	if cur != nil && cur.br == ent.br && (!cur.disk || s.diskBrCost+n <= s.memLimit/4) {
		ent.br.body.Store(&b)
		s.memCost += n
		if cur.disk {
			s.diskBrCost += n
		}
		s.evict(&toRemove)
	}
	s.mu.Unlock()
	removeFiles(toRemove)
}

// trimDiskBr releases only the compressed copies on a budget cut, keeping the
// originals on disk. Readers may still hold a reference to the previous bytes.
func (s *cacheStore) trimDiskBr() {
	for el := s.diskLRU.Back(); el != nil && s.diskBrCost > s.memLimit/4; el = el.Prev() {
		e := el.Value.(*cacheEntry)
		if e.brBytes() > 0 {
			s.unchargeBr(e)
			e.br.body.Store(nil)
			e.br.claimed.Store(false)
		}
	}
}

func (s *cacheStore) unchargeBr(e *cacheEntry) {
	n := e.brBytes()
	s.memCost -= n
	if e.disk {
		s.diskBrCost -= n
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
