package edge

import (
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cacheAbortDrain is how long a client may take to read what was buffered of a response whose
// origin broke off.
const cacheAbortDrain = 5 * time.Second

// cacheWriter sits between the reverse proxy and the client. decide runs at WriteHeader with
// the response headers; in tee mode the body is buffered (up to limit) for the store, and a
// second goroutine (pump) sends the buffer to the client. The origin is therefore read at its
// own pace: a client that reads slowly delays neither the store nor the requests waiting for
// the entry. w is nil for a background revalidation (nothing goes to a client).
type cacheWriter struct {
	w        http.ResponseWriter
	hdr      http.Header
	decide   func(status int, h http.Header) cacheAction
	flight   *cacheFlight // told when the store decision is known (nil: none waiting)
	limit    int64
	room     *cacheStore // whose memory budget the buffer is charged to (nil: none)
	act      cacheAction
	wrote    bool
	status   int
	overflow bool // the response cannot be stored after all
	noRoom   bool // ... because the memory budget is taken, not because of the response
	declared int64
	reserved int64

	// Shared with pump, guarded by mu. Bytes of buf are never changed once appended.
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	flush  bool
	eof    bool          // nothing more is appended
	err    error         // the client's write error
	pumped chan struct{} // closed when pump ends; nil: not started
}

func newCacheWriter(w http.ResponseWriter, limit int64, flight *cacheFlight, decide func(int, http.Header) cacheAction) *cacheWriter {
	hdr := http.Header{}
	if w != nil {
		hdr = w.Header().Clone()
	}
	cw := &cacheWriter{w: w, hdr: hdr, limit: limit, flight: flight, decide: decide}
	cw.cond = sync.NewCond(&cw.mu)
	return cw
}

func (cw *cacheWriter) Header() http.Header { return cw.hdr }

func (cw *cacheWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		if cw.w != nil {
			cw.w.WriteHeader(code)
		}
		return
	}
	if cw.wrote {
		return
	}
	cw.wrote, cw.status = true, code
	cw.act = cw.decide(code, cw.hdr)
	if cw.act == actTee {
		if cl, err := strconv.ParseInt(cw.hdr.Get("Content-Length"), 10, 64); err == nil && cl > 0 {
			cw.declared = cl
		}
	}
	if cw.flight != nil && cw.act != actTee {
		cw.flight.decide(false)
	}
	if cw.act == actDiscard || cw.w == nil {
		return
	}
	dst := cw.w.Header()
	clear(dst)
	maps.Copy(dst, cw.hdr)
	cw.w.WriteHeader(code)
	if cw.act == actTee {
		cw.pumped = make(chan struct{})
		go cw.pump()
	}
}

func (cw *cacheWriter) Write(p []byte) (int, error) {
	if !cw.wrote {
		cw.WriteHeader(http.StatusOK)
	}
	if cw.act == actTee && !cw.overflow {
		if cw.append(p) {
			cw.mu.Lock()
			err := cw.err
			cw.mu.Unlock()
			if err != nil {
				return 0, err
			}
			return len(p), nil
		}
		// Not storable: tell the followers first, then go on without the buffer.
		cw.overflow = true
		if cw.flight != nil {
			cw.flight.decide(false)
		}
		if err := cw.drain(); err != nil {
			return 0, err
		}
	}
	if cw.act == actDiscard || cw.w == nil {
		return len(p), nil
	}
	return cw.w.Write(p)
}

// append buffers p, or reports that the response outgrew the object limit or the memory budget.
func (cw *cacheWriter) append(p []byte) bool {
	need := int64(len(cw.buf) + len(p)) // only this goroutine changes buf
	if need > cw.limit {
		return false
	}
	if have := int64(cap(cw.buf)); need > have {
		size := max(need, 2*have, 4<<10)
		if cw.declared >= need {
			// The whole of a small body at once, never more than was announced.
			size = min(max(size, 64<<10), cw.declared)
		}
		size = min(size, cw.limit)
		if cw.room != nil && !cw.room.reserveTransfer(cw.reserved, size-have) {
			cw.noRoom = true
			return false
		}
		cw.reserved += size - have
		grown := make([]byte, len(cw.buf), size)
		copy(grown, cw.buf)
		cw.mu.Lock()
		cw.buf = grown
		cw.mu.Unlock()
	}
	cw.mu.Lock()
	cw.buf = append(cw.buf, p...)
	cw.cond.Signal()
	cw.mu.Unlock()
	return true
}

