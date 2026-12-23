package edge

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
)

// A host with an analytics profile and the toolbar off gets the analytics snippet alone, on
// every request (the second one is not a cache hit: injected HTML is never stored).
func TestAnalyticsHostWithoutToolbar(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, pageHTML)
	})
	profile := &agentpb.EdgeAnalytics{ScriptUrl: "https://evumi.example/js/script.js", DataDomain: "shop.example.org", DataApi: "https://evumi.example/api/event", Version: "1"}
	f := newFixture(t, app, func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar, h.Analytics = false, false, profile
	})
	snip := (&analyticsSnippet{ScriptURL: profile.ScriptUrl, DataDomain: profile.DataDomain, DataAPI: profile.DataApi}).html()
	want := strings.Replace(pageHTML, "</body>", snip+"</body>", 1)
	for i := range 2 {
		resp := f.do("GET", "/html", map[string]string{"Accept": "text/html"}, nil)
		if body := readAll(t, resp.Body); body != want {
			t.Fatalf("request %d: body = %.300q", i, body)
		}
	}
	if got := f.edge.AnalyticsCounts()[host][OutcomeInjected]; got != 2 {
		t.Fatalf("injected count = %d, want 2", got)
	}
}

// evumiStub is a provider: the script (or scriptStatus when set) and an event sink.
type evumiStub struct {
	srv          *httptest.Server
	mu           sync.Mutex
	scriptHits   int
	scriptStatus int
	event        *http.Request
	eventBody    string
}

func newEvumiStub(t *testing.T) *evumiStub {
	st := &evumiStub{}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch r.URL.Path {
		case "/js/script.js":
			st.scriptHits++
			if st.scriptStatus != 0 {
				w.WriteHeader(st.scriptStatus)
				return
			}
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, "/*evumi*/")
		case "/js/old.js":
			http.Redirect(w, r, "/js/script.js", http.StatusFound)
		case "/api/event":
			st.event = r.Clone(context.Background())
			b, _ := io.ReadAll(r.Body)
			st.eventBody = string(b)
			w.Header().Set("X-Plausible-Dropped", "1")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "ok")
		}
	}))
	t.Cleanup(st.srv.Close)
	return st
}

func (st *evumiStub) hits() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.scriptHits
}

// analyticsFixture is an unprotected host without the toolbar whose analytics provider is st,
// reached through tr (nil: the edge's default, guarded transport).
func analyticsFixture(t *testing.T, st *evumiStub, scriptPath string, tr http.RoundTripper) *fixture {
	profile := &agentpb.EdgeAnalytics{ScriptUrl: st.srv.URL + scriptPath, DataDomain: "shop.example.org", DataApi: st.srv.URL + "/api/event", Version: "1"}
	return newFixtureCfg(t, http.NotFoundHandler(), func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar, h.Analytics = false, false, profile
	}, func(c *Config) { c.AnalyticsTransport = tr })
}

