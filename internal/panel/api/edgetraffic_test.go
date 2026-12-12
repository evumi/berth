package api

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type fakePendingTraffic struct {
	buckets []core.EdgeTrafficBucket
}

func (f fakePendingTraffic) PendingEdgeTraffic(orgID, svcID, envID string, from, to time.Time) []core.EdgeTrafficBucket {
	var out []core.EdgeTrafficBucket
	for _, b := range f.buckets {
		if b.OrgID == orgID && b.ServiceID == svcID && b.EnvironmentID == envID && !b.Hour.Before(from) && b.Hour.Before(to) {
			out = append(out, b)
		}
	}
	return out
}

func TestEdgeTrafficAndRedirectsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	now := h.s.now().UTC()
	curHour := now.Truncate(time.Hour)

	hash := func(i int) uint64 {
		sum := sha256.Sum256([]byte(fmt.Sprintf("v-%d", i)))
		return binary.BigEndian.Uint64(sum[:8])
	}
	var hll1, hll2 []byte
	for i := 0; i < 20; i++ {
		hll1 = core.AddHLL(hll1, hash(i))
	}
	for i := 10; i < 30; i++ {
		hll2 = core.AddHLL(hll2, hash(i))
	}

	// Seed persisted bucket in the current hour.
	if err := h.db.Org(w.orgA).MergeEdgeTraffic(context.Background(), []core.EdgeTrafficBucket{{
		ServiceID: w.svc, EnvironmentID: w.prod, Hour: curHour,
		Requests: 200, Pages: 120, Errors: 4, Bytes: 12000,
		Status2xx: 180, Status3xx: 6, Status4xx: 10, Status5xx: 4,
		APIRequests: 35, BotRequests: 18, MonitorRequests: 6, PrefetchRequests: 4,
		AssetRequests: 60, AssetBytes: 8000, ProbeRequests: 15,
		VisitorHLL:    hll1,
		TopPages:      []core.EdgeTrafficCount{{Key: "/", Count: 80}, {Key: "/pricing", Count: 40}},
		TopPagesOther: 7,
		BrokenLinks:   []core.EdgeTrafficCount{{Key: "/old-pricing", Count: 9}},
		TopReferrers:  []core.EdgeTrafficCount{{Key: "(direct)", Count: 90}, {Key: "news.example.com", Count: 30}},
		StatusCodes:   []core.EdgeTrafficCount{{Key: "200", Count: 180}, {Key: "404", Count: 9}, {Key: "500", Count: 4}},
		TopProbes:     []core.EdgeTrafficCount{{Key: "/.env", Count: 15}},
		TopAssets:     []core.EdgeTrafficAsset{{Path: "/assets/app.js", Requests: 60, Bytes: 8000}},
		IngressNodes:  []string{"nod_1"},
	}}); err != nil {
		t.Fatal(err)
	}

	// Wire a live pending delta from a second ingress node.
	h.s.d.EdgeTraffic = fakePendingTraffic{
		buckets: []core.EdgeTrafficBucket{{
			OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod, Hour: curHour,
			Requests: 50, Pages: 30, Errors: 1, Bytes: 3000,
			Status2xx: 45, Status4xx: 4, Status5xx: 1,
			ProbeRequests: 5,
			VisitorHLL:    hll2,
			TopPages:      []core.EdgeTrafficCount{{Key: "/", Count: 30}},
			BrokenLinks:   []core.EdgeTrafficCount{{Key: "/old-pricing", Count: 2}},
			IngressNodes:  []string{"nod_2"},
		}},
	}

	// Create a viewer in orgA and an owner of a separate orgB for RBAC & cross-tenant checks.
	viewerUser := h.createUser("viewer@example.com", "viewer password!")
	if err := h.db.Org(w.orgA).AddMember(context.Background(), viewerUser.ID, core.RoleViewer); err != nil {
		t.Fatal(err)
	}
	viewer := h.login("viewer@example.com", "viewer password!")

	h.createUser("other@example.com", "other password!")
	other := h.login("other@example.com", "other password!")
	var orgB core.Org
	other.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)

	trafficPath := "/orgs/" + w.orgA + "/services/" + w.svc + "/edge-traffic"
	redirPath := "/orgs/" + w.orgA + "/services/" + w.svc + "/redirects"

	// Viewer can read edge traffic and see persisted + pending merged.
	var report core.EdgeTrafficReport
	viewer.must(200, "GET", trafficPath+"?range=today", nil, &report)
	if report.Summary.Requests != 250 || report.Summary.Pages != 150 || report.Summary.Errors != 5 || report.Summary.ProbeRequests != 20 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if report.Summary.APIRequests != 35 || report.Summary.BotRequests != 18 || report.Summary.MonitorRequests != 6 || report.Summary.PrefetchRequests != 4 || report.TopPagesOther != 7 {
		t.Fatalf("unexpected class/overflow summary: %+v topPagesOther=%d", report.Summary, report.TopPagesOther)
	}
	if report.IngressNodes != 2 {
		t.Fatalf("expected 2 ingress nodes, got %d", report.IngressNodes)
	}
	if report.Summary.Visitors < 25 || report.Summary.Visitors > 35 {
		t.Fatalf("expected ~30 deduplicated visitors, got %d", report.Summary.Visitors)
	}
	if len(report.BrokenLinks) != 1 || report.BrokenLinks[0].Path != "/old-pricing" || report.BrokenLinks[0].Count != 11 || report.BrokenLinks[0].Redirect != nil {
		t.Fatalf("unexpected broken links before redirect: %+v", report.BrokenLinks)
	}

	// Range checks & validation errors.
	for _, rng := range []string{"24h", "7d", "30d"} {
		var r core.EdgeTrafficReport
		w.owner.must(200, "GET", trafficPath+"?range="+rng, nil, &r)
		if r.Range != rng || len(r.Series) == 0 {
			t.Fatalf("unexpected %s report: range=%q len(series)=%d", rng, r.Range, len(r.Series))
		}
	}
	w.owner.must(422, "GET", trafficPath+"?range=year", nil, nil)
	w.owner.must(422, "GET", trafficPath+"?tz_offset=9999", nil, nil)

	// Viewer cannot create redirects (403); owner can create.
	viewer.must(403, "POST", redirPath, map[string]any{"source_path": "/old-pricing", "target_url": "/pricing", "status_code": 301}, nil)

	// Invalid redirect is rejected with 422.
	w.owner.must(422, "POST", redirPath, map[string]any{"source_path": "/_berth/x", "target_url": "/pricing", "status_code": 301}, nil)
	w.owner.must(422, "POST", redirPath, map[string]any{"source_path": "/old", "target_url": "//evil.example/x", "status_code": 301}, nil)

	var created core.EdgeRedirect
	w.owner.must(200, "POST", redirPath, map[string]any{"source_path": "/old-pricing/", "target_url": "/pricing", "status_code": 301}, &created)
	if created.ID == "" || created.SourcePath != "/old-pricing" || created.TargetURL != "/pricing" || created.StatusCode != 301 {
		t.Fatalf("unexpected created redirect: %+v", created)
	}
	// Multi-hop redirect loop (/pricing -> /old-pricing) must be rejected with 422.
	w.owner.must(422, "POST", redirPath, map[string]any{"source_path": "/pricing", "target_url": "/old-pricing", "status_code": 301}, nil)

	// Traffic report now annotates the 404 broken link with the active redirect.
	w.owner.must(200, "GET", trafficPath+"?range=today", nil, &report)
	if len(report.BrokenLinks) != 1 || report.BrokenLinks[0].Redirect == nil || report.BrokenLinks[0].Redirect.TargetURL != "/pricing" {
		t.Fatalf("broken link missing redirect annotation: %+v", report.BrokenLinks)
	}
	if len(report.Redirects) != 1 || report.Redirects[0].ID != created.ID {
		t.Fatalf("redirects missing from report: %+v", report.Redirects)
	}

	// Cross-tenant isolation: orgB receives 404 (never 403) for orgA's service on every endpoint.
	foreignTraffic := "/orgs/" + orgB.ID + "/services/" + w.svc + "/edge-traffic"
	foreignRedir := "/orgs/" + orgB.ID + "/services/" + w.svc + "/redirects"
	other.must(404, "GET", foreignTraffic, nil, nil)
	other.must(404, "GET", foreignRedir, nil, nil)
	other.must(404, "POST", foreignRedir, map[string]any{"source_path": "/old", "target_url": "/new", "status_code": 301}, nil)
	other.must(404, "DELETE", foreignRedir+"/"+created.ID, nil, nil)

	// Viewer cannot delete; owner deletes cleanly.
	viewer.must(403, "DELETE", redirPath+"/"+created.ID, nil, nil)

	// Multi-hop redirect loop returns specific 422 error message (not generic "invalid request").
	var errResp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	w.owner.must(422, "POST", redirPath, map[string]any{
		"source_path": "/pricing",
		"target_url":  "/old-pricing",
		"status_code": 301,
	}, &errResp)
	if !strings.Contains(errResp.Error.Message, "loop") {
		t.Fatalf("expected specific loop message in 422 response, got %+v", errResp)
	}

	w.owner.must(204, "DELETE", redirPath+"/"+created.ID, nil, nil)

	var listed struct {
		Redirects []core.EdgeRedirect `json:"redirects"`
	}
	w.owner.must(200, "GET", redirPath, nil, &listed)
	if len(listed.Redirects) != 0 {
		t.Fatalf("expected 0 redirects after delete, got %+v", listed.Redirects)
	}
}

