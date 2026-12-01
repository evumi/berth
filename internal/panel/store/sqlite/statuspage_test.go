package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addStatusPageCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	now := time.Now().UTC()

	nf := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}

	monA := &store.UptimeMonitor{
		Name: "sp-mon-a", URL: "https://sp-a.example.com/", Method: "GET",
		IntervalSeconds: 60, TimeoutSeconds: 10, StatusMin: 200, StatusMax: 399,
		FailuresBeforeAlert: 3, Enabled: true, ServiceID: a.service.ID, EnvironmentID: a.prod.ID,
	}
	must(t, sa.CreateUptimeMonitor(ctx, monA))
	must(t, sa.RecordUptimeCheck(ctx, monA.ID, store.UptimeCheck{At: now, OK: true, StatusCode: 200, LatencyMS: 45}))

	monB := &store.UptimeMonitor{
		Name: "sp-mon-b", URL: "https://sp-b.example.com/", Method: "GET",
		IntervalSeconds: 60, TimeoutSeconds: 10, StatusMin: 200, StatusMax: 399,
		FailuresBeforeAlert: 3, Enabled: true, ServiceID: b.service.ID, EnvironmentID: b.prod.ID,
	}
	must(t, sb.CreateUptimeMonitor(ctx, monB))

	pageA := &store.StatusPage{
		Slug: "alpha-status", Title: "Alpha Status", Description: "Public alpha",
		CustomDomain: "status.alpha.example.com", Enabled: true, ShowUptimePct: true, ShowLatency: true,
		CreatedAt: now, UpdatedAt: now,
	}
	must(t, sa.CreateStatusPage(ctx, pageA, 10))
	must(t, sa.ReplaceStatusPageItems(ctx, pageA.ID, []store.StatusPageItem{
		{GroupName: "Core", DisplayName: "API", MonitorID: monA.ID, SortOrder: 1},
	}))
	itemsA, err := sa.StatusPageItems(ctx, pageA.ID)
	must(t, err)
	incA := &store.StatusIncident{
		PageID: pageA.ID, Title: "API latency", Status: "investigating", Impact: "minor",
		AffectedItemIDs: []string{itemsA[0].ID}, CreatedBy: a.user.ID, CreatedAt: now, UpdatedAt: now,
	}
	initUpd := &store.StatusIncidentUpdate{Status: "investigating", Message: "Looking into it", CreatedBy: a.user.ID, CreatedAt: now}
	must(t, sa.CreateStatusIncident(ctx, incA, initUpd))

	pageB := &store.StatusPage{
		Slug: "bravo-status", Title: "Bravo Status", Enabled: true, ShowUptimePct: true,
		CreatedAt: now, UpdatedAt: now,
	}
	must(t, sb.CreateStatusPage(ctx, pageB, 10))

	cases["UptimeDailyRollups"] = func(t *testing.T) {
		_, err := sb.UptimeDailyRollups(ctx, monA.ID, now.AddDate(0, 0, -90).Format("2006-01-02"))
		nf(t, err)
	}
	cases["StatusPages"] = func(t *testing.T) {
		l, err := sb.StatusPages(ctx)
		must(t, err)
		for _, p := range l {
			if p.OrgID == a.org.ID || p.ID == pageA.ID {
				t.Fatalf("org A status page leaked to B: %+v", p)
			}
		}
	}
	cases["StatusPage"] = func(t *testing.T) {
		_, err := sb.StatusPage(ctx, pageA.ID)
		nf(t, err)
	}
	cases["CreateStatusPage"] = func(t *testing.T) {
		// Caller-supplied OrgID is ignored; reusing A's ID/slug/domain fails with ErrConflict.
		dupSlug := &store.StatusPage{OrgID: a.org.ID, Slug: pageA.Slug, Title: "Hijack"}
		if err := sb.CreateStatusPage(ctx, dupSlug, 10); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("duplicate slug: want ErrConflict, got %v", err)
		}
		dupDomain := &store.StatusPage{OrgID: a.org.ID, Slug: "bravo-hijack", Title: "Hijack", CustomDomain: pageA.CustomDomain}
		if err := sb.CreateStatusPage(ctx, dupDomain, 10); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("duplicate custom_domain: want ErrConflict, got %v", err)
		}
		fresh := &store.StatusPage{OrgID: a.org.ID, Slug: "bravo-fresh", Title: "Bravo Fresh"}
		must(t, sb.CreateStatusPage(ctx, fresh, 10))
		if fresh.OrgID != b.org.ID {
			t.Fatalf("page escaped org B: %s", fresh.OrgID)
		}
		_, err := sa.StatusPage(ctx, fresh.ID)
		nf(t, err)
	}
	cases["UpdateStatusPage"] = func(t *testing.T) {
		hijack := *pageA
		hijack.Title = "Hijacked"
		nf(t, sb.UpdateStatusPage(ctx, &hijack))
		got, err := sa.StatusPage(ctx, pageA.ID)
		must(t, err)
		if got.Title != "Alpha Status" {
			t.Fatalf("org A status page modified: %+v", got)
		}
	}
	cases["DeleteStatusPage"] = func(t *testing.T) {
		nf(t, sb.DeleteStatusPage(ctx, pageA.ID))
		if _, err := sa.StatusPage(ctx, pageA.ID); err != nil {
			t.Fatalf("org A status page deleted by B: %v", err)
		}
	}
	cases["StatusPageItems"] = func(t *testing.T) {
		_, err := sb.StatusPageItems(ctx, pageA.ID)
		nf(t, err)
	}
	cases["ReplaceStatusPageItems"] = func(t *testing.T) {
		// Cannot replace items on A's page.
		nf(t, sb.ReplaceStatusPageItems(ctx, pageA.ID, []store.StatusPageItem{
			{DisplayName: "Hijack", MonitorID: monB.ID},
		}))
		// Cannot bind A's monitor onto B's page.
		nf(t, sb.ReplaceStatusPageItems(ctx, pageB.ID, []store.StatusPageItem{
			{DisplayName: "Leak", MonitorID: monA.ID},
		}))
		// Passing A's item ID onto B's page assigns a fresh ID instead of colliding/hijacking.
		must(t, sb.ReplaceStatusPageItems(ctx, pageB.ID, []store.StatusPageItem{
			{ID: itemsA[0].ID, DisplayName: "Own", MonitorID: monB.ID},
		}))
		itemsB, err := sb.StatusPageItems(ctx, pageB.ID)
		must(t, err)
		if len(itemsB) != 1 || itemsB[0].ID == itemsA[0].ID {
			t.Fatalf("item ID reused across tenants: %+v", itemsB)
		}
	}
	cases["StatusIncidents"] = func(t *testing.T) {
		_, err := sb.StatusIncidents(ctx, pageA.ID, 50)
		nf(t, err)
	}
	cases["StatusIncident"] = func(t *testing.T) {
		_, err := sb.StatusIncident(ctx, incA.ID)
		nf(t, err)
	}
	cases["CreateStatusIncident"] = func(t *testing.T) {
		nf(t, sb.CreateStatusIncident(ctx, &store.StatusIncident{
			PageID: pageA.ID, Title: "Hijack", Status: "investigating", Impact: "critical", CreatedBy: b.user.ID,
		}, nil))
	}
	cases["UpdateStatusIncident"] = func(t *testing.T) {
		hijack := *incA
		hijack.Title = "Hijacked"
		nf(t, sb.UpdateStatusIncident(ctx, &hijack))
		got, err := sa.StatusIncident(ctx, incA.ID)
		must(t, err)
		if got.Title != "API latency" {
			t.Fatalf("org A incident changed: %+v", got)
		}
	}
	cases["DeleteStatusIncident"] = func(t *testing.T) {
		nf(t, sb.DeleteStatusIncident(ctx, incA.ID))
		if _, err := sa.StatusIncident(ctx, incA.ID); err != nil {
			t.Fatalf("org A incident deleted by B: %v", err)
		}
	}
	cases["StatusIncidentUpdates"] = func(t *testing.T) {
		_, err := sb.StatusIncidentUpdates(ctx, incA.ID)
		nf(t, err)
	}
	cases["AddStatusIncidentUpdate"] = func(t *testing.T) {
		nf(t, sb.AddStatusIncidentUpdate(ctx, &store.StatusIncidentUpdate{
			IncidentID: incA.ID, Status: "resolved", Message: "hijack", CreatedBy: b.user.ID,
		}, "resolved", now))
		upds, err := sa.StatusIncidentUpdates(ctx, incA.ID)
		must(t, err)
		if len(upds) != 1 {
			t.Fatalf("org A incident updates changed: %+v", upds)
		}
	}
}

