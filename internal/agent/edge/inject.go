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

// pageScheme is the scheme the visitor used: the outbound request carries it in
// X-Forwarded-Proto (see forwarded).
func pageScheme(out *http.Request) string {
	if strings.EqualFold(out.Header.Get("X-Forwarded-Proto"), "https") {
		return "https"
	}
	return "http"
}

func isHTML(h http.Header) bool {
	ct := h.Get("Content-Type")
	if ct == "" {
		return false
	}
	if ct == "text/html" || strings.HasPrefix(ct, "text/html;") {
		return true
	}
	mt, _, _ := mime.ParseMediaType(ct)
	return mt == "text/html"
}

func isAttachmentDisposition(h http.Header) bool {
	cd := h.Get("Content-Disposition")
	if cd == "" {
		return false
	}
	d, _, _ := mime.ParseMediaType(cd)
	return d == "attachment"
}

// injectHTMLBytes performs the same injection as injector.fill on an in-memory HTML document
// so small static site pages can be injected once and cached in the hot memory tier.
func injectHTMLBytes(raw []byte, hold int, toolbar bool, analytics string) ([]byte, string) {
	cand := -1
	for from := 0; ; {
		i := indexFold(raw[from:], closeBody)
		if i < 0 {
			break
		}
		cand = from + i
		from = cand + len(closeBody)
	}
	if cand >= 0 && len(raw)-cand > hold {
		cand = -1
	}
	if cand < 0 {
		return raw, ""
	}
	var outcome string
	var ins strings.Builder
	if toolbar {
		ins.WriteString(Snippet)
	}
	if analytics != "" {
		sniff := newTrackerSniff()
		sniff.write(raw)
		if sniff.before(int64(cand)) {
			outcome = SkipExistingTracker
		} else {
			ins.WriteString(analytics)
			outcome = OutcomeInjected
		}
	}
	if ins.Len() == 0 {
		return raw, outcome
	}
	s := ins.String()
	out := make([]byte, len(raw)+len(s))
	n := copy(out, raw[:cand])
	n += copy(out[n:], s)
	copy(out[n:], raw[cand:])
	return out, outcome
}

// injectPage makes a 200 text/html response load the toolbar and, when pg has an analytics
// snippet and the page allows it, the analytics snippet, while streaming: bytes go out as the
// backend sends them, except what follows the last </body> seen so far (at most InjectHold
// bytes, usually just "</html>"), which waits until the next </body> or the end. At the end the
// snippets go in before the last </body>; a page without one (a fragment, or one whose tail
// after </body> outgrew the hold) is sent unchanged. Anything it cannot handle is passed
// through: other statuses and types, downloads, encodings other than identity and gzip (gzip is
// decoded on the fly), and responses beyond the edge-wide budget of concurrent injections
// (MaxInjecting), so memory stays bounded whatever the tenants send.
func (s *Server) injectPage(resp *http.Response, pg pageInfo) {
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
	var analytics string
	var note func(string)
	if pg.analytics != nil {
		host := hostKey(resp.Request)
		note = func(outcome string) { s.analytics.add(host, outcome) }
		switch {
		case pg.optedOut:
			note(SkipOptOut)
		case noTransform(resp.Header):
			note(SkipNoTransform)
		case cspAllowsFirstParty(resp.Header, pageScheme(resp.Request), host):
			analytics = pg.analytics.html()
		case cspAllowsDirect(resp.Header, pg.analytics, host):
			analytics = pg.analytics.directHTML()
		default:
			note(SkipCSP)
		}
	}
	select {
	case s.injecting <- struct{}{}:
	default:
		if analytics != "" {
			note(SkipBudget)
		}
		s.log.Debug("edge: injection budget exhausted; page sent without the toolbar")
		return
	}
	in := &injector{body: resp.Body, gz: enc == "gzip", hold: s.cfg.InjectHold, release: func() { <-s.injecting }}
	if !pg.noToolbar {
		in.snippets = []string{Snippet}
	}
	if analytics != "" {
		in.analytics, in.note, in.sniff = analytics, note, newTrackerSniff()
	}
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

// injectChunkPool reuses 32 KiB read chunks across streaming HTML injections.
var injectChunkPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32<<10)
		return &b
	},
}

