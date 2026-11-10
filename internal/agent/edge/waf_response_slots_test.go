package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// keepingWAF behaves like the engine's response phase: it keeps a request's transaction until
// its response is inspected or released, keeps at most limit of them, and refuses the request
// that would be one more after inspecting it (wafengine.Inspect).
type keepingWAF struct {
	limit    int
	mu       sync.Mutex
	kept     map[string]bool
	inspects int
	events   []core.WAFEvent
}

func (f *keepingWAF) ResponseCapacity() int                              { return f.limit }
func (f *keepingWAF) Configure(context.Context, []core.WAFProfile) error { return nil }
func (f *keepingWAF) Event(e core.WAFEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}
func (f *keepingWAF) Inspect(_ context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspects++
	if r.Transaction != "" {
		if len(f.kept) >= f.limit {
			return wafwire.Verdict{}, errors.New("WAF response capacity exhausted")
		}
		f.kept[r.Transaction] = true
	}
	return wafwire.Verdict{Action: "log", Matches: []core.WAFMatch{{RuleID: 942100}}}, nil
}
func (f *keepingWAF) InspectResponse(_ context.Context, r wafwire.Response) (wafwire.Verdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.kept[r.Transaction] {
		return wafwire.Verdict{}, errors.New("WAF response transaction unavailable")
	}
	delete(f.kept, r.Transaction)
	return wafwire.Verdict{Action: "allow"}, nil
}
func (f *keepingWAF) Release(_ context.Context, r wafwire.Release) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, r.Transaction)
}
func (f *keepingWAF) state() (kept, inspects, events int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.kept), f.inspects, len(f.events)
}

func responseHost(t *testing.T, f WAF, failClosed bool) (*Server, *hostEntry) {
	t.Helper()
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Production.ResponseHeaders = true
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	profile.FailClosed = failClosed
	b, _ := json.Marshal(profile)
	srv := New(Config{WAF: f, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
		t.Fatal(err)
	}
	return srv, srv.tab.Load().hosts["example.com"]
}

// begin runs a request up to its request inspection, as ServeHTTP does.
func begin(srv *Server, e *hostEntry) (r *http.Request, release func(), ok bool, status int) {
	r, release = srv.prepareWAFResponse(httptest.NewRequest("GET", "http://example.com/?q=1", nil), e)
	rec := httptest.NewRecorder()
	ok = srv.inspectWAF(rec, r, e, "rid")
	return r, release, ok, rec.Code
}

func respond(srv *Server, e *hostEntry, r *http.Request, status int) error {
	return srv.inspectWAFResponse(r, &http.Response{StatusCode: status, Proto: "HTTP/1.1", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, e, "rid")
}

// The engine keeps a bounded number of transactions for response inspection. A request beyond
// it used to be sent anyway: the engine inspected it, refused to keep it, and the edge took
// that for a failed inspection, so under fail-open the request's verdict and event were lost
// and nothing counted the responses that went uninspected. The edge now admits no more than
// the engine keeps; a fail-open request beyond it is still inspected, and counted.
func TestWAFResponseOverflowFailOpen(t *testing.T) {
	f := &keepingWAF{limit: 2, kept: map[string]bool{}}
	srv, e := responseHost(t, f, false)
	var releases []func()
	var first *http.Request
	for i := 0; i < 2; i++ {
		r, release, ok, _ := begin(srv, e)
		if !ok {
			t.Fatalf("request %d refused", i)
		}
		if first == nil {
			first = r
		}
		releases = append(releases, release)
	}
	if st := srv.WAFResponse(); st.Held != 2 || st.Capacity != 2 || st.Overflow != 0 {
		t.Fatalf("two requests awaiting their responses: %+v", st)
	}
	// The third finds no room. It passes (fail-open), inspected like any other request.
	r, release, ok, _ := begin(srv, e)
	if !ok {
		t.Fatal("a fail-open request beyond the response capacity was refused")
	}
	kept, inspects, events := f.state()
	if inspects != 3 || events != 3 {
		t.Fatalf("the request beyond the capacity: %d inspections and %d events, want 3 and 3 (its verdict must not be lost)", inspects, events)
	}
	if kept != 2 {
		t.Fatalf("the engine keeps %d transactions, admitted beyond its capacity of 2", kept)
	}
	if st := srv.WAFResponse(); st.Held != 2 || st.Overflow != 1 {
		t.Fatalf("after one request beyond the capacity: %+v", st)
	}
	// Its response is not inspected, which fail-open allows; nothing is left behind.
	if err := respond(srv, e, r, 200); err != nil {
		t.Fatalf("response of the request beyond the capacity: %v", err)
	}
	release()
	// A response inspection frees the room at once, before its request ends.
	if err := respond(srv, e, first, 200); err != nil {
		t.Fatal(err)
	}
	if st := srv.WAFResponse(); st.Held != 1 {
		t.Fatalf("held after one response was inspected (its body still streaming): %d, want 1", st.Held)
	}
	if _, release, ok, _ := begin(srv, e); !ok {
		t.Fatal("refused although a response had been inspected")
	} else {
		releases = append(releases, release)
	}
	if st := srv.WAFResponse(); st.Held != 2 || st.Overflow != 1 {
		t.Fatalf("%+v", st)
	}
	for _, release := range releases {
		release()
	}
	if kept, _, _ := f.state(); kept != 0 || srv.WAFResponse().Held != 0 {
		t.Fatalf("after every request ended: engine keeps %d, edge holds %d", kept, srv.WAFResponse().Held)
	}
}

// Under fail-closed a request beyond the capacity is refused before anything else happens to
// it: not inspected, not sent to the application.
func TestWAFResponseOverflowFailClosed(t *testing.T) {
	f := &keepingWAF{limit: 1, kept: map[string]bool{}}
	srv, e := responseHost(t, f, true)
	_, release, ok, _ := begin(srv, e)
	if !ok {
		t.Fatal("first request refused")
	}
	_, release2, ok, status := begin(srv, e)
	if ok || status != 503 {
		t.Fatalf("a fail-closed request beyond the response capacity: allowed=%v status=%d, want 503", ok, status)
	}
	release2()
	if _, inspects, _ := f.state(); inspects != 1 {
		t.Fatalf("the refused request reached the engine (%d inspections)", inspects)
	}
	if st := srv.WAFResponse(); st.Held != 1 || st.Overflow != 1 {
		t.Fatalf("%+v", st)
	}
	release()
	if _, release, ok, _ := begin(srv, e); !ok {
		t.Fatal("refused after the room was freed")
	} else {
		release()
	}
	if kept, _, _ := f.state(); kept != 0 || srv.WAFResponse().Held != 0 {
		t.Fatalf("engine keeps %d, edge holds %d", kept, srv.WAFResponse().Held)
	}
}

// A WebSocket's 101 is never inspected, and its request used to keep its transaction for as
// long as the connection lived: as many open WebSockets as the engine keeps transactions took
// response inspection (and, fail-closed, every request) away from the whole node.
func TestWAFResponseTransactionEndsWithTheResponseHeaders(t *testing.T) {
	for _, status := range []int{101, 200} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := &keepingWAF{limit: 1, kept: map[string]bool{}}
			srv, e := responseHost(t, f, true)
			r, release, ok, _ := begin(srv, e)
			if !ok {
				t.Fatal("refused")
			}
			if err := respond(srv, e, r, status); err != nil {
				t.Fatal(err)
			}
			// The connection is still open: release has not run.
			if kept, _, _ := f.state(); kept != 0 || srv.WAFResponse().Held != 0 {
				t.Fatalf("with the connection still open the engine keeps %d and the edge holds %d", kept, srv.WAFResponse().Held)
			}
			if _, release, ok, status := begin(srv, e); !ok {
				t.Fatalf("the next request was refused while the connection is open: %d", status)
			} else {
				release()
			}
			release()
			if srv.WAFResponse().Held != 0 {
				t.Fatalf("held = %d after the requests ended", srv.WAFResponse().Held)
			}
		})
	}
}

