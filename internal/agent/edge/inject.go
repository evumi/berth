package edge

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
)

// Snippet is inserted before </body> of HTML pages on toolbar hosts.
const Snippet = `<script src="/_berth/toolbar.js" defer data-berth-toolbar></script>`

var closeBody = []byte("</body>")

func isHTML(h http.Header) bool {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return mt == "text/html"
}

// injectToolbar makes a 200 text/html response load the toolbar, while streaming: bytes go
// out as the backend sends them, except what follows the last </body> seen so far (at most
// InjectHold bytes, usually just "</html>"), which waits until the next </body> or the end. At
// the end the snippet goes in before the last </body>; a page without one (a fragment, or
// one whose tail after </body> outgrew the hold) is sent unchanged. Anything it cannot handle
// is passed through: other statuses and types, downloads, encodings other than identity and
// gzip (gzip is decoded on the fly), and responses beyond the edge-wide budget of concurrent
// injections (MaxInjecting), so memory stays bounded whatever the tenants send.
func (s *Server) injectToolbar(resp *http.Response) {
	if resp.StatusCode != http.StatusOK || resp.Request == nil || resp.Request.Method != http.MethodGet || !isHTML(resp.Header) {
		return
	}
	if d, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); d == "attachment" {
		return
	}
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if enc != "" && enc != "identity" && enc != "gzip" {
		return
	}
	select {
	case s.injecting <- struct{}{}:
	default:
		s.log.Debug("edge: injection budget exhausted; page sent without the toolbar")
		return
	}
	in := &injector{body: resp.Body, gz: enc == "gzip", hold: s.cfg.InjectHold, release: func() { <-s.injecting }}
	resp.Body = in
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-MD5")
	resp.Header.Del("Accept-Ranges")
	// The bytes change: a strong validator for the original would be wrong.
	if et := resp.Header.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
		resp.Header.Set("ETag", "W/"+et)
	}
	resp.TransferEncoding = nil
}

// injector is the streaming body. buf holds bytes read but not yet released: from cand (the
// last </body>) on when there is one, else the last len("</body>")-1 bytes (a tag split
// across reads).
type injector struct {
	body    io.ReadCloser
	gz      bool
	src     io.Reader // body, or a gzip reader over it (created on the first Read)
	hold    int
	release func()
	once    sync.Once

	buf     []byte
	cand    int // index of the last </body> in buf, -1 none
	scanned int // buf[:scanned] has been searched
	out     []byte
	err     error // from src, returned once out is drained
	chunk   []byte
}

func (in *injector) Read(p []byte) (int, error) {
	for len(in.out) == 0 {
		if in.err != nil {
			in.done()
			return 0, in.err
		}
		in.fill()
	}
	n := copy(p, in.out)
	in.out = in.out[n:]
	return n, nil
}

// fill reads once from the source and moves what can go out into in.out.
func (in *injector) fill() {
	if in.src == nil {
		in.cand = -1
		in.chunk = make([]byte, 32<<10)
		in.src = in.body
		if in.gz {
			zr, err := gzip.NewReader(in.body)
			if err != nil {
				in.err = err
				return
			}
			in.src = zr
		}
	}
	n, err := in.src.Read(in.chunk)
	in.buf = append(in.buf, in.chunk[:n]...)
	// Search what is new (plus a possible tag start just before it).
	from := max(0, in.scanned-len(closeBody)+1)
	for {
		i := indexFold(in.buf[from:], closeBody)
		if i < 0 {
			break
		}
		in.cand = from + i
		from = in.cand + len(closeBody)
	}
	in.scanned = len(in.buf)
	if err != nil {
		if err == io.EOF && in.cand >= 0 {
			out := make([]byte, 0, len(in.buf)+len(Snippet))
			out = append(out, in.buf[:in.cand]...)
			out = append(out, Snippet...)
			in.out = append(out, in.buf[in.cand:]...)
		} else {
			in.out = in.buf
		}
		in.buf, in.cand = nil, -1
		in.err = err
		return
	}
	keep := len(closeBody) - 1
	if in.cand >= 0 {
		if len(in.buf)-in.cand <= in.hold {
			keep = len(in.buf) - in.cand
		} else {
			in.cand = -1 // too much after it to be the closing tag; let it go
		}
	}
	if cut := len(in.buf) - keep; cut > 0 {
		in.out = append([]byte(nil), in.buf[:cut]...)
		in.buf = append(in.buf[:0], in.buf[cut:]...)
		if in.cand >= 0 {
			in.cand -= cut
		}
		in.scanned = len(in.buf)
	}
}

func (in *injector) done() { in.once.Do(in.release) }

func (in *injector) Close() error {
	in.done()
	return in.body.Close()
}

func indexFold(s, sep []byte) int {
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i] == '<' && bytes.EqualFold(s[i:i+len(sep)], sep) {
			return i
		}
	}
	return -1
}