func TestBuildEdgeTrafficReportDeterministicNonEvictingTopK(t *testing.T) {
	from := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	to := from.Add(30 * 24 * time.Hour)
	byHour := map[int64]core.EdgeTrafficBucket{}

	// Hour 0 has 50 one-off pages with 10 views each; hours 1..100 each give /pricing 5 views (total 500 = #1).
	oneOffs := make([]core.EdgeTrafficCount, 0, core.EdgeTrafficMaxPages)
	for i := 0; i < core.EdgeTrafficMaxPages; i++ {
		oneOffs = append(oneOffs, core.EdgeTrafficCount{Key: fmt.Sprintf("/oneoff/%02d", i), Count: 10})
	}
	byHour[from.Unix()] = core.EdgeTrafficBucket{
		Hour:     from,
		Requests: int64(core.EdgeTrafficMaxPages * 10),
		Pages:    int64(core.EdgeTrafficMaxPages * 10),
		TopPages: oneOffs,
	}
	for i := 1; i <= 100; i++ {
		h := from.Add(time.Duration(i) * time.Hour)
		byHour[h.Unix()] = core.EdgeTrafficBucket{
			Hour:     h,
			Requests: 5,
			Pages:    5,
			TopPages: []core.EdgeTrafficCount{{Key: "/pricing", Count: 5}},
		}
	}

	for run := 0; run < 20; run++ {
		rep := buildEdgeTrafficReport("30d", from, to, 24*time.Hour, byHour, nil, nil)
		if len(rep.TopPages) != core.EdgeTrafficMaxPages {
			t.Fatalf("run %d: expected %d top pages, got %d", run, core.EdgeTrafficMaxPages, len(rep.TopPages))
		}
		if rep.TopPages[0].Key != "/pricing" || rep.TopPages[0].Count != 500 {
			t.Fatalf("run %d: expected /pricing (500) at #1, got %+v", run, rep.TopPages[0])
		}
		if rep.TopPagesOther != 10 {
			t.Fatalf("run %d: expected 1 evicted one-off page (count 10) in other, got %d", run, rep.TopPagesOther)
		}
	}
}

