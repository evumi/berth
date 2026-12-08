package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestEdgeTrafficMergeReadAndPrune(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	a := buildGraph(t, db, "alpha", 201)
	os := db.Org(a.org.ID)

	hash := func(i int) uint64 {
		sum := sha256.Sum256([]byte(fmt.Sprintf("v-%d", i)))
		return binary.BigEndian.Uint64(sum[:8])
	}
	var hllA, hllB []byte
	for i := 0; i < 30; i++ {
		hllA = core.AddHLL(hllA, hash(i))
	}
	for i := 15; i < 45; i++ {
		hllB = core.AddHLL(hllB, hash(i))
	}

	h1 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	old := h1.Add(-31 * 24 * time.Hour)
	must(t, os.MergeEdgeTraffic(ctx, []core.EdgeTrafficBucket{
		{
			ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hour: old,
			Requests: 10, Pages: 5,
		},
		{
			ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hour: h1,
			Requests: 100, Pages: 60, Errors: 2, Bytes: 4000,
			Status2xx: 90, Status4xx: 8, Status5xx: 2,
			APIRequests: 15, BotRequests: 12, MonitorRequests: 4, PrefetchRequests: 3,
			AssetRequests: 30, AssetBytes: 2000, ProbeRequests: 5,
			VisitorHLL:   hllA,
			TopPages:     []core.EdgeTrafficCount{{Key: "/", Count: 40}, {Key: "/pricing", Count: 20}},
			TopPagesOther: 5,
			BrokenLinks:  []core.EdgeTrafficCount{{Key: "/old", Count: 6}},
			TopReferrers: []core.EdgeTrafficCount{{Key: "(direct)", Count: 50}},
			StatusCodes:  []core.EdgeTrafficCount{{Key: "200", Count: 90}, {Key: "404", Count: 6}},
			TopProbes:    []core.EdgeTrafficCount{{Key: "/.env", Count: 5}},
			TopAssets:    []core.EdgeTrafficAsset{{Path: "/assets/app.js", Requests: 30, Bytes: 2000}},
			IngressNodes: []string{"nod_1"},
		},
	}))
	// Second ingress node merges into the same hour.
	must(t, os.MergeEdgeTraffic(ctx, []core.EdgeTrafficBucket{
		{
			ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hour: h1,
			Requests: 50, Pages: 30, Errors: 1, Bytes: 2500,
			Status2xx: 45, Status4xx: 4, Status5xx: 1,
			APIRequests: 10, BotRequests: 8, MonitorRequests: 2, PrefetchRequests: 1,
			AssetRequests: 10, AssetBytes: 1000, ProbeRequests: 2,
			VisitorHLL:   hllB,
			TopPages:     []core.EdgeTrafficCount{{Key: "/", Count: 20}, {Key: "/docs", Count: 10}},
			TopPagesOther: 3,
			BrokenLinks:  []core.EdgeTrafficCount{{Key: "/old", Count: 3}},
			TopReferrers: []core.EdgeTrafficCount{{Key: "news.example.com", Count: 25}},
			StatusCodes:  []core.EdgeTrafficCount{{Key: "200", Count: 45}, {Key: "500", Count: 1}},
			TopProbes:    []core.EdgeTrafficCount{{Key: "/.env", Count: 2}},
			TopAssets:    []core.EdgeTrafficAsset{{Path: "/assets/app.js", Requests: 10, Bytes: 1000}},
			IngressNodes: []string{"nod_2"},
		},
	}))

	// Prune older than 30 days.
	must(t, db.System().PruneEdgeTraffic(ctx, h1.Add(-core.EdgeTrafficRetention)))

	got, err := os.EdgeTraffic(ctx, a.service.ID, a.prod.ID, old.Add(-time.Hour), h1.Add(time.Hour))
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("expected 1 bucket after prune, got %d", len(got))
	}
	b := got[0]
	if b.Requests != 150 || b.Pages != 90 || b.Errors != 3 || b.Bytes != 6500 || b.ProbeRequests != 7 {
		t.Fatalf("unexpected merged counters: %+v", b)
	}
	if b.APIRequests != 25 || b.BotRequests != 20 || b.MonitorRequests != 6 || b.PrefetchRequests != 4 || b.TopPagesOther != 8 {
		t.Fatalf("unexpected class/overflow counters: api=%d bot=%d mon=%d pre=%d pagesOther=%d",
			b.APIRequests, b.BotRequests, b.MonitorRequests, b.PrefetchRequests, b.TopPagesOther)
	}
	if len(b.IngressNodes) != 2 {
		t.Fatalf("expected 2 merged ingress nodes, got %+v", b.IngressNodes)
	}
	if est := core.EstimateHLL(b.VisitorHLL); est < 38 || est > 52 {
		t.Fatalf("expected ~45 unique merged visitors, got %d", est)
	}
	if len(b.TopPages) < 3 || b.TopPages[0].Key != "/" || b.TopPages[0].Count != 60 {
		t.Fatalf("unexpected top pages: %+v", b.TopPages)
	}
	if len(b.BrokenLinks) != 1 || b.BrokenLinks[0].Count != 9 {
		t.Fatalf("unexpected broken links: %+v", b.BrokenLinks)
	}
	if len(b.TopAssets) != 1 || b.TopAssets[0].Requests != 40 || b.TopAssets[0].Bytes != 3000 {
		t.Fatalf("unexpected top assets: %+v", b.TopAssets)
	}
}

func TestEdgeRedirectsCRUD(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	a := buildGraph(t, db, "alpha", 201)
	os := db.Org(a.org.ID)

	r := &core.EdgeRedirect{
		ID:         "red_1",
		ServiceID:  a.service.ID,
		SourcePath: "/old-pricing/",
		TargetURL:  "/pricing",
		StatusCode: 301,
		CreatedBy:  a.user.ID,
	}
	must(t, os.UpsertEdgeRedirect(ctx, r))
	if r.SourcePath != "/old-pricing" {
		t.Fatalf("expected normalized source path, got %q", r.SourcePath)
	}

	// Upserting the same normalized source path updates in place and keeps original ID.
	r2 := &core.EdgeRedirect{
		ID:         "red_2",
		ServiceID:  a.service.ID,
		SourcePath: "/old-pricing",
		TargetURL:  "/plans",
		StatusCode: 302,
	}
	must(t, os.UpsertEdgeRedirect(ctx, r2))
	if r2.ID != "red_1" || r2.TargetURL != "/plans" || r2.StatusCode != 302 {
		t.Fatalf("unexpected upsert result: %+v", r2)
	}

	list, err := os.EdgeRedirects(ctx, a.service.ID)
	must(t, err)
	if len(list) != 1 || list[0].TargetURL != "/plans" {
		t.Fatalf("unexpected redirect list: %+v", list)
	}

	// Multi-hop loop (/old-pricing -> /plans and /plans -> /old-pricing) must be rejected.
	if err := os.UpsertEdgeRedirect(ctx, &core.EdgeRedirect{
		ID:         "red_loop",
		ServiceID:  a.service.ID,
		SourcePath: "/plans",
		TargetURL:  "/old-pricing",
		StatusCode: 301,
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on redirect loop, got %v", err)
	}

	must(t, os.DeleteEdgeRedirect(ctx, a.service.ID, "red_1"))
	if err := os.DeleteEdgeRedirect(ctx, a.service.ID, "red_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second delete, got %v", err)
	}
}