func TestUptimeDailyRollupsAggregationAndRetention(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "rollups", 333)
	os := db.Org(g.org.ID)

	mon := &store.UptimeMonitor{
		Name: "web", URL: "https://web.example.com/", Method: "GET",
		IntervalSeconds: 60, TimeoutSeconds: 10, StatusMin: 200, StatusMax: 399,
		FailuresBeforeAlert: 3, Enabled: true, ServiceID: g.service.ID, EnvironmentID: g.prod.ID,
	}
	must(t, os.CreateUptimeMonitor(ctx, mon))

	day1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	dayOld := day1.AddDate(0, 0, -100)

	// Record an old check (> 90 days before day2).
	must(t, os.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: dayOld, OK: true, StatusCode: 200, LatencyMS: 100}))

	// Day 1: 2 OK (100ms, 200ms -> avg 150ms), 1 failure (status becomes degraded since FailuresBeforeAlert=3).
	must(t, os.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: day1, OK: true, StatusCode: 200, LatencyMS: 100}))
	must(t, os.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: day1.Add(time.Minute), OK: true, StatusCode: 200, LatencyMS: 200}))
	must(t, os.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: day1.Add(2 * time.Minute), OK: false, StatusCode: 500, LatencyMS: 900, ErrorClass: "http_5xx"}))

	// Day 2: 1 OK (60ms).
	must(t, os.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: day2, OK: true, StatusCode: 200, LatencyMS: 60}))

	rollups, err := os.UptimeDailyRollups(ctx, mon.ID, "2026-01-01")
	must(t, err)
	if len(rollups) != 2 {
		t.Fatalf("want 2 rollups (old day pruned on RecordUptimeCheck), got %+v", rollups)
	}
	if rollups[0].DayUTC != "2026-06-01" || rollups[0].Total != 3 || rollups[0].OK != 2 || rollups[0].Degraded != 1 || rollups[0].AvgLatencyMS != 150 {
		t.Fatalf("day1 rollup mismatch: %+v", rollups[0])
	}
	if rollups[1].DayUTC != "2026-06-02" || rollups[1].Total != 1 || rollups[1].OK != 1 || rollups[1].Degraded != 0 || rollups[1].AvgLatencyMS != 60 {
		t.Fatalf("day2 rollup mismatch: %+v", rollups[1])
	}

	// PruneAlertData prunes rollups older than 90 days before now (checksBefore = now - UptimeCheckRetention).
	futureNow := day2.AddDate(0, 0, 95)
	must(t, db.System().PruneAlertData(ctx, futureNow.Add(-store.UptimeCheckRetention), futureNow))
	rollups, err = os.UptimeDailyRollups(ctx, mon.ID, "2026-01-01")
	must(t, err)
	if len(rollups) != 0 {
		t.Fatalf("expected all rollups pruned after 95 days, got %+v", rollups)
	}
}
