package edge

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"google.golang.org/protobuf/proto"
)

func TestEdgeTrafficClassificationAndAcceptanceCriteria(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/pricing", "/pricing/", "/docs/v1..v2", "/wp-login.php":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>ok</html>"))
		case "/api/x":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/assets/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		case "/redirected":
			w.Header().Set("Location", "/pricing")
			w.WriteHeader(http.StatusFound)
		case "/waf-blocked":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("blocked"))
		case "/old-pricing":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("not found"))
		case "/boom":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("err"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer backend.Close()

	stateFile := filepath.Join(t.TempDir(), "edge-state.json")
	salt := bytes.Repeat([]byte{0x42}, 32)
	nextSalt := bytes.Repeat([]byte{0x43}, 32)
	srv := New(Config{
		Now:       func() time.Time { return now },
		StateFile: stateFile,
		Transport: backend.Client().Transport,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version:            "1",
		VisitorSalt:        salt,
		VisitorSaltDay:     "2026-12-08",
		NextVisitorSalt:    nextSalt,
		NextVisitorSaltDay: "2026-12-09",
		Hosts: []*agentpb.EdgeHost{{
			Host:      "shop.example.com",
			OrgId:     "org_1",
			ServiceId: "svc_1",
			EnvId:     "env_1",
			Backends:  []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify neither today's nor tomorrow's visitor salt is persisted to disk.
	persisted, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"visitorSalt", "nextVisitorSalt", "2026-12-08", "2026-12-09"} {
		if strings.Contains(string(persisted), needle) {
			t.Fatalf("visitor salt leaked to persisted state file (%s): %s", needle, string(persisted))
		}
	}

	do := func(method, target, referer, ip, ua string, extra map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://shop.example.com"+target, nil)
		req.Host = "shop.example.com"
		req.RemoteAddr = ip + ":12345"
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	browserUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/537.36 Chrome/130.0"
	safariUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/16.0 Safari/605.1.15"
	navHeaders := map[string]string{
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "en-US,en;q=0.9",
		"Sec-Fetch-Dest":  "document",
		"Sec-Fetch-Mode":  "navigate",
		"Sec-Fetch-Site":  "cross-site",
	}

	// 1) Page views: GET 200 with Sec-Fetch-Dest: document + Rsc: 1 + Safari HTML/Accept fallback.
	do(http.MethodGet, "/?secret=super_private_token", "https://news.example.org/post/123?ref=abc", "203.0.113.10", browserUA, navHeaders)
	do(http.MethodGet, "/pricing/?plan=pro", "https://shop.example.com/", "203.0.113.10", browserUA, map[string]string{
		"Rsc":             "1",
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Sec-Fetch-Dest":  "empty",
		"Sec-Fetch-Mode":  "cors",
		"Sec-Fetch-Site":  "same-origin",
	})
	// /docs/v1..v2 must NOT be treated as a traversal probe (Safari without Sec-Fetch-* uses HTML fallback).
	do(http.MethodGet, "/docs/v1..v2", "", "203.0.113.11", safariUA, map[string]string{"Accept": "text/html", "Accept-Language": "en-US"})
	// /wp-login.php returning 200 (a legitimate PHP app) must be classified normally, NOT as probe.
	do(http.MethodGet, "/wp-login.php", "", "203.0.113.12", browserUA, navHeaders)

	// 2) HEAD and 3xx must NOT count as page views or visitors.
	do(http.MethodHead, "/", "", "203.0.113.99", browserUA, navHeaders)
	do(http.MethodGet, "/redirected", "", "203.0.113.98", browserUA, navHeaders)

	// 3) API request returning JSON must count as API, NOT page.
	do(http.MethodGet, "/api/x", "", "203.0.113.97", browserUA, nil)

	// 4) Prefetch request must count as prefetch, NOT page or visitor.
	do(http.MethodGet, "/pricing", "", "203.0.113.96", browserUA, map[string]string{"Sec-Purpose": "prefetch", "Sec-Fetch-Dest": "document", "Accept": "text/html", "Accept-Language": "en-US"})
	do(http.MethodGet, "/pricing", "", "203.0.113.95", browserUA, map[string]string{"Next-Router-Prefetch": "1", "Rsc": "1", "Accept-Language": "en-US"})

	// 5) Bots, monitors, and empty UA must NOT enter visitor HLL or pages.
	do(http.MethodGet, "/", "", "198.51.100.1", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", map[string]string{"Accept": "text/html"})
	do(http.MethodGet, "/", "", "198.51.100.2", "Mozilla/5.0 UptimeRobot/2.0", map[string]string{"Accept": "text/html"})
	do(http.MethodGet, "/", "", "198.51.100.3", "", map[string]string{"Accept": "text/html"})

	// 6) Blocked (403) and 500 responses must NOT enter visitor HLL.
	do(http.MethodGet, "/waf-blocked", "", "203.0.113.94", browserUA, navHeaders)
	do(http.MethodGet, "/boom", "", "203.0.113.93", browserUA, navHeaders)

	// 7) Static asset must count as asset, NOT page or visitor.
	do(http.MethodGet, "/assets/app.js?v=99", "", "203.0.113.92", browserUA, nil)

	// 8) Broken link (404) keeps raw path, does not enter visitors.
	do(http.MethodGet, "/old-pricing?from=email", "", "203.0.113.91", browserUA, navHeaders)

	// 9) Scanner probes returning 404 are quarantined.
	do(http.MethodGet, "/.env", "", "198.51.100.77", "curl/8.0", nil)
	do(http.MethodGet, "/wp-admin/install.php", "", "198.51.100.77", "curl/8.0", nil)
	do(http.MethodGet, "/a/../etc/passwd", "", "198.51.100.77", "curl/8.0", nil)

	deltas := srv.DrainTrafficDeltas()
	if len(deltas) != 1 {
		t.Fatalf("got %d deltas, want 1", len(deltas))
	}
	d := deltas[0]
	if d.GetPages() != 4 {
		t.Fatalf("pages=%d, want 4 (/, /pricing, /docs/v1..v2, /wp-login.php)", d.GetPages())
	}
	if d.GetApiRequests() != 1 {
		t.Fatalf("api_requests=%d, want 1", d.GetApiRequests())
	}
	if d.GetBotRequests() != 2 {
		t.Fatalf("bot_requests=%d, want 2 (googlebot + empty UA)", d.GetBotRequests())
	}
	if d.GetMonitorRequests() != 1 {
		t.Fatalf("monitor_requests=%d, want 1 (uptimerobot)", d.GetMonitorRequests())
	}
	if d.GetPrefetchRequests() != 2 {
		t.Fatalf("prefetch_requests=%d, want 2", d.GetPrefetchRequests())
	}
	if d.GetAssetRequests() != 1 || d.GetAssetBytes() != 2048 {
		t.Fatalf("assets=(%d, %d), want (1, 2048)", d.GetAssetRequests(), d.GetAssetBytes())
	}
	if d.GetProbeRequests() != 3 {
		t.Fatalf("probe_requests=%d, want 3 (/.env, /wp-admin/install.php, /a/../etc/passwd)", d.GetProbeRequests())
	}
	if d.GetErrors() != 1 || d.GetStatus_5Xx() != 1 {
		t.Fatalf("errors=%d status5xx=%d, want 1", d.GetErrors(), d.GetStatus_5Xx())
	}
	// Only 3 distinct human visitors performed 2xx GET page views (203.0.113.10, .11, .12).
	if est := core.EstimateHLL(d.GetVisitorHll()); est < 2 || est > 4 {
		t.Fatalf("expected ~3 human page-view visitors, got %d", est)
	}

	// Ensure query strings and IP addresses never appear in any drained key.
	for _, list := range [][]*agentpb.EdgeTrafficCount{d.GetTopPages(), d.GetBrokenLinks(), d.GetTopReferrers(), d.GetTopProbes()} {
		for _, item := range list {
			if strings.Contains(item.GetKey(), "?") || strings.Contains(item.GetKey(), "secret") || strings.Contains(item.GetKey(), "203.0.113") {
				t.Fatalf("sensitive query or IP leaked into key: %q", item.GetKey())
			}
		}
	}
	// Broken links contains only /old-pricing (probes quarantined).
	if len(d.GetBrokenLinks()) != 1 || d.GetBrokenLinks()[0].GetKey() != "/old-pricing" {
		t.Fatalf("unexpected broken links: %+v", d.GetBrokenLinks())
	}
	// Referrer host stripped path/query and folded same-host to (direct).
	refMap := map[string]uint64{}
	for _, r := range d.GetTopReferrers() {
		refMap[r.GetKey()] = r.GetCount()
	}
	if refMap["news.example.org"] != 1 || refMap["(direct)"] != 3 {
		t.Fatalf("unexpected referrers: %+v", refMap)
	}

	// Requeue + drain preserves new counters & overflow fields.
	srv.RequeueTrafficDeltas(deltas)
	again := srv.DrainTrafficDeltas()
	if len(again) != 1 || again[0].GetPages() != 4 || again[0].GetApiRequests() != 1 || again[0].GetBotRequests() != 2 || again[0].GetMonitorRequests() != 1 || again[0].GetPrefetchRequests() != 2 {
		t.Fatalf("requeue lost fields: %+v", again)
	}
	if rem := srv.DrainTrafficDeltas(); len(rem) != 0 {
		t.Fatalf("expected empty after drain, got %d", len(rem))
	}
}

func TestEdgeTrafficIPv6Slash64Folding(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	c := newEdgeTrafficCollector(func() time.Time { return now })
	c.setVisitorSalts("2026-12-08", bytes.Repeat([]byte{0x11}, 32), "", nil)
	hdrs := trafficRequestHeaders{userAgent: "Mozilla/5.0 Chrome/130", accept: "text/html", acceptLanguage: "en-US", secFetchDest: "document", secFetchMode: "navigate"}

	// Two privacy-extension IPv6 addresses in the same /64 with identical UA -> 1 visitor.
	c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/", "/", "", "2001:db8:1:2:aaaa:bbbb:cccc:1111", "text/html", hdrs, 200, 100)
	c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/pricing", "/pricing", "", "2001:db8:1:2:9999:8888:7777:2222", "text/html", hdrs, 200, 100)

	d := c.drain()[0]
	if est := core.EstimateHLL(d.GetVisitorHll()); est != 1 {
		t.Fatalf("same /64 IPv6 visitor should estimate 1, got %d", est)
	}
}

func TestEdgeTrafficRouteNormalizationAndOverflowConservation(t *testing.T) {
	c := newEdgeTrafficCollector(func() time.Time {
		return time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	})
	hdrs := trafficRequestHeaders{userAgent: "Mozilla/5.0 Chrome/130", accept: "text/html", acceptLanguage: "en-US", secFetchDest: "document", secFetchMode: "navigate"}

	// /users/1 .. /users/500 collapse to a single /users/:id entry in Top Pages.
	for i := 1; i <= 500; i++ {
		p := fmt.Sprintf("/users/%d", i)
		c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, p, p, "", "203.0.113.1", "text/html", hdrs, 200, 50)
	}
	// Broken links keep exact unnormalized paths.
	c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/users/404", "/users/404", "", "203.0.113.1", "text/html", hdrs, 404, 10)
	c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/users/405", "/users/405", "", "203.0.113.1", "text/html", hdrs, 404, 10)

	// Add 260 distinct non-dynamic page paths so Top Pages overflows both per-window cap (200) and drain cap (50).
	for i := 0; i < 260; i++ {
		a := rune('a' + (i / 26))
		b := rune('a' + (i % 26))
		p := fmt.Sprintf("/section-%c%c", a, b)
		c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, p, p, "", "203.0.113.2", "text/html", hdrs, 200, 50)
	}

	d := c.drain()[0]
	if d.GetPages() != 760 {
		t.Fatalf("pages=%d, want 760", d.GetPages())
	}
	if len(d.GetTopPages()) != core.EdgeTrafficMaxPages {
		t.Fatalf("top_pages len=%d, want %d", len(d.GetTopPages()), core.EdgeTrafficMaxPages)
	}
	if d.GetTopPages()[0].GetKey() != "/users/:id" || d.GetTopPages()[0].GetCount() != 500 {
		t.Fatalf("expected /users/:id=500 at rank 1, got %+v", d.GetTopPages()[0])
	}
	// Conservation: sum(top_pages) + top_pages_other == pages.
	sumPages := d.GetTopPagesOther()
	for _, it := range d.GetTopPages() {
		sumPages += it.GetCount()
	}
	if sumPages != d.GetPages() {
		t.Fatalf("top_pages conservation failed: sum(%d)+other(%d)=%d != pages(%d)", sumPages-d.GetTopPagesOther(), d.GetTopPagesOther(), sumPages, d.GetPages())
	}
	if d.GetTopPagesOther() == 0 {
		t.Fatal("expected non-zero top_pages_other overflow")
	}
	// Broken links stayed raw (/users/404 and /users/405, not collapsed to /users/:id).
	brokenKeys := map[string]bool{}
	for _, b := range d.GetBrokenLinks() {
		brokenKeys[b.GetKey()] = true
	}
	if !brokenKeys["/users/404"] || !brokenKeys["/users/405"] {
		t.Fatalf("broken links should preserve exact raw paths, got %+v", d.GetBrokenLinks())
	}
}

func TestEdgeTrafficMidnightSaltRolloverAcrossTwoNodes(t *testing.T) {
	now := time.Date(2026, 12, 8, 23, 55, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	todaySalt := bytes.Repeat([]byte{0xaa}, 32)
	tomorrowSalt := bytes.Repeat([]byte{0xbb}, 32)

	c1 := newEdgeTrafficCollector(clock)
	c2 := newEdgeTrafficCollector(clock)
	c1.setVisitorSalts("2026-12-08", todaySalt, "2026-12-09", tomorrowSalt)
	c2.setVisitorSalts("2026-12-08", todaySalt, "2026-12-09", tomorrowSalt)

	hdrs := trafficRequestHeaders{userAgent: "Mozilla/5.0 Chrome/130", accept: "text/html", acceptLanguage: "en-US", secFetchDest: "document", secFetchMode: "navigate"}

	// Advance fake clock past UTC midnight WITHOUT another ApplyEdge push:
	// both nodes must seamlessly switch to tomorrowSalt and deduplicate identical visitors.
	now = time.Date(2026, 12, 9, 0, 5, 0, 0, time.UTC)
	for i := 0; i < 30; i++ {
		ip := fmt.Sprintf("203.0.113.%d", i+1)
		c1.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/", "/", "", ip, "text/html", hdrs, 200, 10)
		c2.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/docs", "/docs", "", ip, "text/html", hdrs, 200, 10)
	}

	d1 := c1.drain()[0]
	d2 := c2.drain()[0]
	merged := core.MergeHLL(append([]byte(nil), d1.GetVisitorHll()...), d2.GetVisitorHll())
	est := core.EstimateHLL(merged)
	if est < 25 || est > 35 {
		t.Fatalf("after UTC midnight rollover, 30 shared visitors across 2 nodes must not double; got %d", est)
	}
}

func TestEdgeRedirectsQueryPassthroughAndTokenStripping(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	backendHits := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	srv := New(Config{
		Now:       func() time.Time { return now },
		Transport: backend.Client().Transport,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:      "docs.example.com",
			OrgId:     "org_1",
			ServiceId: "svc_1",
			EnvId:     "env_1",
			Backends:  []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}},
			Redirects: []*agentpb.EdgeRedirect{
				{SourcePath: "/old-pricing/", TargetUrl: "/pricing", StatusCode: 301},
				{SourcePath: "/old-anchor", TargetUrl: "/pricing#plans", StatusCode: 302},
				{SourcePath: "/fixed-query", TargetUrl: "/pricing?plan=pro", StatusCode: 301},
				{SourcePath: "/_berth/toolbar.json", TargetUrl: "/evil", StatusCode: 301},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1) Query string is passed through, while share & sandbox tokens are stripped.
	req := httptest.NewRequest(http.MethodGet, "https://docs.example.com/old-pricing?utm=x&_berth_share=secret_share&_berth_sandbox_token=secret_sbx&ref=1", nil)
	req.Host = "docs.example.com"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/pricing?utm=x&ref=1" {
		t.Fatalf("got %d Location=%q, want 301 /pricing?utm=x&ref=1", rec.Code, rec.Header().Get("Location"))
	}
	if backendHits != 0 {
		t.Fatalf("redirect should not hit backend, got %d hits", backendHits)
	}

	// 2) Query string inserts cleanly before target fragment.
	anchorReq := httptest.NewRequest(http.MethodGet, "https://docs.example.com/old-anchor?utm=blog", nil)
	anchorReq.Host = "docs.example.com"
	anchorRec := httptest.NewRecorder()
	srv.ServeHTTP(anchorRec, anchorReq)
	if anchorRec.Code != http.StatusFound || anchorRec.Header().Get("Location") != "/pricing?utm=blog#plans" {
		t.Fatalf("got %d Location=%q, want 302 /pricing?utm=blog#plans", anchorRec.Code, anchorRec.Header().Get("Location"))
	}

	// 3) Target already having its own query string keeps its target query unmodified.
	fixedReq := httptest.NewRequest(http.MethodGet, "https://docs.example.com/fixed-query?utm=ignored", nil)
	fixedReq.Host = "docs.example.com"
	fixedRec := httptest.NewRecorder()
	srv.ServeHTTP(fixedRec, fixedReq)
	if fixedRec.Header().Get("Location") != "/pricing?plan=pro" {
		t.Fatalf("got Location=%q, want /pricing?plan=pro", fixedRec.Header().Get("Location"))
	}

	// 4) POST does not trigger GET/HEAD redirect and reaches backend.
	postReq := httptest.NewRequest(http.MethodPost, "https://docs.example.com/old-pricing", nil)
	postReq.Host = "docs.example.com"
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK || backendHits != 1 {
		t.Fatalf("POST got %d hits=%d, want 200 and 1 hit", postRec.Code, backendHits)
	}

	// 5) 3xx redirects count as 3xx, NEVER as pages or 404 broken links.
	deltas := srv.DrainTrafficDeltas()
	if len(deltas) != 1 || deltas[0].GetStatus_3Xx() != 3 || deltas[0].GetPages() != 0 || len(deltas[0].GetBrokenLinks()) != 0 {
		t.Fatalf("expected 3 3xx, 0 pages, 0 broken links; got %+v", deltas)
	}
}

func TestEdgeTrafficInvalidUTF8ProtoMarshalSafe(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	col := newEdgeTrafficCollector(func() time.Time { return now })

	// Simulate raw non-UTF-8 octets decoded by net/http from %c0%af / %ff%fe and control chars.
	badProbePath := sanitizeTrafficPath("/\xc0\xaf..\xc0\xafetc/passwd")
	badBrokenPath := sanitizeTrafficPath("/\xff\xfe\x00broken")
	badPagePath := sanitizeTrafficPath("/hello/\xff/world")
	badAssetPath := sanitizeTrafficPath("/assets/\xff.js")
	badReferer := "https://bad\xffhost.example/page"
	hdrs := trafficRequestHeaders{
		userAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 Safari/605.1.15",
		accept:         "text/html",
		acceptLanguage: "en-US,en;q=0.9",
		secFetchDest:   "document",
		secFetchMode:   "navigate",
	}

	col.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/%c0%af..%c0%afetc/passwd", badProbePath, "", "203.0.113.1", "text/plain", hdrs, http.StatusNotFound, 10)
	col.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/%ff%fe", badBrokenPath, "", "203.0.113.1", "text/html", hdrs, http.StatusNotFound, 10)
	col.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/hello/%ff/world", badPagePath, badReferer, "203.0.113.1", "text/html", hdrs, http.StatusOK, 100)
	col.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/assets/%ff.js", badAssetPath, "", "203.0.113.1", "application/javascript", trafficRequestHeaders{userAgent: hdrs.userAgent, secFetchDest: "script"}, http.StatusOK, 200)

	deltas := col.drain()
	if len(deltas) != 1 {
		t.Fatalf("expected 1 delta, got %d", len(deltas))
	}
	hb := &agentpb.Heartbeat{
		Edge: &agentpb.EdgeStatus{TrafficDeltas: deltas},
	}
	if _, err := proto.Marshal(hb); err != nil {
		t.Fatalf("proto.Marshal failed on sanitized invalid UTF-8 traffic: %v", err)
	}
	// Invalid UTF-8 Referer host must fall back to "(direct)".
	if len(deltas[0].GetTopReferrers()) != 1 || deltas[0].GetTopReferrers()[0].GetKey() != "(direct)" {
		t.Fatalf("expected invalid UTF-8 referer to fall back to (direct), got %+v", deltas[0].GetTopReferrers())
	}
}

func TestEdgeTrafficUAGooglebotSmartphoneInAppWebViewsAndProbes(t *testing.T) {
	// Smartphone Googlebot places "Googlebot" past byte 152 (would be truncated at 160 bytes).
	googlebotMobile := "Mozilla/5.0 (Linux; Android 6.0.1; Nexus 5X Build/MMB29P) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.6778.69 Mobile Safari/537.36 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
	if cls := classifyTrafficRequest("/", http.MethodGet, "text/html", trafficRequestHeaders{userAgent: googlebotMobile, accept: "text/html"}); cls != classBot {
		t.Fatalf("Smartphone Googlebot classified as %v, want bot", cls)
	}
	googleInspection := "Mozilla/5.0 (Linux; Android 6.0.1; Nexus 5X Build/MMB29P) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.6778.69 Mobile Safari/537.36 (compatible; Google-InspectionTool/1.0;)"
	if cls := classifyTrafficRequest("/", http.MethodGet, "text/html", trafficRequestHeaders{userAgent: googleInspection, accept: "text/html"}); cls != classBot {
		t.Fatalf("Google-InspectionTool classified as %v, want bot", cls)
	}
	// Human mobile in-app WebViews for Pinterest/Flipboard/Tumblr must count as page, not bot.
	for _, ua := range []string{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [Pinterest/iOS]",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Flipboard/4.3",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Tumblr/34.2",
	} {
		if cls := classifyTrafficRequest("/article", http.MethodGet, "text/html", trafficRequestHeaders{userAgent: ua, accept: "text/html", acceptLanguage: "en-US", isHTTPS: true}); cls != classPage {
			t.Fatalf("in-app WebView %q classified as %v, want page", ua, cls)
		}
	}
	// Root /boaform, /autodiscover, and double-encoded slash traversal are flagged as probes on 4xx.
	for _, tc := range []struct{ raw, clean string }{
		{"/boaform/", "/boaform"},
		{"/autodiscover/", "/autodiscover"},
		{"/%252e%252e%252fsecret", "/%2e%2e%2fsecret"},
	} {
		if !isProbePath(tc.raw, tc.clean) {
			t.Fatalf("expected isProbePath(%q, %q) == true", tc.raw, tc.clean)
		}
	}
	// Fragment containing '?' must not prevent query passthrough before '#'.
	if got := buildRedirectLocation("/docs#faq?v=1", "utm=a&_berth_share=tok"); got != "/docs?utm=a#faq?v=1" {
		t.Fatalf("buildRedirectLocation fragment with '?' = %q, want /docs?utm=a#faq?v=1", got)
	}
}

func TestEdgeTrafficCloudflareIPProtectedRedirectAndDrainChunking(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>ok</html>"))
	}))
	defer backend.Close()

	srv := New(Config{})
	srv.traffic.now = func() time.Time { return now }
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{
			{
				Host: "cf.example.com", OrgId: "org_1", ServiceId: "svc_1", EnvId: "env_1",
				Backends: []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}},
			},
			{
				Host: "priv.example.com", OrgId: "org_1", ServiceId: "svc_2", EnvId: "env_2",
				Protected: true,
				Backends:  []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}},
				Redirects: []*agentpb.EdgeRedirect{{SourcePath: "/old", TargetUrl: "/new", StatusCode: 301}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1) Distinct visitors behind Traefik + the same Cloudflare PoP IP (172.70.0.10) unwrap CF-Connecting-IP.
	sharedUA := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36"
	for i := 0; i < 30; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://cf.example.com/", nil)
		req.Host = "cf.example.com"
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-For", "172.70.0.10")
		req.Header.Set("CF-Connecting-IP", fmt.Sprintf("198.51.100.%d", i+1))
		req.Header.Set("CF-Visitor", `{"scheme":"https"}`)
		req.Header.Set("User-Agent", sharedUA)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Site", "none")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
	}
	// 1b) Plain-HTTP visitor behind Cloudflare Full SSL (Traefik sees HTTPS, CF-Visitor reports http)
	// legitimately omits Sec-Fetch-* and must still count as a page view, not a bot.
	cfHTTPReq := httptest.NewRequest(http.MethodGet, "http://cf.example.com/", nil)
	cfHTTPReq.Host = "cf.example.com"
	cfHTTPReq.RemoteAddr = "127.0.0.1:54322"
	cfHTTPReq.Header.Set("X-Forwarded-Proto", "https")
	cfHTTPReq.Header.Set("X-Forwarded-For", "172.70.0.10")
	cfHTTPReq.Header.Set("CF-Connecting-IP", "198.51.100.200")
	cfHTTPReq.Header.Set("CF-Visitor", `{"scheme":"http"}`)
	cfHTTPReq.Header.Set("User-Agent", sharedUA)
	cfHTTPReq.Header.Set("Accept", "text/html")
	cfHTTPReq.Header.Set("Accept-Language", "en-US,en;q=0.9")
	srv.ServeHTTP(httptest.NewRecorder(), cfHTTPReq)

	deltas := srv.DrainTrafficDeltas()
	if len(deltas) != 1 {
		t.Fatalf("expected 1 delta, got %d", len(deltas))
	}
	if deltas[0].GetPages() != 31 || deltas[0].GetBotRequests() != 0 {
		t.Fatalf("cf traffic pages=%d bots=%d, want pages=31 bots=0", deltas[0].GetPages(), deltas[0].GetBotRequests())
	}
	if est := core.EstimateHLL(deltas[0].GetVisitorHll()); est < 24 || est > 38 {
		t.Fatalf("expected ~31 unique visitors from CF-Connecting-IP, got %d", est)
	}

	// 2) Protected preview redirect sets Cache-Control: private, no-store once past the gate.
	privReq := httptest.NewRequest(http.MethodGet, "https://priv.example.com/old", nil)
	privRec := httptest.NewRecorder()
	privEntry := &hostEntry{
		cfg:       &agentpb.EdgeHost{Protected: true},
		redirects: compileRedirects([]*agentpb.EdgeRedirect{{SourcePath: "/old", TargetUrl: "/new", StatusCode: 301}}),
	}
	if !srv.serveRedirect(privRec, privReq, privEntry) {
		t.Fatal("expected serveRedirect to handle /old")
	}
	if privRec.Code != http.StatusMovedPermanently {
		t.Fatalf("protected redirect status = %d, want 301", privRec.Code)
	}
	if cc := privRec.Header().Get("Cache-Control"); !strings.Contains(cc, "private") {
		t.Fatalf("protected redirect missing private Cache-Control: %q", cc)
	}

	// 3) drain() chunks at maxDrainTrafficBuckets so one heartbeat cannot exceed MaxRecvMsgSize.
	col := newEdgeTrafficCollector(func() time.Time { return now })
	hdrs := trafficRequestHeaders{userAgent: sharedUA, accept: "text/html", acceptLanguage: "en-US", secFetchDest: "document", secFetchMode: "navigate"}
	for i := 0; i < maxDrainTrafficBuckets+20; i++ {
		col.record("org_1", fmt.Sprintf("svc_%04d", i), "env_1", "h.test", http.MethodGet, "/", "/", "", "203.0.113.1", "text/html", hdrs, http.StatusOK, 10)
	}
	first := col.drain()
	if len(first) != maxDrainTrafficBuckets {
		t.Fatalf("first drain len = %d, want %d", len(first), maxDrainTrafficBuckets)
	}
	second := col.drain()
	if len(second) != 20 {
		t.Fatalf("second drain len = %d, want 20", len(second))
	}
}