// Without a plugin that reports one, the capacity is the engine's smallest.
func TestWAFResponseDefaultCapacity(t *testing.T) {
	srv, _ := responseHost(t, &responseFake{fakeWAF: fakeWAF{action: "allow"}}, false)
	if got := srv.WAFResponse().Capacity; got != int64(wafwire.ResponseTransactions(0)) {
		t.Fatalf("default capacity %d, want the engine's minimum %d", got, wafwire.ResponseTransactions(0))
	}
	rec := httptest.NewRecorder()
	srv.writeMetrics(rec)
	for _, want := range []string{"edge_waf_response_transactions 0\n", "edge_waf_response_capacity 128\n", "edge_waf_response_overflow_total 0\n"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("metrics missing %q:\n%s", want, rec.Body.String())
		}
	}
}

// heldAtWrite records how many response transactions the edge holds when the body starts.
type heldAtWrite struct {
	*httptest.ResponseRecorder
	srv  *Server
	held int64
	seen bool
}

func (w *heldAtWrite) Write(b []byte) (int, error) {
	if !w.seen {
		w.seen, w.held = true, w.srv.WAFResponse().Held
	}
	return w.ResponseRecorder.Write(b)
}

func (w *heldAtWrite) WriteString(v string) (int, error) { return w.Write([]byte(v)) }

// A cache hit does not pass the response inspection, where a request gives back its
// transaction. It gives it back before its body: slow readers of a large cached object
// otherwise kept as many transactions as there were readers, for as long as they read.
func TestWAFResponseTransactionEndsBeforeACachedBody(t *testing.T) {
	f := &keepingWAF{limit: 1, kept: map[string]bool{}}
	srv, e := responseHost(t, f, true)
	r, release, ok, _ := begin(srv, e)
	if !ok || srv.WAFResponse().Held != 1 {
		t.Fatalf("refused, or not held: %d", srv.WAFResponse().Held)
	}
	ent := &cacheEntry{key: "k", host: "example.com", status: 200, header: http.Header{"Content-Type": {"text/plain"}}, body: []byte("cached"), size: 6, storedAt: srv.cfg.Now()}
	w := &heldAtWrite{ResponseRecorder: httptest.NewRecorder(), srv: srv}
	if !srv.serveEntry(w, r, ent, cacheHit, "rid") || w.Body.String() != "cached" {
		t.Fatalf("not served: %q", w.Body.String())
	}
	if !w.seen || w.held != 0 {
		t.Fatalf("the edge held %d transaction(s) while the cached body was written", w.held)
	}
	if kept, _, _ := f.state(); kept != 0 {
		t.Fatalf("the engine still keeps %d", kept)
	}
	release()
	if srv.WAFResponse().Held != 0 {
		t.Fatalf("held = %d after the request ended", srv.WAFResponse().Held)
	}
}

// "example.com." is the same site as "example.com": the two share the site's beacon slots.
func TestAnalyticsSlotsIgnoreATrailingDot(t *testing.T) {
	if hostOnly("Example.COM.:443") != "example.com" || hostOnly("example.com.") != hostOnly("example.com") {
		t.Fatal("hostOnly")
	}
}
