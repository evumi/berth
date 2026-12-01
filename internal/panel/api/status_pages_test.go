package api

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/statuspage"
	"github.com/evumi/berth/internal/panel/store"
)

func TestStatusPagesCRUDRolesSanitizationCacheAtomAndHostHandler(t *testing.T) {
	var mu sync.Mutex
	now := time.Now().UTC().Truncate(time.Second)
	clk := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	h := newHarness(t, func(d *Deps) {
		d.Clock = clk
		d.BaseDomain = "apps.berth.test"
		d.PanelHost = "panel.berth.test"
		d.PanelOrigin = "https://panel.berth.test"
		d.ObjectStorage = &objectstorage.Manager{Store: d.Store, BaseDomain: "apps.berth.test"}
	})
	w := setupWorld(t, h)
	ctx := context.Background()

	member := h.login("member@example.com", "member password")
	h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")
	h.createUser("other@example.com", "other password")
	ownerB := h.login("other@example.com", "other password")
	var orgBObj struct{ ID string }
	ownerB.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgBObj)
	orgB := orgBObj.ID

	// Seed an uptime monitor in org A with sensitive internal fields (secret token in URL, raw error, node IP).
	monA := &store.UptimeMonitor{
		Name:                "internal-prod-api-10.42.0.9",
		URL:                 "https://secret-internal.example.com/healthz?token=supersecret999",
		Method:              "GET",
		IntervalSeconds:     60,
		TimeoutSeconds:      10,
		StatusMin:           200,
		StatusMax:           399,
		FailuresBeforeAlert: 3,
		Enabled:             true,
		ServiceID:           w.svc,
		EnvironmentID:       w.prod,
	}
	must(t, h.db.Org(w.orgA).CreateUptimeMonitor(ctx, monA))
	// Record checks: yesterday 2 OK, today 2 OK + 1 fail (degraded).
	yesterday := now.AddDate(0, 0, -1)
	must(t, h.db.Org(w.orgA).RecordUptimeCheck(ctx, monA.ID, store.UptimeCheck{At: yesterday, OK: true, StatusCode: 200, LatencyMS: 80}))
	must(t, h.db.Org(w.orgA).RecordUptimeCheck(ctx, monA.ID, store.UptimeCheck{At: yesterday.Add(time.Minute), OK: true, StatusCode: 200, LatencyMS: 120}))
	must(t, h.db.Org(w.orgA).RecordUptimeCheck(ctx, monA.ID, store.UptimeCheck{At: now.Add(-2 * time.Minute), OK: true, StatusCode: 200, LatencyMS: 60}))
	must(t, h.db.Org(w.orgA).RecordUptimeCheck(ctx, monA.ID, store.UptimeCheck{At: now.Add(-time.Minute), OK: false, StatusCode: 503, LatencyMS: 900, ErrorClass: "dial_10_42_0_9_refused"}))

	// Viewer cannot create a status page.
	viewer.must(403, "POST", "/orgs/"+w.orgA+"/status-pages", map[string]any{"slug": "acme-status", "title": "Acme"}, nil)

	// Member cannot set custom_domain on create.
	member.must(403, "POST", "/orgs/"+w.orgA+"/status-pages", map[string]any{
		"slug": "acme-status", "title": "Acme Status", "custom_domain": "status.acme.test",
	}, nil)

	// Member CAN create a status page without custom_domain.
	var page statuspage.PageDetail
	member.must(201, "POST", "/orgs/"+w.orgA+"/status-pages", map[string]any{
		"slug":            "acme-status",
		"title":           "Acme Status",
		"description":     "Live service availability",
		"show_uptime_pct": true,
		"show_latency":    true,
	}, &page)
	if page.ID == "" || page.Slug != "acme-status" || !page.Enabled {
		t.Fatalf("unexpected page: %+v", page)
	}

	// Viewer can list and get status pages.
	var listRes struct{ Items []statuspage.PageView }
	viewer.must(200, "GET", "/orgs/"+w.orgA+"/status-pages", nil, &listRes)
	if len(listRes.Items) != 1 || listRes.Items[0].ID != page.ID {
		t.Fatalf("viewer list: %+v", listRes)
	}
	viewer.must(200, "GET", "/orgs/"+w.orgA+"/status-pages/"+page.ID, nil, nil)

	// Member cannot patch custom_domain, owner can.
	member.must(403, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"custom_domain": "status.acme.test"}, nil)
	// Reserved platform host, BaseDomain, and sslip.io rejected (P1-6).
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"custom_domain": "panel.berth.test"}, nil)
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"custom_domain": "status.apps.berth.test"}, nil)
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"custom_domain": "status.1.2.3.4.sslip.io"}, nil)
	// Owner sets valid custom_domain.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"custom_domain": "status.acme.test"}, &page)
	if page.CustomDomain != "status.acme.test" {
		t.Fatalf("custom_domain not saved: %+v", page)
	}

	// Service domain creation rejects hostname already bound to status page.
	w.owner.must(409, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/domains", map[string]any{
		"environment_id": w.prod, "hostname": "status.acme.test",
	}, nil)

	// Member cannot delete a page that has a custom_domain.
	member.must(403, "DELETE", "/orgs/"+w.orgA+"/status-pages/"+page.ID, nil, nil)

	// Bind monitor with public-safe display name.
	var itemsResp struct{ Items []statuspage.ItemView }
	member.must(200, "PUT", "/orgs/"+w.orgA+"/status-pages/"+page.ID+"/items", map[string]any{
		"items": []map[string]any{
			{"group_name": "Core Platform", "display_name": "Public API", "monitor_id": monA.ID, "sort_order": 1},
		},
	}, &itemsResp)
	if len(itemsResp.Items) != 1 || itemsResp.Items[0].DisplayName != "Public API" {
		t.Fatalf("items: %+v", itemsResp)
	}
	itemID := itemsResp.Items[0].ID

	// Post a public incident + timeline update.
	var inc statuspage.IncidentView
	member.must(201, "POST", "/orgs/"+w.orgA+"/status-pages/"+page.ID+"/incidents", map[string]any{
		"title":             "Elevated API error rates",
		"status":            "investigating",
		"impact":            "major",
		"affected_item_ids": []string{itemID},
		"message":           "We are investigating elevated 5xx responses.",
	}, &inc)
	if inc.ID == "" || len(inc.Updates) != 1 {
		t.Fatalf("incident: %+v", inc)
	}
	member.must(201, "POST", "/orgs/"+w.orgA+"/status-pages/"+page.ID+"/incidents/"+inc.ID+"/updates", map[string]any{
		"status":  "identified",
		"message": "Root cause identified in upstream proxy.",
	}, &inc)
	if inc.Status != "identified" || len(inc.Updates) != 2 {
		t.Fatalf("updated incident: %+v", inc)
	}

	// Cross-tenant isolation: org B gets 404 on org A's page, items, incidents, and cannot bind org A's monitor.
	ownerB.must(404, "GET", "/orgs/"+orgB+"/status-pages/"+page.ID, nil, nil)
	ownerB.must(404, "PATCH", "/orgs/"+orgB+"/status-pages/"+page.ID, map[string]any{"title": "Hijack"}, nil)
	ownerB.must(404, "DELETE", "/orgs/"+orgB+"/status-pages/"+page.ID, nil, nil)
	var pageB statuspage.PageDetail
	ownerB.must(201, "POST", "/orgs/"+orgB+"/status-pages", map[string]any{"slug": "bravo-status", "title": "Bravo"}, &pageB)
	ownerB.must(404, "PUT", "/orgs/"+orgB+"/status-pages/"+pageB.ID+"/items", map[string]any{
		"items": []map[string]any{{"display_name": "Steal", "monitor_id": monA.ID}},
	}, nil)

	// ---- Public JSON endpoint (unauthenticated) ----
	pubReq := func(path, inm string) (*http.Response, []byte) {
		req, err := http.NewRequest("GET", h.srv.URL+apiPrefix+path, nil)
		must(t, err)
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		must(t, err)
		return resp, b
	}

	resp, rawJSON := pubReq("/public/status/acme-status", "")
	if resp.StatusCode != 200 {
		t.Fatalf("public status: %d %s", resp.StatusCode, rawJSON)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != statuspage.PublicCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", cc, statuspage.PublicCacheControl)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	// STRICT SANITIZATION CHECK: none of these internal strings may appear in public JSON.
	rawStr := string(rawJSON)
	for _, forbidden := range []string{
		w.orgA, w.svc, w.prod, monA.ID,
		"secret-internal.example.com", "supersecret999",
		"dial_10_42_0_9_refused", "10.42.0.9",
		"member@example.com", "owner@example.com", w.member,
	} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("public status JSON leaked forbidden string %q:\n%s", forbidden, rawStr)
		}
	}

	var pub statuspage.PublicPage
	must(t, json.Unmarshal(rawJSON, &pub))
	if pub.Title != "Acme Status" || pub.OverallStatus != "partial_outage" || len(pub.Groups) != 1 || len(pub.Groups[0].Items) != 1 {
		t.Fatalf("unexpected public page: %+v", pub)
	}
	it := pub.Groups[0].Items[0]
	if it.DisplayName != "Public API" || it.Status != "degraded" || len(it.Days) != 90 {
		t.Fatalf("unexpected public item (days=%d): %+v", len(it.Days), it)
	}
	if it.Uptime90d == nil || *it.Uptime90d != 75 || it.AvgLatencyMS == nil || *it.AvgLatencyMS == 0 {
		t.Fatalf("expected uptime_90d=75 and avg_latency_ms>0, got uptime=%v latency=%v", it.Uptime90d, it.AvgLatencyMS)
	}

	// ETag 304 Not Modified (both exact and weak W/ forms).
	r304, body304 := pubReq("/public/status/acme-status", etag)
	if r304.StatusCode != 304 || len(body304) != 0 {
		t.Fatalf("expected 304, got %d (%d bytes)", r304.StatusCode, len(body304))
	}
	r304w, _ := pubReq("/public/status/acme-status", "W/"+etag)
	if r304w.StatusCode != 304 {
		t.Fatalf("expected weak ETag 304, got %d", r304w.StatusCode)
	}

	// 15s in-memory cache: advancing 5s returns cached generated_at; advancing past 15s refreshes it.
	advance(5 * time.Second)
	_, rawJSON2 := pubReq("/public/status/acme-status", "")
	var pub2 statuspage.PublicPage
	must(t, json.Unmarshal(rawJSON2, &pub2))
	if !pub2.GeneratedAt.Equal(pub.GeneratedAt) {
		t.Fatalf("expected cache hit within 15s: got %v vs %v", pub2.GeneratedAt, pub.GeneratedAt)
	}

	// Immediate invalidation on write (resolving incident changes overall_status & ETag immediately).
	member.must(201, "POST", "/orgs/"+w.orgA+"/status-pages/"+page.ID+"/incidents/"+inc.ID+"/updates", map[string]any{
		"status":  "resolved",
		"message": "Traffic fully restored.",
	}, nil)
	resp3, rawJSON3 := pubReq("/public/status/acme-status", etag)
	if resp3.StatusCode != 200 || resp3.Header.Get("ETag") == etag {
		t.Fatalf("expected cache invalidation after write: status=%d etag=%q", resp3.StatusCode, resp3.Header.Get("ETag"))
	}
	var pub3 statuspage.PublicPage
	must(t, json.Unmarshal(rawJSON3, &pub3))
	if pub3.OverallStatus != "degraded" { // incident resolved, monitor still degraded
		t.Fatalf("expected overall_status=degraded after incident resolved, got %q", pub3.OverallStatus)
	}

	// Advance past 15s TTL -> refreshes generated_at.
	advance(16 * time.Second)
	_, rawJSON4 := pubReq("/public/status/acme-status", "")
	var pub4 statuspage.PublicPage
	must(t, json.Unmarshal(rawJSON4, &pub4))
	if !pub4.GeneratedAt.After(pub3.GeneratedAt) {
		t.Fatalf("expected cache refresh after 15s TTL: %v vs %v", pub4.GeneratedAt, pub3.GeneratedAt)
	}

	// ---- Public Atom feed ----
	atomResp, atomBytes := pubReq("/public/status/acme-status/feed.atom", "")
	if atomResp.StatusCode != 200 {
		t.Fatalf("atom feed: %d %s", atomResp.StatusCode, atomBytes)
	}
	if ct := atomResp.Header.Get("Content-Type"); !strings.Contains(ct, "application/atom+xml") {
		t.Fatalf("atom Content-Type = %q", ct)
	}
	atomStr := string(atomBytes)
	for _, forbidden := range []string{w.orgA, w.svc, monA.ID, "secret-internal.example.com", "supersecret999", "dial_10_42_0_9_refused"} {
		if strings.Contains(atomStr, forbidden) {
			t.Fatalf("Atom feed leaked %q:\n%s", forbidden, atomStr)
		}
	}
	var parsedFeed struct {
		XMLName xml.Name `xml:"feed"`
		Title   string   `xml:"title"`
		Entries []struct {
			Title   string `xml:"title"`
			Summary string `xml:"summary"`
		} `xml:"entry"`
	}
	must(t, xml.Unmarshal(atomBytes, &parsedFeed))
	if parsedFeed.Title != "Acme Status" || len(parsedFeed.Entries) != 1 || parsedFeed.Entries[0].Title != "Elevated API error rates" {
		t.Fatalf("unexpected Atom feed: %+v", parsedFeed)
	}

	// Atom ETag 304.
	atom304, _ := pubReq("/public/status/acme-status/feed.atom", atomResp.Header.Get("ETag"))
	if atom304.StatusCode != 304 {
		t.Fatalf("expected Atom 304, got %d", atom304.StatusCode)
	}

	// ---- Custom domain HostHandler isolation ----
	nextHit := false
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextHit = true
		w.WriteHeader(http.StatusTeapot)
	})
	webUIHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-WebUI", "1")
		w.WriteHeader(http.StatusOK)
	})
	hostH := h.s.d.StatusPages.HostHandler(nextHandler, h.s.routes(), webUIHandler)

	doHost := func(method, host, path string) *httptest.ResponseRecorder {
		nextHit = false
		req := httptest.NewRequest(method, "https://"+host+path, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		hostH.ServeHTTP(rec, req)
		return rec
	}

	// Root redirects to /status/{slug}.
	rec := doHost("GET", "status.acme.test", "/")
	if rec.Code != 302 || rec.Header().Get("Location") != "/status/acme-status" {
		t.Fatalf("custom domain root: %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	// /status/{slug} and /assets/* serve webUI.
	if r := doHost("GET", "status.acme.test", "/status/acme-status"); r.Code != 200 || r.Header().Get("X-WebUI") != "1" {
		t.Fatalf("custom domain SPA: %d", r.Code)
	}
	if r := doHost("GET", "status.acme.test", "/assets/main.js"); r.Code != 200 || r.Header().Get("X-WebUI") != "1" {
		t.Fatalf("custom domain asset: %d", r.Code)
	}
	// /api/v1/public/status/{slug} and /feed.atom serve the bound page.
	if r := doHost("GET", "status.acme.test", "/api/v1/public/status/acme-status"); r.Code != 200 {
		t.Fatalf("custom domain public JSON: %d", r.Code)
	}
	if r := doHost("GET", "status.acme.test", "/feed.atom"); r.Code != 200 || !strings.Contains(r.Header().Get("Content-Type"), "application/atom+xml") {
		t.Fatalf("custom domain /feed.atom: %d %q", r.Code, r.Header().Get("Content-Type"))
	}
	// ACME HTTP-01 passes through to next.
	if r := doHost("GET", "status.acme.test", "/.well-known/acme-challenge/tok123"); r.Code != http.StatusTeapot || !nextHit {
		t.Fatalf("custom domain ACME challenge: %d nextHit=%v", r.Code, nextHit)
	}
	// Control-plane and other-slug routes MUST be refused with 404 (never reach panel).
	for _, blocked := range []string{"/login", "/setup", "/api/v1/orgs/" + w.orgA, "/status/bravo-status", "/api/v1/public/status/bravo-status"} {
		if r := doHost("GET", "status.acme.test", blocked); r.Code != 404 || nextHit {
			t.Fatalf("custom domain %s should be 404 (not panel), got %d nextHit=%v", blocked, r.Code, nextHit)
		}
	}
	// Non-GET/HEAD methods refused with 405.
	if r := doHost("POST", "status.acme.test", "/api/v1/public/status/acme-status"); r.Code != 405 {
		t.Fatalf("custom domain POST: %d", r.Code)
	}
	// Unbound host passes through to next.
	if r := doHost("GET", "panel.berth.test", "/login"); r.Code != http.StatusTeapot || !nextHit {
		t.Fatalf("unbound host should pass through: %d nextHit=%v", r.Code, nextHit)
	}

	// Member cannot toggle enabled on a status page with a custom domain (P1-7); owner can.
	enabled := false
	member.must(403, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"enabled": enabled}, nil)
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/status-pages/"+page.ID, map[string]any{"enabled": enabled}, nil)
	r404, _ := pubReq("/public/status/acme-status", "")
	if r404.StatusCode != 404 {
		t.Fatalf("disabled page should be 404, got %d", r404.StatusCode)
	}
	if ds := h.s.d.StatusPages.CustomDomains(); len(ds) != 0 {
		t.Fatalf("disabled page custom domain should not be listed, got %v", ds)
	}

	// P0-1 regression: even while DISABLED, org A's status page custom domain MUST still be
	// reserved against another org's service domains AND object storage domains (endpoint & bucket)!
	var projB struct {
		Project     core.Project     `json:"project"`
		Environment core.Environment `json:"production_environment"`
	}
	ownerB.must(201, "POST", "/orgs/"+orgB+"/projects", map[string]string{"name": "BravoApp"}, &projB)
	var svcB core.Service
	ownerB.must(201, "POST", "/orgs/"+orgB+"/projects/"+projB.Project.ID+"/services", map[string]any{
		"name": "web", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80, "public": true,
	}, &svcB)
	ownerB.must(409, "POST", "/orgs/"+orgB+"/services/"+svcB.ID+"/domains", map[string]any{
		"environment_id": projB.Environment.ID, "hostname": "status.acme.test",
	}, nil)
	ownerB.must(409, "POST", "/orgs/"+orgB+"/projects/"+projB.Project.ID+"/storage/domains", map[string]any{
		"hostname": "status.acme.test", "kind": "endpoint",
	}, nil)
	ownerB.must(409, "POST", "/orgs/"+orgB+"/projects/"+projB.Project.ID+"/storage/domains", map[string]any{
		"hostname": "status.acme.test", "kind": "bucket", "bucket": "public",
	}, nil)

	// P1-8 regression: paneldomain.Put rejects colliding with an existing status page custom domain.
	pd := paneldomain.New(paneldomain.Config{
		Store: h.db.System(),
	})
	if _, err := pd.Put(ctx, paneldomain.PutRequest{Domain: "status.acme.test", SkipDNSCheck: true}); err == nil {
		t.Fatal("paneldomain.Put should reject hostname reserved by a status page")
	}

	// P1-8 regression: HostHandler never shadows a reserved host even if store had a matching row.
	must(t, h.db.Org(w.orgA).CreateStatusPage(ctx, &store.StatusPage{
		Slug: "shadow-attempt", Title: "Shadow", CustomDomain: "panel.berth.test", Enabled: true,
	}, 10))
	if r := doHost("GET", "panel.berth.test", "/login"); r.Code != http.StatusTeapot || !nextHit {
		t.Fatalf("reserved host must always delegate to next, got %d nextHit=%v", r.Code, nextHit)
	}

	// Owner can delete incident and page, and audit records exist.
	member.must(204, "DELETE", "/orgs/"+w.orgA+"/status-pages/"+page.ID+"/incidents/"+inc.ID, nil, nil)
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/status-pages/"+page.ID, nil, nil)

	entries, err := h.db.Org(w.orgA).AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	actions := map[string]bool{}
	for _, e := range entries {
		actions[e.Action] = true
	}
	for _, want := range []string{
		"status_page.create", "status_page.update", "status_page.items_update",
		"status_page.incident_create", "status_page.incident_update_add",
		"status_page.incident_delete", "status_page.delete",
	} {
		if !actions[want] {
			t.Fatalf("missing audit action %q in %v", want, actions)
		}
	}
}