func TestResolveEdgeTrafficWindowSubHourTimezone(t *testing.T) {
	// 2026-12-08 18:15 UTC == 2026-12-08 23:45 IST (UTC+05:30, tz_offset=+330).
	now := time.Date(2026, 12, 8, 18, 15, 0, 0, time.UTC)
	curHour := now.Truncate(time.Hour)
	from, to, bucketDur, _, ok := resolveEdgeTrafficWindow(now, "30d", 330)
	if !ok || bucketDur != 24*time.Hour {
		t.Fatalf("unexpected window result: ok=%v bucket=%v", ok, bucketDur)
	}
	if !curHour.Before(to) {
		t.Fatalf("current hour %v must be strictly inside [from, to) = [%v, %v)", curHour, from, to)
	}
	ist := time.FixedZone("IST", 330*60)
	lastBucketStart := to.Add(-24 * time.Hour).In(ist)
	if lastBucketStart.Year() != 2026 || lastBucketStart.Month() != time.December || lastBucketStart.Day() != 8 {
		t.Fatalf("expected final 30d bucket on local 2026-12-08 IST, got %v", lastBucketStart)
	}
}

func TestBuildEdgeTrafficReportFoldsHistoricalSelfAndWWWReferrers(t *testing.T) {
	from := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	byHour := map[int64]core.EdgeTrafficBucket{
		from.Unix(): {
			Hour:     from,
			Requests: 100,
			Pages:    100,
			TopReferrers: []core.EdgeTrafficCount{
				{Key: "(direct)", Count: 30},
				{Key: "www.fluxaipro.art", Count: 25},
				{Key: "preview.fluxaipro.art", Count: 10},
				{Key: "FLUXAIPRO.ART:443", Count: 5},
				{Key: "www.bing.com", Count: 12},
				{Key: "bing.com", Count: 8},
				{Key: "weixin110.qq.com", Count: 10},
			},
		},
	}
	selfHosts := map[string]struct{}{
		"fluxaipro.art":         {},
		"preview.fluxaipro.art": {},
	}
	rep := buildEdgeTrafficReport("24h", from, to, time.Hour, byHour, nil, selfHosts)
	got := map[string]int64{}
	var sum int64
	for _, r := range rep.TopReferrers {
		got[r.Key] = r.Count
		sum += r.Count
	}
	if sum+rep.TopReferrersOther != 100 {
		t.Fatalf("referrer conservation failed: sum=%d other=%d, want 100", sum, rep.TopReferrersOther)
	}
	if got["(direct)"] != 70 || got["bing.com"] != 20 || got["weixin110.qq.com"] != 10 || len(got) != 3 {
		t.Fatalf("unexpected folded referrers: %+v", got)
	}
}

