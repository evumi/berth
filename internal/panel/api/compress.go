package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
)

var apiGzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

const apiGzipMinBytes = 1024

func acceptsGzip(r *http.Request) bool {
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" || !strings.Contains(strings.ToLower(ae), "gzip") {
		return false
	}
	for part := range strings.SplitSeq(ae, ",") {
		name, params, _ := strings.Cut(part, ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			if strings.Contains(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=0") &&
				!strings.Contains(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=0.") {
				return false
			}
			return true
		}
	}
	return false
}

// apiCompress selectively gzip-compresses buffered API responses >= 1 KiB, transparently
// bypassing SSE streams, WebSocket upgrades, HEAD requests, and already-encoded payloads.
func apiCompress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.Header.Get("Upgrade") != "" ||
			strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &lazyGzipWriter{ResponseWriter: w}
		defer gw.finish()
		next.ServeHTTP(gw, r)
	})
}

type lazyGzipWriter struct {
	http.ResponseWriter
	status  int
	decided bool
	bypass  bool
	buf     bytes.Buffer
	gz      *gzip.Writer
}

func (w *lazyGzipWriter) shouldBypass() bool {
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return true
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") ||
		strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") ||
		strings.Contains(ct, "application/gzip") ||
		strings.Contains(ct, "application/zip") ||
		strings.Contains(ct, "application/octet-stream") {
		return true
	}
	if w.status == http.StatusNoContent || w.status == http.StatusNotModified || (w.status >= 100 && w.status < 200) {
		return true
	}
	return false
}

func (w *lazyGzipWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	if w.shouldBypass() {
		w.decided = true
		w.bypass = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *lazyGzipWriter) startGzip() {
	w.decided = true
	w.bypass = false
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.status)
	gz := apiGzipPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
}

func (w *lazyGzipWriter) startPlain() {
	w.decided = true
	w.bypass = true
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.status)
}

func (w *lazyGzipWriter) Write(p []byte) (int, error) {
	if !w.decided {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		if w.shouldBypass() {
			w.startPlain()
			return w.ResponseWriter.Write(p)
		}
		if w.buf.Len()+len(p) < apiGzipMinBytes {
			return w.buf.Write(p)
		}
		w.startGzip()
		if w.buf.Len() > 0 {
			if _, err := w.gz.Write(w.buf.Bytes()); err != nil {
				return 0, err
			}
			w.buf.Reset()
		}
		return w.gz.Write(p)
	}
	if w.bypass {
		return w.ResponseWriter.Write(p)
	}
	return w.gz.Write(p)
}

func (w *lazyGzipWriter) Flush() {
	if !w.decided {
		w.startPlain()
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
			w.buf.Reset()
		}
	} else if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *lazyGzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijack unsupported")
	}
	w.decided = true
	w.bypass = true
	return h.Hijack()
}

func (w *lazyGzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *lazyGzipWriter) finish() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		apiGzipPool.Put(w.gz)
		w.gz = nil
		return
	}
	if !w.decided {
		if w.status != 0 || w.buf.Len() > 0 {
			w.startPlain()
			if w.buf.Len() > 0 {
				_, _ = w.ResponseWriter.Write(w.buf.Bytes())
				w.buf.Reset()
			}
		}
	}
}