// The script and beacons are served first-party: the script is fetched once and cached, and a
// beacon reaches the provider with the visitor's address and user agent but not its cookies.
func TestAnalyticsFirstPartyProxy(t *testing.T) {
	st := newEvumiStub(t)
	f := analyticsFixture(t, st, "/js/old.js", http.DefaultTransport) // a redirect is followed

	for i := range 2 {
		resp := f.do("GET", analyticsScriptPath, nil, nil)
		if body := readAll(t, resp.Body); resp.StatusCode != 200 || body != "/*evumi*/" {
			t.Fatalf("script %d: %d %q", i, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/javascript" {
			t.Fatalf("script content type %q", ct)
		}
	}
	if n := st.hits(); n != 1 {
		t.Fatalf("provider fetched the script %d times, want 1", n)
	}

	resp := f.do("POST", analyticsEventPath, map[string]string{"Content-Type": "text/plain", "User-Agent": "Mozilla/5.0 test",
		"X-Forwarded-For": "203.0.113.9", "Cookie": "berth_gate=secret"}, strings.NewReader(`{"n":"pageview","d":"shop.example.org"}`))
	if body := readAll(t, resp.Body); resp.StatusCode != http.StatusAccepted || body != "ok" {
		t.Fatalf("event: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Plausible-Dropped") != "1" {
		t.Fatal("the provider's drop signal did not reach the browser")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.event == nil {
		t.Fatal("the provider received no event")
	}
	if st.eventBody != `{"n":"pageview","d":"shop.example.org"}` {
		t.Fatalf("event body %q", st.eventBody)
	}
	if got := st.event.Header.Get("X-Forwarded-For"); got != "203.0.113.9" {
		t.Fatalf("X-Forwarded-For = %q", got)
	}
	if got := st.event.Header.Get("X-Plausible-IP"); got != "203.0.113.9" {
		t.Fatalf("X-Plausible-IP = %q", got)
	}
	if got := st.event.Header.Get("User-Agent"); got != "Mozilla/5.0 test" {
		t.Fatalf("User-Agent = %q", got)
	}
	if st.event.Header.Get("Cookie") != "" {
		t.Fatal("cookies reached the provider")
	}
}

// While the provider fails, the cached script keeps being served without waiting on it, and the
// provider is asked again only after analyticsRetryAfter.
func TestAnalyticsScriptStaleWhileProviderDown(t *testing.T) {
	st := newEvumiStub(t)
	f := analyticsFixture(t, st, "/js/script.js", http.DefaultTransport)
	if resp := f.do("GET", analyticsScriptPath, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("first script: %d", resp.StatusCode)
	}
	st.mu.Lock()
	st.scriptStatus = http.StatusInternalServerError
	st.mu.Unlock()
	f.advance(2 * analyticsScriptTTL)
	for i := range 3 {
		resp := f.do("GET", analyticsScriptPath, nil, nil)
		if body := readAll(t, resp.Body); resp.StatusCode != 200 || body != "/*evumi*/" {
			t.Fatalf("stale script %d: %d %q", i, resp.StatusCode, body)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for st.hits() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	waitIdle(t, f.edge.analyticsUp, f.hostCfg.GetAnalytics().GetScriptUrl())
	if resp := f.do("GET", analyticsScriptPath, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("script after failed refresh: %d", resp.StatusCode)
	}
	if n := st.hits(); n != 2 {
		t.Fatalf("provider asked %d times, want 2 (one refresh, then backoff)", n)
	}
}

func waitIdle(t *testing.T, a *analyticsUpstream, u string) {
	t.Helper()
	a.mu.Lock()
	e := a.scripts[u]
	done, fetching := e.done, e.fetching
	a.mu.Unlock()
	if fetching {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("refresh did not finish")
		}
	}
}

// The default transport refuses internal addresses: a provider URL pointing at the node itself
// never has its response served from the tenant's origin.
func TestAnalyticsProxyRefusesInternalAddress(t *testing.T) {
	st := newEvumiStub(t)
	f := analyticsFixture(t, st, "/js/script.js", nil)
	if resp := f.do("GET", analyticsScriptPath, nil, nil); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("script from loopback: %d, want 502", resp.StatusCode)
	}
	if resp := f.do("POST", analyticsEventPath, nil, strings.NewReader("{}")); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("event to loopback: %d, want 502", resp.StatusCode)
	}
	if n := st.hits(); n != 0 {
		t.Fatalf("provider reached %d times", n)
	}
}

func TestAnalyticsEventBudgetAndMethods(t *testing.T) {
	st := newEvumiStub(t)
	f := analyticsFixture(t, st, "/js/script.js", http.DefaultTransport)
	if resp := f.do("GET", analyticsEventPath, nil, nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET event: %d", resp.StatusCode)
	}
	if resp := f.do("POST", analyticsScriptPath, nil, nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST script: %d", resp.StatusCode)
	}
	big := strings.NewReader(strings.Repeat("x", maxAnalyticsEvent+1))
	if resp := f.do("POST", analyticsEventPath, nil, big); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized event: %d", resp.StatusCode)
	}
	f.edge.analyticsUp.emu.Lock()
	f.edge.analyticsUp.forwarding = maxAnalyticsEvents
	f.edge.analyticsUp.emu.Unlock()
	if resp := f.do("POST", analyticsEventPath, nil, strings.NewReader("{}")); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("event past the budget: %d", resp.StatusCode)
	}
	if got := f.edge.AnalyticsEventsRefused(); got.Edge != 1 || got.Host != 0 {
		t.Fatalf("refused counters = %+v", got)
	}
}

func TestAnalyticsProxyNeedsAnalytics(t *testing.T) {
	f := newFixture(t, http.NotFoundHandler(), func(h *agentpb.EdgeHost) { h.Protected = false })
	for _, p := range []string{analyticsScriptPath, analyticsEventPath} {
		if resp := f.do("GET", p, nil, nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s on a host without analytics: %d", p, resp.StatusCode)
		}
	}
}

// A table without the provider's script drops its cached copy.
func TestAnalyticsScriptCachePruned(t *testing.T) {
	st := newEvumiStub(t)
	f := analyticsFixture(t, st, "/js/script.js", http.DefaultTransport)
	if resp := f.do("GET", analyticsScriptPath, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("script: %d", resp.StatusCode)
	}
	h := proto.Clone(f.hostCfg).(*agentpb.EdgeHost)
	h.Analytics = nil
	f.apply(&agentpb.ApplyEdge{Version: "0000000000000002-a", Hosts: []*agentpb.EdgeHost{h}, PanelUrl: "https://panel.example.com"})
	f.edge.analyticsUp.mu.Lock()
	n := len(f.edge.analyticsUp.scripts)
	f.edge.analyticsUp.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d scripts cached after the host lost analytics", n)
	}
}