func TestEdgeTrafficAPIFoldsServiceDomainsBeforeMergeTruncation(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	now := h.s.now().UTC()
	curHour := now.Truncate(time.Hour)

	// Bind apex + www on prod and preview domain on preview env of the same service.
	for _, dom := range []*core.Domain{
		{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "example.art"},
		{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "www.example.art"},
		{ServiceID: w.svc, EnvironmentID: w.preview, Hostname: "preview.example.art"},
	} {
		if err := h.db.Org(w.orgA).CreateDomain(ctx, dom); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 28 distinct external referrers plus historical self-referrers in persisted storage,
	// and a pending delta containing www.-prefixed variants + another self-referrer. Without
	// pre-merge folding, merging would exceed EdgeTrafficMaxReferrers (30) and evict valid hosts.
	storedRefs := []core.EdgeTrafficCount{
		{Key: "(direct)", Count: 10},
		{Key: "www.example.art", Count: 15},
		{Key: "preview.example.art", Count: 5},
	}
	var totalPages int64 = 30
	for i := 1; i <= 26; i++ {
		storedRefs = append(storedRefs, core.EdgeTrafficCount{Key: fmt.Sprintf("ref%02d.example.org", i), Count: 2})
		totalPages += 2
	}
	if err := h.db.Org(w.orgA).MergeEdgeTraffic(ctx, []core.EdgeTrafficBucket{{
		ServiceID:     w.svc,
		EnvironmentID: w.prod,
		Hour:          curHour,
		Requests:      totalPages,
		Pages:         totalPages,
		Status2xx:     totalPages,
		TopReferrers:  storedRefs,
	}}); err != nil {
		t.Fatal(err)
	}

	pendingRefs := []core.EdgeTrafficCount{
		{Key: "EXAMPLE.ART:443", Count: 4},
		{Key: "www.ref01.example.org", Count: 3},
		{Key: "www.ref27.example.org", Count: 1},
		{Key: "ref28.example.org", Count: 1},
	}
	h.s.d.EdgeTraffic = fakePendingTraffic{
		buckets: []core.EdgeTrafficBucket{{
			OrgID:         w.orgA,
			ServiceID:     w.svc,
			EnvironmentID: w.prod,
			Hour:          curHour,
			Requests:      9,
			Pages:         9,
			Status2xx:     9,
			TopReferrers:  pendingRefs,
		}},
	}

	var report core.EdgeTrafficReport
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/edge-traffic?range=today", nil, &report)

	got := map[string]int64{}
	var sum int64
	for _, r := range report.TopReferrers {
		got[r.Key] = r.Count
		sum += r.Count
	}
	if report.TopReferrersOther != 0 {
		t.Fatalf("expected 0 overflow after pre-merge folding (29 total unique referrers <= 30), got other=%d", report.TopReferrersOther)
	}
	if sum != totalPages+9 {
		t.Fatalf("referrer sum=%d, want %d", sum, totalPages+9)
	}
	if got["(direct)"] != 34 {
		t.Fatalf("(direct)=%d, want 34 (10 + 15 + 5 + 4)", got["(direct)"])
	}
	if got["ref01.example.org"] != 5 || got["ref27.example.org"] != 1 || got["ref28.example.org"] != 1 {
		t.Fatalf("expected normalized external referrers preserved, got ref01=%d ref27=%d ref28=%d",
			got["ref01.example.org"], got["ref27.example.org"], got["ref28.example.org"])
	}
	for _, forbidden := range []string{"example.art", "www.example.art", "preview.example.art", "www.ref01.example.org", "www.ref27.example.org"} {
		if _, exists := got[forbidden]; exists {
			t.Fatalf("unexpected unfolded/self referrer %q in report", forbidden)
		}
	}
}

func (f fakePendingTraffic) PendingEdgeTrafficBatch(ctx context.Context, orgID string, targets map[string]string, from, to time.Time) []core.EdgeTrafficBucket {
	var out []core.EdgeTrafficBucket
	for _, b := range f.buckets {
		if b.OrgID == orgID && targets[b.ServiceID] == b.EnvironmentID && !b.Hour.Before(from) && b.Hour.Before(to) {
			out = append(out, b)
		}
	}
	return out
}