// pump sends the buffer to the client as it fills.
func (cw *cacheWriter) pump() {
	defer close(cw.pumped)
	sent := 0
	for {
		cw.mu.Lock()
		for sent == len(cw.buf) && !cw.flush && !cw.eof {
			cw.cond.Wait()
		}
		chunk, flush := cw.buf[sent:], cw.flush
		cw.flush = false
		cw.mu.Unlock()
		if len(chunk) == 0 && !flush {
			return
		}
		if len(chunk) > 0 {
			if _, err := cw.w.Write(chunk); err != nil {
				cw.mu.Lock()
				cw.err = err
				cw.mu.Unlock()
				return
			}
			sent += len(chunk)
		}
		if flush {
			_ = http.NewResponseController(cw.w).Flush()
		}
	}
}

// waitPump ends the pump once the client has the whole buffer. After it the caller owns w again.
func (cw *cacheWriter) waitPump() error {
	if cw.pumped == nil {
		return nil
	}
	cw.mu.Lock()
	cw.eof = true
	cw.cond.Signal()
	cw.mu.Unlock()
	<-cw.pumped
	return cw.err
}

// drain sends what is buffered and gives the buffer back.
func (cw *cacheWriter) drain() error {
	err := cw.waitPump()
	cw.buf = nil
	cw.release()
	return err
}

// release gives the buffer's share of the memory budget back.
func (cw *cacheWriter) release() {
	if cw.room != nil && cw.reserved > 0 {
		cw.room.releaseTransfer(cw.reserved)
	}
	cw.reserved = 0
}

// close waits until the client has read the buffered body. It must run before the handler
// returns, panics included. proxied is false when the reverse proxy panicked: the response is
// broken, and a client that does not read must not hold the handler for it.
func (cw *cacheWriter) close(proxied bool) {
	if !proxied && cw.pumped != nil {
		_ = http.NewResponseController(cw.w).SetWriteDeadline(time.Now().Add(cacheAbortDrain))
	}
	_ = cw.drain()
	if proxied {
		cw.forwardTrailers()
	}
}

func (cw *cacheWriter) Flush() {
	if !cw.wrote || cw.act == actDiscard || cw.w == nil {
		return
	}
	if cw.pumped != nil && !cw.overflow {
		cw.mu.Lock()
		cw.flush = true
		cw.cond.Signal()
		cw.mu.Unlock()
		return
	}
	_ = http.NewResponseController(cw.w).Flush()
}

// Unwrap lets ResponseController reach the client connection (upgrades hijack it).
func (cw *cacheWriter) Unwrap() http.ResponseWriter { return cw.w }

// checkTrailers runs once the body is complete: undeclared trailers cannot be represented in a
// cache entry.
func (cw *cacheWriter) checkTrailers() {
	for field := range cw.hdr {
		if strings.HasPrefix(field, http.TrailerPrefix) {
			cw.overflow = true
			return
		}
	}
}

// forwardTrailers copies fields populated after WriteHeader by ReverseProxy.
func (cw *cacheWriter) forwardTrailers() {
	if cw.w == nil || cw.act == actDiscard || !cw.wrote {
		return
	}
	for _, line := range cw.hdr.Values("Trailer") {
		for field := range strings.SplitSeq(line, ",") {
			field = http.CanonicalHeaderKey(strings.TrimSpace(field))
			if field == "" || isBerthClientHeader(field) {
				continue
			}
			if values, ok := cw.hdr[field]; ok {
				cw.w.Header()[field] = append([]string(nil), values...)
			}
		}
	}
	for field, values := range cw.hdr {
		if name, ok := strings.CutPrefix(field, http.TrailerPrefix); ok && !isBerthClientHeader(name) {
			cw.w.Header()[field] = append([]string(nil), values...)
		}
	}
}

// stored says whether a complete body was buffered for the store.
func (cw *cacheWriter) stored() bool { return cw.wrote && cw.act == actTee && !cw.overflow }
