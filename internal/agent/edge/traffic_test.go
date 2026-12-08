package edge

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestEdgeTrafficThreeWayClassificationAndPrivacy(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/pricing", "/pricing/":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("hello page"))
		case "/assets/app.js":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		case "/old-pricing":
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
	srv := New(Config{
		Now:       func() time.Time { return now },
		StateFile: stateFile,
		Transport: backend.Client().Transport,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version:        "1",
		VisitorSalt:    salt,
		VisitorSaltDay: "2026-12-08",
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

	// Verify daily visitor salt is NEVER persisted to disk.
	persisted, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(persisted), "visitorSalt") || strings.Contains(string(persisted), "2026-12-08") {
		t.Fatalf("visitor salt leaked to persisted state file: %s", string(persisted))
	}

	do := func(method, target, referer, ip, ua string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://shop.example.com"+target, nil)
		req.Host = "shop.example.com"
		req.RemoteAddr = ip + ":12345"
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 2 page views with query secrets that must be stripped.
	do(http.MethodGet, "/?secret=super_private_token", "https://news.example.org/post/123?ref=abc", "203.0.113.10", "Mozilla/5.0 A")
	do(http.MethodGet, "/pricing/?plan=pro", "https://shop.example.com/", "203.0.113.10", "Mozilla/5.0 A")
	// 1 static asset.
	do(http.MethodGet, "/assets/app.js?v=99", "https://shop.example.com/", "203.0.113.11", "Mozilla/5.0 B")
	// 1 broken link (404).
	do(http.MethodGet, "/old-pricing?from=email", "", "203.0.113.12", "Mozilla/5.0 C")
	// 1 server error (500).
	do(http.MethodGet, "/boom", "", "203.0.113.12", "Mozilla/5.0 C")
	// 3 scanner probes (must be quarantined from requests, pages, broken links).
	do(http.MethodGet, "/.env", "", "198.51.100.77", "curl/8.0")
	do(http.MethodGet, "/wp-login.php", "", "198.51.100.77", "curl/8.0")
	do(http.MethodGet, "/.git/config", "", "198.51.100.77", "curl/8.0")

	deltas := srv.DrainTrafficDeltas()
	if len(deltas) != 1 {
		t.Fatalf("got %d deltas, want 1", len(deltas))
	}
	d := deltas[0]
	if d.GetRequests() != 5 {
		t.Fatalf("requests=%d, want 5 (probes excluded)", d.GetRequests())
	}
	if d.GetPages() != 2 {
		t.Fatalf("pages=%d, want 2", d.GetPages())
	}
	if d.GetErrors() != 1 || d.GetStatus_5Xx() != 1 {
		t.Fatalf("errors=%d status5xx=%d, want 1", d.GetErrors(), d.GetStatus_5Xx())
	}
	if d.GetStatus_2Xx() != 3 || d.GetStatus_4Xx() != 1 {
		t.Fatalf("2xx=%d 4xx=%d, want 3 and 1", d.GetStatus_2Xx(), d.GetStatus_4Xx())
	}
	if d.GetAssetRequests() != 1 || d.GetAssetBytes() != 2048 {
		t.Fatalf("assets=(%d, %d bytes), want (1, 2048)", d.GetAssetRequests(), d.GetAssetBytes())
	}
	if d.GetProbeRequests() != 3 {
		t.Fatalf("probes=%d, want 3", d.GetProbeRequests())
	}
	if est := core.EstimateHLL(d.GetVisitorHll()); est < 2 || est > 4 {
		t.Fatalf("expected ~3 unique non-probe visitors, got %d", est)
	}

	// Ensure query strings and IP addresses never appear in any drained key.
	for _, list := range [][]*agentpb.EdgeTrafficCount{d.GetTopPages(), d.GetBrokenLinks(), d.GetTopReferrers(), d.GetTopProbes()} {
		for _, item := range list {
			if strings.Contains(item.GetKey(), "?") || strings.Contains(item.GetKey(), "secret") || strings.Contains(item.GetKey(), "203.0.113") {
				t.Fatalf("sensitive query or IP leaked into key: %q", item.GetKey())
			}
		}
	}
	// Check broken links has only /old-pricing (not /.env or /wp-login.php).
	if len(d.GetBrokenLinks()) != 1 || d.GetBrokenLinks()[0].GetKey() != "/old-pricing" {
		t.Fatalf("unexpected broken links: %+v", d.GetBrokenLinks())
	}
	// Check referrers stripped path/query and folded same-host to (direct).
	refMap := map[string]uint64{}
	for _, r := range d.GetTopReferrers() {
		refMap[r.GetKey()] = r.GetCount()
	}
	if refMap["news.example.org"] != 1 || refMap["(direct)"] != 1 {
		t.Fatalf("unexpected referrers: %+v", refMap)
	}

	// Requeue + drain preserves values.
	srv.RequeueTrafficDeltas(deltas)
	again := srv.DrainTrafficDeltas()
	if len(again) != 1 || again[0].GetRequests() != 5 || again[0].GetProbeRequests() != 3 {
		t.Fatalf("requeue lost data: %+v", again)
	}
	if rem := srv.DrainTrafficDeltas(); len(rem) != 0 {
		t.Fatalf("expected empty after drain, got %d", len(rem))
	}
}

func TestEdgeRedirectsServeAndCountAs3xx(t *testing.T) {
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
				{SourcePath: "/promo", TargetUrl: "https://shop.example.com/deals", StatusCode: 302},
				{SourcePath: "/_berth/toolbar.json", TargetUrl: "/evil", StatusCode: 301}, // must be ignored
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// GET /old-pricing matches normalized /old-pricing/.
	req := httptest.NewRequest(http.MethodGet, "https://docs.example.com/old-pricing", nil)
	req.Host = "docs.example.com"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/pricing" {
		t.Fatalf("got %d Location=%q, want 301 /pricing", rec.Code, rec.Header().Get("Location"))
	}
	if backendHits != 0 {
		t.Fatalf("redirect should not hit backend, got %d hits", backendHits)
	}

	// POST does not trigger GET/HEAD redirect and reaches backend.
	postReq := httptest.NewRequest(http.MethodPost, "https://docs.example.com/old-pricing", nil)
	postReq.Host = "docs.example.com"
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK || backendHits != 1 {
		t.Fatalf("POST got %d hits=%d, want 200 and 1 hit", postRec.Code, backendHits)
	}

	deltas := srv.DrainTrafficDeltas()
	if len(deltas) != 1 || deltas[0].GetStatus_3Xx() != 1 || len(deltas[0].GetBrokenLinks()) != 0 {
		t.Fatalf("expected 1 3xx and 0 broken links, got %+v", deltas)
	}
}

func TestEdgeTrafficBoundedCardinality(t *testing.T) {
	c := newEdgeTrafficCollector(func() time.Time {
		return time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	})
	for i := 0; i < 600; i++ {
		c.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/item/"+strings.Repeat("x", 4)+string(rune('a'+(i%26)))+"/"+time.Duration(i).String(), "", "203.0.113.1", "UA", http.StatusOK, 100)
	}
	deltas := c.drain()
	if len(deltas) != 1 {
		t.Fatalf("got %d deltas, want 1", len(deltas))
	}
	if len(deltas[0].GetTopPages()) > core.EdgeTrafficMaxPages {
		t.Fatalf("top pages exceeded cap: %d > %d", len(deltas[0].GetTopPages()), core.EdgeTrafficMaxPages)
	}
}

func TestEdgeTrafficCrossNodeHLLDeduplication(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	salt := bytes.Repeat([]byte{0x7f}, 32)
	c1 := newEdgeTrafficCollector(func() time.Time { return now })
	c2 := newEdgeTrafficCollector(func() time.Time { return now })
	c1.setVisitorSalt("2026-12-08", salt)
	c2.setVisitorSalt("2026-12-08", salt)

	// Same 20 visitors hit BOTH ingress nodes.
	for i := 0; i < 20; i++ {
		ip := "203.0.113." + string(rune('0'+i/10)) + string(rune('0'+i%10))
		c1.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/", "", ip, "Chrome", 200, 10)
		c2.record("org_1", "svc_1", "env_1", "app.example.com", http.MethodGet, "/pricing", "", ip, "Chrome", 200, 10)
	}
	d1 := c1.drain()[0]
	d2 := c2.drain()[0]
	merged := core.MergeHLL(append([]byte(nil), d1.GetVisitorHll()...), d2.GetVisitorHll())
	est := core.EstimateHLL(merged)
	if est < 17 || est > 23 {
		t.Fatalf("cross-node merged HLL should deduplicate 20 shared visitors, got %d", est)
	}
}
