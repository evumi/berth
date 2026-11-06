package edge

import (
	"bytes"
	"compress/gzip"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
)

var testSnip = &analyticsSnippet{
	ScriptURL:  "https://cdn.evumi.test/s.js",
	DataDomain: "site.example",
	DataAPI:    "https://api.evumi.test/e",
}

func newPage(t *testing.T, status int, method string, hdr http.Header, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, "https://app.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-Proto", "https") // as forwarded sets it on the outbound request
	h := http.Header{"Content-Type": {"text/html; charset=utf-8"}}
	for k, v := range hdr {
		h[k] = v
	}
	return &http.Response{StatusCode: status, Request: req, Header: h, Body: io.NopCloser(body)}
}

// wantBody puts the snippets before the last </body>, where injection puts them.
func wantBody(body string, toolbar, analytics, direct bool) string {
	ins := ""
	if toolbar {
		ins += Snippet
	}
	switch {
	case analytics && direct:
		ins += testSnip.directHTML()
	case analytics:
		ins += testSnip.html()
	}
	i := strings.LastIndex(body, "</body>")
	if ins == "" || i < 0 {
		return body
	}
	return body[:i] + ins + body[i:]
}

func TestAnalyticsInjection(t *testing.T) {
	type injectCase struct {
		name            string
		status          int
		method          string
		header          http.Header
		body            string
		optedOut        bool
		noAnalytics     bool // the host has no analytics profile
		toolbar, injAna bool
		direct          bool // the provider's own URLs, not the first-party paths
		noToolbar       bool
		counts          map[string]uint64
	}
	const page = "<!doctype html><html><head></head><body><p>x</p></body></html>"
	injected := map[string]uint64{OutcomeInjected: 1}
	cases := []injectCase{
		{name: "injected", body: page, toolbar: true, injAna: true, counts: injected},
		{name: "analytics without toolbar", body: page, injAna: true, noToolbar: true, counts: injected},
		{name: "no analytics profile", body: page, noAnalytics: true, toolbar: true},
		{name: "fragment without </body>", body: "<p>x</p>"},
		{name: "non-200 unchanged", status: 404, body: page},
		{name: "POST unchanged", method: "POST", body: page},
		{name: "json unchanged", header: http.Header{"Content-Type": {"application/json"}}, body: "{}</body>"},
		{name: "attachment unchanged", header: http.Header{"Content-Disposition": {"attachment; filename=a.html"}}, body: page},
		{name: "unknown encoding unchanged", header: http.Header{"Content-Encoding": {"br"}}, body: page},
		{name: "opt out", header: http.Header{"X-Berth-Analytics": {"off"}}, body: page, toolbar: true, counts: map[string]uint64{SkipOptOut: 1}},
		{name: "opt out wins over csp", optedOut: true, header: http.Header{"Content-Security-Policy": {"script-src 'none'"}}, body: page, toolbar: true, counts: map[string]uint64{SkipOptOut: 1}},
		{name: "no-transform", header: http.Header{"Cache-Control": {"public, no-transform"}}, body: page, toolbar: true, counts: map[string]uint64{SkipNoTransform: 1}},
		{name: "csp script-src blocks", header: http.Header{"Content-Security-Policy": {"script-src https://other.test"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp admits only the provider", header: http.Header{"Content-Security-Policy": {"script-src https://cdn.evumi.test; connect-src https://api.evumi.test"}}, body: page, toolbar: true, injAna: true, direct: true, counts: injected},
		{name: "csp default-src blocks", header: http.Header{"Content-Security-Policy": {"default-src https://other.test"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp none", header: http.Header{"Content-Security-Policy": {"script-src 'none'"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp nonce does not admit", header: http.Header{"Content-Security-Policy": {"script-src 'nonce-abc' 'strict-dynamic'"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp script-src-elem wins", header: http.Header{"Content-Security-Policy": {"script-src-elem https://other.test; script-src *"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp path prefix mismatch", header: http.Header{"Content-Security-Policy": {"script-src https://app.example/other/"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp second policy blocks", header: http.Header{"Content-Security-Policy": {"script-src *", "script-src https://other.test"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp connect-src blocks api", header: http.Header{"Content-Security-Policy": {"script-src 'self'; connect-src https://api.evumi.test"}}, body: page, toolbar: true, counts: map[string]uint64{SkipCSP: 1}},
		{name: "csp self allowed", header: http.Header{"Content-Security-Policy": {"script-src 'self' 'nonce-abc'; connect-src 'self' https:"}}, body: page, toolbar: true, injAna: true, counts: injected},
		{name: "csp exact path allowed", header: http.Header{"Content-Security-Policy": {"script-src https://app.example/_berth/a/script.js"}}, body: page, toolbar: true, injAna: true, counts: injected},
		{name: "csp wildcard allowed", header: http.Header{"Content-Security-Policy": {"script-src *"}}, body: page, toolbar: true, injAna: true, counts: injected},
		{name: "csp scheme source allowed", header: http.Header{"Content-Security-Policy": {"script-src https:"}}, body: page, toolbar: true, injAna: true, counts: injected},
		{name: "csp connect-src via default-src", header: http.Header{"Content-Security-Policy": {"default-src 'self'"}}, body: page, toolbar: true, injAna: true, counts: injected},
		{name: "csp report-only ignored", header: http.Header{"Content-Security-Policy-Report-Only": {"script-src 'self'"}}, body: page, toolbar: true, injAna: true, counts: injected},
		{name: "existing data-domain tracker", body: `<script src="/t.js" data-domain="old.example"></script><body>x</body>`, toolbar: true, counts: map[string]uint64{SkipExistingTracker: 1}},
		{name: "existing tracker upper case", body: `<SCRIPT DATA-DOMAIN="x"></SCRIPT><body>x</body>`, toolbar: true, counts: map[string]uint64{SkipExistingTracker: 1}},
		{name: "existing evumi-site meta", body: `<head><meta name="evumi-site" content="x"></head><body>x</body>`, toolbar: true, counts: map[string]uint64{SkipExistingTracker: 1}},
		{name: "script without data-domain", body: `<script src="/a.js"></script><body>x</body>`, toolbar: true, injAna: true, counts: injected},
		{name: "scripts is not a script tag", body: `<scripts data-domain="x"></scripts><body>x</body>`, toolbar: true, injAna: true, counts: injected},
		{name: "tracker after last </body> is not before it", body: `<body>x</body><script data-domain="z"></script>`, toolbar: true, injAna: true, counts: injected},
	}
	for _, c := range cases {
		for _, chunk := range []int{1, 3, 7, 4096} {
			t.Run(c.name, func(t *testing.T) {
				s := New(Config{MaxInjecting: 4})
				status := c.status
				if status == 0 {
					status = http.StatusOK
				}
				method := c.method
				if method == "" {
					method = http.MethodGet
				}
				pg := pageInfo{analytics: testSnip, optedOut: c.optedOut || analyticsOptedOut(c.header), noToolbar: c.noToolbar}
				if c.noAnalytics {
					pg = pageInfo{}
				}
				resp := newPage(t, status, method, c.header, &chunked{s: c.body, n: chunk})
				s.injectPage(resp, pg)
				got := readAllString(t, resp.Body)
				if want := wantBody(c.body, c.toolbar, c.injAna, c.direct); got != want {
					t.Fatalf("chunks of %d: body\n got %q\nwant %q", chunk, got, want)
				}
				if !maps.Equal(s.AnalyticsCounts()["app.example"], c.counts) {
					t.Fatalf("counts %v, want %v", s.AnalyticsCounts()["app.example"], c.counts)
				}
			})
		}
	}
}

func TestAnalyticsGzip(t *testing.T) {
	const page = "<html><body><p>gz</p></body></html>"
	var zb bytes.Buffer
	zw := gzip.NewWriter(&zb)
	if _, err := zw.Write([]byte(page)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []int{1, 5, 4096} {
		s := New(Config{MaxInjecting: 4})
		resp := newPage(t, http.StatusOK, http.MethodGet, http.Header{"Content-Encoding": {"gzip"}}, &chunked{s: zb.String(), n: chunk})
		s.injectPage(resp, pageInfo{analytics: testSnip})
		if got, want := readAllString(t, resp.Body), wantBody(page, true, true, false); got != want {
			t.Fatalf("chunks of %d: %q, want %q", chunk, got, want)
		}
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("Content-Encoding kept: %q", resp.Header.Get("Content-Encoding"))
		}
		if got := s.AnalyticsCounts()["app.example"][OutcomeInjected]; got != 1 {
			t.Fatalf("injected count %d", got)
		}
	}
}

// Past MaxInjecting, the analytics snippet is counted as budget and the page goes out unchanged.
func TestAnalyticsBudget(t *testing.T) {
	s := New(Config{MaxInjecting: 1})
	first := newPage(t, http.StatusOK, http.MethodGet, nil, strings.NewReader("<body>a</body>"))
	s.injectPage(first, pageInfo{analytics: testSnip})
	second := newPage(t, http.StatusOK, http.MethodGet, nil, strings.NewReader("<body>b</body>"))
	s.injectPage(second, pageInfo{analytics: testSnip})
	if got := readAllString(t, second.Body); got != "<body>b</body>" {
		t.Fatalf("second page %q", got)
	}
	if got := s.AnalyticsCounts()["app.example"][SkipBudget]; got != 1 {
		t.Fatalf("budget count %d", got)
	}
	if got := readAllString(t, first.Body); got != wantBody("<body>a</body>", true, true, false) {
		t.Fatalf("first page %q", got)
	}
	third := newPage(t, http.StatusOK, http.MethodGet, nil, strings.NewReader("<body>c</body>"))
	s.injectPage(third, pageInfo{analytics: testSnip})
	if got := readAllString(t, third.Body); got != wantBody("<body>c</body>", true, true, false) {
		t.Fatalf("third page after release %q", got)
	}
	if got := s.AnalyticsCounts()["app.example"][OutcomeInjected]; got != 2 {
		t.Fatalf("injected count %d", got)
	}
}

func TestAnalyticsCountsPerHost(t *testing.T) {
	s := New(Config{MaxInjecting: 4})
	for _, host := range []string{"A.example:8443", "a.example", "b.example"} {
		req, _ := http.NewRequest(http.MethodGet, "https://"+host+"/", nil)
		resp := &http.Response{StatusCode: http.StatusOK, Request: req, Header: http.Header{"Content-Type": {"text/html"}, "X-Berth-Analytics": {"off"}},
			Body: io.NopCloser(strings.NewReader("<body></body>"))}
		s.injectPage(resp, pageInfo{analytics: testSnip, optedOut: analyticsOptedOut(resp.Header)})
		readAllString(t, resp.Body)
	}
	got := s.AnalyticsCounts()
	if got["a.example"][SkipOptOut] != 2 || got["b.example"][SkipOptOut] != 1 || len(got) != 2 {
		t.Fatalf("counts %v", got)
	}
	got["a.example"][SkipOptOut] = 99
	if s.AnalyticsCounts()["a.example"][SkipOptOut] != 2 {
		t.Fatal("AnalyticsCounts returned the live map")
	}
}

func readAllString(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
