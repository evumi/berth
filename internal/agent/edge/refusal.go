package edge

import (
	"bytes"
	"net/http"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/errorpage"
)

// refusalPage is an errorpage.Page rendered once, with a gap for the request ID: under attack a
// node sends the same page thousands of times a second.
type refusalPage struct {
	kind               errorpage.Kind
	once               sync.Once
	jsonType, htmlType []string
	parts              [2][2][]byte // [json, html][before and after the ID]
}

var (
	pageBlocked     = refusalPage{kind: errorpage.WAFBlocked}
	pageRateLimited = refusalPage{kind: errorpage.WAFRateLimited}
)

type pageRecorder struct {
	h http.Header
	bytes.Buffer
}

func (p *pageRecorder) Header() http.Header { return p.h }
func (p *pageRecorder) WriteHeader(int)     {}

func (p *refusalPage) render() {
	const id = "0123456789abcdef"
	for i, accept := range []string{"application/json", "text/html"} {
		rec := &pageRecorder{h: http.Header{}}
		errorpage.Write(rec, &http.Request{Header: http.Header{"Accept": {accept}}}, errorpage.Page{Kind: p.kind, RequestID: id})
		before, after, _ := bytes.Cut(rec.Bytes(), []byte(id))
		p.parts[i] = [2][]byte{before, after}
		if i == 0 {
			p.jsonType = rec.h["Content-Type"]
		} else {
			p.htmlType = rec.h["Content-Type"]
		}
	}
}

// Shared by all responses: nothing changes the values of a header in place.
var (
	refusalNoStore = []string{"no-store"}
	refusalNoSniff = []string{"nosniff"}
)

// refuse answers like errorpage.Write (TestRefusalIsTheErrorPage holds the two together).
func refuse(w http.ResponseWriter, r *http.Request, p *refusalPage, rid string) {
	p.once.Do(p.render)
	h := w.Header()
	errorpage.SetCode(h, p.kind)
	h["Cache-Control"], h["X-Content-Type-Options"] = refusalNoStore, refusalNoSniff
	accept := strings.ToLower(r.Header.Get("Accept"))
	i := 1
	h["Content-Type"] = p.htmlType
	if strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html") {
		i, h["Content-Type"] = 0, p.jsonType
	}
	w.WriteHeader(p.kind.Status)
	buf := refusalBufs.Get().(*[]byte)
	b := append(append(append((*buf)[:0], p.parts[i][0]...), rid...), p.parts[i][1]...)
	_, _ = w.Write(b)
	*buf = b
	refusalBufs.Put(buf)
}

var refusalBufs = sync.Pool{New: func() any { b := make([]byte, 0, 8<<10); return &b }}
