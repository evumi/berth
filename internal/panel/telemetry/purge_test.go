package telemetry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestDeleteServiceAndProjectDataPurgesHotActiveAndSealedWarmShards(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	day2025 := time.Date(2025, 11, 10, 10, 0, 0, 0, time.UTC)
	day2026 := time.Date(2026, 6, 10, 10, 0, 0, 0, time.UTC)
	today := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	seedSvc := func(prj, svc string, at time.Time, idSuffix string) {
		if err := st.MergeEdgeTraffic(ctx, "org_1", "acme", []core.EdgeTrafficBucket{{
			ServiceID: svc, EnvironmentID: "env_1", Hour: at, Requests: 100, Pages: 80, Bytes: 4096,
		}}); err != nil {
			t.Fatal(err)
		}
		if err := st.PutServiceMetrics(ctx, "org_1", "acme", []ServiceMetricSample{{
			InstanceID: "ins_" + svc, ServiceID: svc, EnvironmentID: "env_1", NodeID: "nod_1",
			At: at, CPUMilli: 200, MemoryMB: 256, NetRxBytes: 1000, NetTxBytes: 2000,
		}}); err != nil {
			t.Fatal(err)
		}
		if err := st.PutHTTPMetrics(ctx, "org_1", "acme", []store.HTTPMetric{{
			ServiceID: svc, EnvironmentID: "env_1", NodeID: "nod_1", Router: "r1",
			At: at, LastSample: at, Seconds: 60, Statuses: map[int]int64{200: 50},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := st.AddWAFEvents(ctx, "org_1", "acme", []core.WAFEvent{{
			ID: "waf_" + svc + "_" + idSuffix, OrgID: "org_1", ProjectID: prj, ServiceID: svc,
			EnvironmentID: "env_1", At: at, RequestID: "req_" + svc + "_" + idSuffix,
			Action: "block", Matches: []core.WAFMatch{{RuleID: 942100}},
		}}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 2025 (will be sealed 0400), 2026 (active warm), and today (hot-only).
	for _, ts := range []struct {
		t   time.Time
		tag string
	}{{day2025, "25"}, {day2026, "26"}, {today, "now"}} {
		seedSvc("prj_1", "svc_a", ts.t, ts.tag)
		seedSvc("prj_1", "svc_b", ts.t, ts.tag)
		seedSvc("prj_2", "svc_c", ts.t, ts.tag)
	}
	// Also seed a project-level WAF event (empty service_id) in prj_1 for 2025.
	if err := st.AddWAFEvents(ctx, "org_1", "acme", []core.WAFEvent{{
		ID: "waf_prj1_only", OrgID: "org_1", ProjectID: "prj_1", ServiceID: "",
		EnvironmentID: "env_1", At: day2025, RequestID: "req_prj1_only",
		Action: "log", Matches: []core.WAFMatch{{RuleID: 941100}},
	}}); err != nil {
		t.Fatal(err)
	}

	// Roll up into 2025 + 2026 warm shards and seal 2025 as 0400 read-only!
	if err := st.RollupEdgeTrafficDaily(ctx, "org_1", "acme", cur); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_1", "acme", cur); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupHTTPMetrics(ctx, "org_1", "acme", cur); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupWAFDaily(ctx, "org_1", "acme", cur); err != nil {
		t.Fatal(err)
	}
	sealed, err := st.SealPastYears(ctx, "org_1", "acme", cur)
	if err != nil || len(sealed) != 1 || sealed[0] != 2025 {
		t.Fatalf("SealPastYears = %v, %v", sealed, err)
	}

	// 1. Delete svc_a: hot + active warm 2026 + sealed 2025 rows for svc_a must ALL be gone.
	if err := st.DeleteServiceData(ctx, "org_1", "acme", "svc_a"); err != nil {
		t.Fatalf("DeleteServiceData(svc_a): %v", err)
	}

	// Verify 2025 shard stays sealed 0400 with no lingering -wal.
	shard2025 := filepath.Join(st.RootDir(), "orgs", "acme", YearFileName(2025))
	info, err := os.Stat(shard2025)
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("2025 shard perm after purge = %v (err=%v), want 0400", info.Mode().Perm(), err)
	}
	if _, err := os.Stat(shard2025 + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("2025 shard left -wal after purge: %v", err)
	}

	fromAll := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	toAll := cur.Add(24 * time.Hour)

	if got, err := st.EdgeTrafficHourly(ctx, "org_1", "acme", "svc_a", "env_1", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("svc_a hot edge traffic = %d err=%v, want 0", len(got), err)
	}
	if got, err := st.EdgeTrafficDaily(ctx, "org_1", "acme", "svc_a", "env_1", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("svc_a warm edge traffic = %d err=%v, want 0", len(got), err)
	}
	if got, err := st.ServiceMetrics1d(ctx, "org_1", "acme", "svc_a", "env_1", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("svc_a warm service metrics = %d err=%v, want 0", len(got), err)
	}
	if got, err := st.HTTPMetrics1d(ctx, "org_1", "acme", "svc_a", "env_1", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("svc_a warm http metrics = %d err=%v, want 0", len(got), err)
	}
	if got, err := st.WAFDailyTrend(ctx, "org_1", "acme", "prj_1", "svc_a", "env_1", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("svc_a warm waf trend = %d err=%v, want 0", len(got), err)
	}

	// Sibling svc_b (same project) and svc_c (other project) remain intact across 2025, 2026, and today!
	if got, err := st.EdgeTrafficDaily(ctx, "org_1", "acme", "svc_b", "env_1", fromAll, toAll); err != nil || len(got) != 3 {
		t.Fatalf("svc_b warm+today edge traffic = %d err=%v, want 3", len(got), err)
	}
	if got, err := st.ServiceMetrics1d(ctx, "org_1", "acme", "svc_c", "env_1", fromAll, toAll); err != nil || len(got) != 3 {
		t.Fatalf("svc_c warm+today service metrics = %d err=%v, want 3", len(got), err)
	}

	// 2. Delete project prj_1 (including svc_b and project-level WAF events).
	if err := st.DeleteProjectData(ctx, "org_1", "acme", "prj_1", []string{"svc_b"}); err != nil {
		t.Fatalf("DeleteProjectData(prj_1): %v", err)
	}
	if got, err := st.EdgeTrafficDaily(ctx, "org_1", "acme", "svc_b", "env_1", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("svc_b warm edge traffic after project delete = %d err=%v, want 0", len(got), err)
	}
	if got, err := st.WAFDailyTrend(ctx, "org_1", "acme", "prj_1", "", "", fromAll, toAll); err != nil || len(got) != 0 {
		t.Fatalf("prj_1 warm waf trend after project delete = %d err=%v, want 0", len(got), err)
	}
	// prj_2 / svc_c still untouched!
	if got, err := st.WAFDailyTrend(ctx, "org_1", "acme", "prj_2", "svc_c", "env_1", fromAll, toAll); err != nil || len(got) == 0 {
		t.Fatalf("prj_2 warm waf trend unexpectedly purged: %d err=%v", len(got), err)
	}
}
