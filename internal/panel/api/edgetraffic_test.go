package api

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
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
		VisitorHLL:   hll1,
		TopPages:     []core.EdgeTrafficCount{{Key: "/", Count: 80}, {Key: "/pricing", Count: 40}},
		TopPagesOther: 7,
		BrokenLinks:  []core.EdgeTrafficCount{{Key: "/old-pricing", Count: 9}},
		TopReferrers: []core.EdgeTrafficCount{{Key: "(direct)", Count: 90}, {Key: "news.example.com", Count: 30}},
		StatusCodes:  []core.EdgeTrafficCount{{Key: "200", Count: 180}, {Key: "404", Count: 9}, {Key: "500", Count: 4}},
		TopProbes:    []core.EdgeTrafficCount{{Key: "/.env", Count: 15}},
		TopAssets:    []core.EdgeTrafficAsset{{Path: "/assets/app.js", Requests: 60, Bytes: 8000}},
		IngressNodes: []string{"nod_1"},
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
	w.owner.must(204, "DELETE", redirPath+"/"+created.ID, nil, nil)

	var listed struct {
		Redirects []core.EdgeRedirect `json:"redirects"`
	}
	w.owner.must(200, "GET", redirPath, nil, &listed)
	if len(listed.Redirects) != 0 {
		t.Fatalf("expected 0 redirects after delete, got %+v", listed.Redirects)
	}
}