func TestEdgeTrafficSelfReferrerMultiDomainAndBotFiltering(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing-text":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("not found"))
		case "/empty-204":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>flux</html>"))
		}
	}))
	defer backend.Close()

	srv := New(Config{
		Now:       func() time.Time { return now },
		Transport: backend.Client().Transport,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{
			{Host: "fluxaipro.art", OrgId: "org_1", ServiceId: "svc_flux", EnvId: "env_prod", Backends: []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}}},
			{Host: "www.fluxaipro.art", OrgId: "org_1", ServiceId: "svc_flux", EnvId: "env_prod", Backends: []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}}},
			{Host: "preview.fluxaipro.art", OrgId: "org_1", ServiceId: "svc_flux", EnvId: "env_prev", Backends: []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}}},
			{Host: "other.example.com", OrgId: "org_1", ServiceId: "svc_other", EnvId: "env_other", Backends: []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Use plain http:// URL (req.TLS == nil) + X-Forwarded-Proto to mirror real Traefik -> loopback Edge traffic.
	sendReq := func(method, host, path, xfp, referer, ip, ua string, hdrs map[string]string) {
		req := httptest.NewRequest(method, "http://"+host+path, nil)
		req.Host = host
		req.RemoteAddr = ip + ":44321"
		if xfp != "" {
			req.Header.Set("X-Forwarded-Proto", xfp)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
	}
	send := func(host, referer, ip, ua string, hdrs map[string]string) {
		sendReq(http.MethodGet, host, "/", "https", referer, ip, ua, hdrs)
	}

	chromeUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	wechatIOS := "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.50(0x18003237) NetType/WIFI Language/zh_CN"
	realChromeHdrs := map[string]string{
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
		"Sec-Fetch-Dest":  "document",
		"Sec-Fetch-Mode":  "navigate",
		"Sec-Fetch-Site":  "cross-site",
	}

	// 1) Self-referrers across www., apex, uppercase+port, and preview sibling domain fold to (direct).
	send("fluxaipro.art", "https://www.fluxaipro.art/gallery", "203.0.113.1", chromeUA, realChromeHdrs)
	send("www.fluxaipro.art", "HTTPS://FLUXAIPRO.ART:443/", "203.0.113.2", chromeUA, realChromeHdrs)
	send("fluxaipro.art", "https://preview.fluxaipro.art/demo", "203.0.113.3", chromeUA, realChromeHdrs)

	// 2) Legitimate external human traffic: WeChat iOS (no Sec-Fetch-*), Bing (www normalized), DuckDuckGo, and another service.
	send("fluxaipro.art", "https://weixin110.qq.com/cgi-bin/mmspamsupport-bin/newredirectconfirmcgi", "203.0.113.4", wechatIOS, map[string]string{
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh-Hans;q=0.9",
	})
	send("fluxaipro.art", "https://www.bing.com/search?q=flux", "203.0.113.5", chromeUA, realChromeHdrs)
	send("fluxaipro.art", "https://duckduckgo.com/", "203.0.113.6", chromeUA, realChromeHdrs)
	send("fluxaipro.art", "https://other.example.com/link", "203.0.113.7", chromeUA, realChromeHdrs)
	// 2b) 204 No Content with Sec-Fetch-Dest: document must NOT count as a page view.
	sendReq(http.MethodGet, "fluxaipro.art", "/empty-204", "https", "", "203.0.113.8", chromeUA, realChromeHdrs)

	// 3) Spoofed-UA scrapers (forging www.baidu.art, toolnaviq.com, google.com) must count as bots, NOT pages, referrers, or broken links.
	// 3a. Modern Chrome UA over HTTPS (including multi-hop X-Forwarded-Proto) with no Sec-Fetch-* headers.
	sendReq(http.MethodGet, "fluxaipro.art", "/", "http, https", "https://www.baidu.art/fake", "198.51.100.10", chromeUA, map[string]string{
		"Accept":          "text/html,application/xhtml+xml,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9",
	})
	// 3b. Spoofed Safari UA with Referer but missing Accept-Language.
	send("fluxaipro.art", "https://toolnaviq.com/", "198.51.100.11", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15", map[string]string{
		"Accept": "text/html",
	})
	// 3c. Contradictory Sec-Fetch-Site: same-origin paired with external Referer.
	send("fluxaipro.art", "https://www.google.com/", "198.51.100.12", chromeUA, map[string]string{
		"Accept":          "text/html",
		"Accept-Language": "en-US",
		"Sec-Fetch-Dest":  "document",
		"Sec-Fetch-Mode":  "navigate",
		"Sec-Fetch-Site":  "same-origin",
	})
	// 3d. HeadlessChrome leaked in Sec-CH-UA despite clean User-Agent.
	send("fluxaipro.art", "https://www.google.com/", "198.51.100.13", chromeUA, map[string]string{
		"Accept":          "text/html",
		"Accept-Language": "en-US",
		"Sec-Fetch-Dest":  "document",
		"Sec-Fetch-Mode":  "navigate",
		"Sec-Fetch-Site":  "cross-site",
		"Sec-CH-UA":       `"HeadlessChrome";v="131", "Not_A Brand";v="24"`,
	})
	// 3e. Spoofed Chrome hitting 404 text/plain without Sec-Fetch-* must count as bot and NOT pollute BrokenLinks.
	sendReq(http.MethodGet, "fluxaipro.art", "/missing-text", "https", "", "198.51.100.14", chromeUA, map[string]string{
		"Accept": "*/*",
	})

	deltas := srv.DrainTrafficDeltas()
	if len(deltas) != 1 {
		t.Fatalf("expected 1 delta for env_prod, got %d", len(deltas))
	}
	d := deltas[0]
	if d.GetPages() != 7 {
		t.Fatalf("pages=%d, want 7 (3 self-ref + 4 legitimate external humans)", d.GetPages())
	}
	if d.GetBotRequests() != 5 {
		t.Fatalf("bot_requests=%d, want 5 spoofed scrapers", d.GetBotRequests())
	}
	if len(d.GetBrokenLinks()) != 0 {
		t.Fatalf("broken_links=%+v, want empty (spoofed 404 must not pollute broken links)", d.GetBrokenLinks())
	}
	refs := map[string]uint64{}
	for _, r := range d.GetTopReferrers() {
		refs[r.GetKey()] = r.GetCount()
	}
	wantRefs := map[string]uint64{
		"(direct)":          3,
		"weixin110.qq.com":  1,
		"bing.com":          1,
		"duckduckgo.com":    1,
		"other.example.com": 1,
	}
	if len(refs) != len(wantRefs) {
		t.Fatalf("top_referrers = %+v, want %+v", refs, wantRefs)
	}
	for k, want := range wantRefs {
		if refs[k] != want {
			t.Fatalf("top_referrers[%q] = %d, want %d (all=%+v)", k, refs[k], want, refs)
		}
	}
}