var injectGzipPool sync.Pool

// injector is the streaming body. buf holds bytes read but not yet released: from cand (the
// last </body>) on when there is one, else the last len("</body>")-1 bytes (a tag split
// across reads).
type injector struct {
	body     io.ReadCloser
	gz       bool
	zr       *gzip.Reader
	src      io.Reader // body, or a gzip reader over it (created on the first Read)
	hold     int
	release  func()
	once     sync.Once

	snippets  []string // inserted before the last </body>
	analytics string   // inserted after snippets unless a tracker of the page came first
	note      func(outcome string)
	sniff     *trackerSniff

	buf      []byte
	base     int64 // offset in the decoded body of buf[0]
	cand     int   // index of the last </body> in buf, -1 none
	scanned  int   // buf[:scanned] has been searched
	out      []byte
	err      error // from src, returned once out is drained
	chunkPtr *[]byte
	chunk    []byte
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
		in.chunkPtr = injectChunkPool.Get().(*[]byte)
		in.chunk = *in.chunkPtr
		in.src = in.body
		if in.gz {
			var zr *gzip.Reader
			var err error
			if pooled := injectGzipPool.Get(); pooled != nil {
				zr = pooled.(*gzip.Reader)
				err = zr.Reset(in.body)
			} else {
				zr, err = gzip.NewReader(in.body)
			}
			if err != nil {
				if zr != nil {
					injectGzipPool.Put(zr)
				}
				in.err = err
				return
			}
			in.zr = zr
			in.src = zr
		}
	}
	n, err := in.src.Read(in.chunk)
	if in.sniff != nil {
		in.sniff.write(in.chunk[:n])
	}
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
			ins := in.insertion(in.base + int64(in.cand))
			out := make([]byte, 0, len(in.buf)+len(ins))
			out = append(out, in.buf[:in.cand]...)
			out = append(out, ins...)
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
		in.base += int64(cut)
		if in.cand >= 0 {
			in.cand -= cut
		}
		in.scanned = len(in.buf)
	}
}

// insertion is what goes before the last </body>, at decoded offset at. The analytics snippet
// is left out when the page's own tracker comes before that </body>.
func (in *injector) insertion(at int64) string {
	var b strings.Builder
	for _, s := range in.snippets {
		b.WriteString(s)
	}
	if in.analytics == "" {
		return b.String()
	}
	if in.sniff.before(at) {
		in.count(SkipExistingTracker)
	} else {
		b.WriteString(in.analytics)
		in.count(OutcomeInjected)
	}
	return b.String()
}

func (in *injector) count(outcome string) {
	if in.note != nil {
		in.note(outcome)
	}
}

func (in *injector) done() {
	in.once.Do(func() {
		if in.chunkPtr != nil {
			injectChunkPool.Put(in.chunkPtr)
			in.chunkPtr = nil
			in.chunk = nil
		}
		if in.zr != nil {
			_ = in.zr.Close()
			injectGzipPool.Put(in.zr)
			in.zr = nil
		}
		if in.release != nil {
			in.release()
		}
	})
}

func (in *injector) Close() error {
	in.done()
	return in.body.Close()
}

// indexFold locates ASCII tag sep (starting with '<') inside s case-insensitively using
// SIMD-accelerated bytes.IndexByte to skip non-tag regions at memory bandwidth.
func indexFold(s, sep []byte) int {
	if len(sep) == 0 {
		return 0
	}
	first := sep[0]
	limit := len(s) - len(sep) + 1
	for off := 0; off < limit; {
		i := bytes.IndexByte(s[off:limit], first)
		if i < 0 {
			return -1
		}
		pos := off + i
		if equalFoldASCII(s[pos:pos+len(sep)], sep) {
			return pos
		}
		off = pos + 1
	}
	return -1
}

func equalFoldASCII(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