// One site's beacons used to be able to take all of the edge's forwarding slots: with a slow
// provider (or a flood of beacons to one hostname) every other site's beacons were refused.
// A site holds at most its own share; the rest are refused at once and counted.
func TestAnalyticsEventSlotsArePerHost(t *testing.T) {
	const other = "other.example.org"
	release := make(chan struct{})
	var slow atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow/event" {
			slow.Add(1)
			<-release
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(provider.Close)
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free) // before provider.Close, which waits for its handlers
	f := newFixtureCfg(t, http.NotFoundHandler(), func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar = false, false
		h.Analytics = &agentpb.EdgeAnalytics{ScriptUrl: provider.URL + "/js/script.js", DataDomain: host, DataApi: provider.URL + "/slow/event", Version: "1"}
	}, func(c *Config) { c.AnalyticsTransport = http.DefaultTransport })
	second := proto.Clone(f.hostCfg).(*agentpb.EdgeHost)
	second.Host = other
	second.Analytics = &agentpb.EdgeAnalytics{ScriptUrl: provider.URL + "/js/script.js", DataDomain: other, DataApi: provider.URL + "/fast/event", Version: "1"}
	f.apply(&agentpb.ApplyEdge{Version: "0000000000000002-a", Hosts: []*agentpb.EdgeHost{f.hostCfg, second}, PanelUrl: "https://panel.example.com"})

	post := func(h string) int {
		req, _ := http.NewRequest("POST", f.url+analyticsEventPath, strings.NewReader("{}"))
		req.Host = h
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	// As many beacons for the slow site as the whole edge forwards at once.
	var refused atomic.Int64
	var wg sync.WaitGroup
	for range maxAnalyticsEvents {
		wg.Go(func() {
			if post(host) == http.StatusServiceUnavailable {
				refused.Add(1)
			}
		})
	}
	deadline := time.Now().Add(10 * time.Second)
	for slow.Load()+refused.Load() < maxAnalyticsEvents && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := slow.Load() + refused.Load(); got != maxAnalyticsEvents {
		t.Fatalf("%d of %d beacons accounted for", got, maxAnalyticsEvents)
	}
	// The other site's beacon is forwarded as if the slow one were not there.
	if code := post(other); code != http.StatusAccepted {
		t.Fatalf("another site's beacon while one site is slow: %d, want 202", code)
	}
	if n := slow.Load(); n != maxAnalyticsEventsPerHost {
		t.Fatalf("the slow site held %d slots, want %d", n, maxAnalyticsEventsPerHost)
	}
	if got := f.edge.AnalyticsEventsRefused(); got.Host != uint64(maxAnalyticsEvents-maxAnalyticsEventsPerHost) || got.Edge != 0 {
		t.Fatalf("refused counters = %+v", got)
	}
	// The counters are on the node's metrics page.
	req, _ := http.NewRequest("GET", f.url+"/_berth/metrics", nil)
	req.Host = "127.0.0.1"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	text := readAll(t, resp.Body)
	if want := fmt.Sprintf("edge_analytics_events_refused_total{limit=\"host\"} %d\n", maxAnalyticsEvents-maxAnalyticsEventsPerHost); !strings.Contains(text, want) {
		t.Fatalf("metrics missing %q:\n%s", want, text)
	}
	// Once the slow beacons end, the site's slots are free again.
	free()
	wg.Wait()
	if code := post(host); code != http.StatusAccepted {
		t.Fatalf("the site's beacon after its slots were freed: %d, want 202", code)
	}
}

// The forwarding slots are shared by every site on the node: a beacon that never arrives in full
// gives its slot back, and its connection does not wait for the rest.
func TestAnalyticsStalledBeaconIsCutOff(t *testing.T) {
	st := newEvumiStub(t)
	f := analyticsFixture(t, st, "/js/script.js", http.DefaultTransport)
	srv := httptest.NewServer(f.edge)
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\n{", analyticsEventPath, host)
	_ = c.SetReadDeadline(time.Now().Add(bodyReceiveTimeout + 5*time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no answer after the receive timeout: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("stalled beacon: %d, want 400", resp.StatusCode)
	}
	f.edge.analyticsUp.emu.Lock()
	defer f.edge.analyticsUp.emu.Unlock()
	if n := f.edge.analyticsUp.forwarding; n != 0 {
		t.Fatalf("%d forwarding slots still held", n)
	}
}