func TestClassifyTrafficRequestBrowserAndBotBoundaries(t *testing.T) {
	cases := []struct {
		name        string
		path        string
		method      string
		contentType string
		hdrs        trafficRequestHeaders
		extRef      bool
		want        trafficClass
	}{
		// Legitimate humans (anti-false-positive matrix).
		{
			name: "modern chrome https navigation",
			path: "/pricing", method: http.MethodGet, contentType: "text/html; charset=utf-8",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
				accept:         "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
				acceptLanguage: "en-US,en;q=0.9",
				secFetchDest:   "document", secFetchMode: "navigate", secFetchSite: "cross-site", isHTTPS: true,
			},
			extRef: true, want: classPage,
		},
		{
			name: "modern firefox https navigation",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 14.5; rv:132.0) Gecko/20100101 Firefox/132.0",
				accept:         "text/html,application/xhtml+xml",
				acceptLanguage: "zh-CN,zh;q=0.9",
				secFetchDest:   "document", secFetchMode: "navigate", secFetchSite: "none", isHTTPS: true,
			},
			want: classPage,
		},
		{
			name: "wechat android webview without sec-fetch",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Linux; Android 14; Pixel 8; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/122.0.0.0 Mobile Safari/537.36 XWEB/1220099 MicroMessenger/8.0.50",
				accept:         "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
				acceptLanguage: "zh-CN,zh;q=0.9",
				isHTTPS:        true,
			},
			extRef: true, want: classPage,
		},
		{
			name: "android webview omitting wv token but having Version/4.0",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Linux; Android 13; SM-G991B) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/118.0.0.0 Mobile Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classPage,
		},
		{
			name: "ios safari and crios without sec-fetch",
			path: "/blog", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/130.0.6723.90 Mobile/15E148 Safari/604.1",
				accept:         "text/html",
				acceptLanguage: "ja-JP,ja;q=0.9",
				isHTTPS:        true,
			},
			want: classPage,
		},
		{
			name: "legacy desktop chrome 75 without sec-fetch",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/75.0.3770.142 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classPage,
		},
		{
			name: "modern chrome over plain http without sec-fetch",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        false,
			},
			want: classPage,
		},
		{
			name: "nextjs rsc client navigation",
			path: "/docs", method: http.MethodGet, contentType: "text/x-component",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36",
				rsc:            "1",
				accept:         "*/*",
				acceptLanguage: "en-US",
				secFetchDest:   "empty", secFetchMode: "cors", secFetchSite: "same-origin", isHTTPS: true,
			},
			want: classPage,
		},
		// Non-page, non-bot traffic (iframe, file download, fetch('/page'), XHR).
		{
			name: "iframe document is other, not page or bot",
			path: "/embed", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchDest:   "iframe", secFetchMode: "navigate", isHTTPS: true,
			},
			want: classOther,
		},
		{
			name: "document download returning pdf is other",
			path: "/brochure.pdf", method: http.MethodGet, contentType: "application/pdf",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				accept:         "text/html,application/xhtml+xml,*/*;q=0.8",
				acceptLanguage: "en-US",
				secFetchDest:   "document", secFetchMode: "navigate", secFetchSite: "same-origin", isHTTPS: true,
			},
			want: classOther,
		},
		{
			name: "sogou mobile browser human is page",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/100.0.0.0 Mobile Safari/537.36 SogouMobileBrowser/5.30",
				accept:         "text/html",
				acceptLanguage: "zh-CN,zh;q=0.9",
				isHTTPS:        true,
			},
			want: classPage,
		},
		{
			name: "cubot android smartphone human is page",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Linux; Android 11; CUBOT) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchDest:   "document", secFetchMode: "navigate", secFetchSite: "none", isHTTPS: true,
			},
			want: classPage,
		},
		{
			name: "corporate proxy stripping accept-language with complete valid fetch metadata is page",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36",
				accept:       "text/html,application/xhtml+xml",
				secFetchDest: "document", secFetchMode: "navigate", secFetchSite: "cross-site", isHTTPS: true,
			},
			want: classPage,
		},
		{
			name: "next router segment prefetch is prefetch",
			path: "/docs", method: http.MethodGet, contentType: "text/x-component",
			hdrs: trafficRequestHeaders{
				userAgent:                 "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				nextRouterSegmentPrefetch: "/_tree",
				rsc:                       "1",
			},
			want: classPrefetch,
		},
		{
			name: "rsc on pdf download is other not page",
			path: "/brochure.pdf", method: http.MethodGet, contentType: "application/pdf",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				rsc:            "1",
				accept:         "*/*",
				acceptLanguage: "en-US",
				secFetchDest:   "empty", secFetchMode: "cors", secFetchSite: "same-origin", isHTTPS: true,
			},
			want: classOther,
		},
		{
			name: "rsc on post is not page",
			path: "/submit", method: http.MethodPost, contentType: "application/json",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				rsc:            "1",
				accept:         "*/*",
				acceptLanguage: "en-US",
				secFetchDest:   "empty", secFetchMode: "cors", secFetchSite: "same-origin", isHTTPS: true,
			},
			want: classAPI,
		},
		{
			name: "cors fetch of html page without rsc is other",
			path: "/pricing", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchMode:   "cors", isHTTPS: true,
			},
			want: classOther,
		},
		{
			name: "xhr fetching html fragment is api",
			path: "/partial", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Safari/605.1.15",
				accept:         "text/html",
				acceptLanguage: "en-US",
				xRequestedWith: "XMLHttpRequest",
			},
			want: classAPI,
		},
		// Bots & spoofed scrapers.
		{
			name: "spoofed chrome 130 https missing sec-fetch",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classBot,
		},
		{
			name: "spoofed firefox 128 https missing sec-fetch",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classBot,
		},
		{
			name: "spoofed chrome 130 with accept */* and no sec-fetch over https",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36",
				accept:         "*/*",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classBot,
		},
		{
			name: "document dest with accept */* missing text/html",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/130.0.0.0 Safari/537.36",
				accept:         "*/*",
				acceptLanguage: "en-US",
				secFetchDest:   "document", secFetchMode: "navigate", secFetchSite: "cross-site", isHTTPS: true,
			},
			want: classBot,
		},
		{
			name: "document dest with contradictory cors mode",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/130.0.0.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchDest:   "document", secFetchMode: "cors", secFetchSite: "cross-site", isHTTPS: true,
			},
			want: classBot,
		},
		{
			name: "partial sec-fetch-mode navigate only cannot bypass rule D",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchMode:   "navigate", isHTTPS: true,
			},
			want: classBot,
		},
		{
			name: "bogus sec-fetch-site value is bot",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Safari/605.1.15",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchSite:   "bogus", isHTTPS: true,
			},
			want: classBot,
		},
		{
			name: "unknown sec-fetch-dest cannot fall through into page",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Safari/605.1.15",
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchDest:   "bogus", isHTTPS: true,
			},
			want: classOther,
		},
		{
			name: "spoofed chrome head on 404 text/plain without sec-fetch is bot",
			path: "/missing", method: http.MethodHead, contentType: "text/plain",
			hdrs: trafficRequestHeaders{
				userAgent: "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				accept:    "*/*",
				isHTTPS:   true,
			},
			want: classBot,
		},
		{
			name: "spoofed chrome with leading zeros version chrome/0000131 is still bot",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 (Windows NT 10.0) Chrome/0000131.0 Safari/537.36",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classBot,
		},
		{
			name: "rsc with contradictory document dest and cors mode is bot",
			path: "/docs", method: http.MethodGet, contentType: "text/x-component",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				rsc:            "1",
				accept:         "*/*",
				acceptLanguage: "en-US",
				secFetchDest:   "document", secFetchMode: "cors", secFetchSite: "same-origin", isHTTPS: true,
			},
			want: classBot,
		},
		{
			name: "sogou spider is still bot",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent: "Sogou web spider/4.0(+http://www.sogou.com/docs/help/webmasters.htm#07)",
				accept:    "text/html",
			},
			want: classBot,
		},
		{
			name: "generic custombot token is still bot",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent: "Mozilla/5.0 (compatible; ExampleBot/1.0)",
				accept:    "text/html",
			},
			want: classBot,
		},
		{
			name: "non-mozilla custom tool ua on html page",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "CustomLinkHarvester/2.0",
				accept:         "text/html",
				acceptLanguage: "en-US",
				isHTTPS:        true,
			},
			want: classBot,
		},
		{
			name: "deno runtime ua",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{userAgent: "Deno/2.0.1", accept: "text/html", acceptLanguage: "en-US"},
			want: classBot,
		},
		{
			name: "headless client hint with clean ua",
			path: "/", method: http.MethodGet, contentType: "text/html",
			hdrs: trafficRequestHeaders{
				userAgent:      "Mozilla/5.0 Chrome/131.0.0.0 Safari/537.36",
				secCHUA:        `"HeadlessChrome";v="131"`,
				accept:         "text/html",
				acceptLanguage: "en-US",
				secFetchDest:   "document", secFetchMode: "navigate", isHTTPS: true,
			},
			want: classBot,
		},
	}
	for _, tc := range cases {
		got := classifyTrafficRequest(tc.path, tc.method, tc.contentType, tc.hdrs, func() bool { return tc.extRef })
		if got != tc.want {
			t.Errorf("%s: classifyTrafficRequest = %v, want %v", tc.name, got, tc.want)
		}
	}

	if v, ok := uaMajorVersion("mozilla/5.0 knowledg/99.0 safari/537.36", "edg/"); ok || v != 0 {
		t.Errorf("uaMajorVersion matched substring inside knowledg/: got (%d, %v)", v, ok)
	}
	if v, ok := uaMajorVersion("mozilla/5.0 chrome/bad chrome/131.0", "chrome/"); !ok || v != 131 {
		t.Errorf("uaMajorVersion did not advance past invalid match: got (%d, %v), want (131, true)", v, ok)
	}
	if v, ok := uaMajorVersion("mozilla/5.0 chrome/0000131.0", "chrome/"); !ok || v != 131 {
		t.Errorf("uaMajorVersion leading zeros: got (%d, %v), want (131, true)", v, ok)
	}
}
