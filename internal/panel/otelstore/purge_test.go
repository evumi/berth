package otelstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestDeleteServiceAndProjectDataPurgesHotAndSealedWarmShards(t *testing.T) {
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

	ingestSvc := func(batchID, prj, svc, traceID string, at time.Time) {
		if _, err := st.IngestBatch(ctx, "org_1", "acme", batchID, []otelwire.REDBucket{{
			OrgID: "org_1", ServiceID: svc, EnvironmentID: "env_1", BucketUnix: at.Unix(),
			Operation: "GET /items", Requests: 25, Errors: 2, DurationSumUS: 25000, Hist: histFromUS(1000),
		}}, []otelwire.TraceBundle{{
			OrgID: "org_1", OrgSlug: "acme", ProjectID: prj, TraceID: traceID, ServiceID: svc, EnvironmentID: "env_1",
			RootSpanName: "GET /items", Status: "error", StartedAtNS: at.UnixNano(), DurationUS: 5000,
			SpanCount: 1, ErrorSpanCount: 1, ErrorType: "BoomErr", ErrorMessage: "failed",
			Spans: []otelwire.SpanWire{{
				SpanID: "1111111111111111", ProjectID: prj, ServiceID: svc, EnvironmentID: "env_1",
				Name: "GET /items", Kind: "server", StartUnixNS: at.UnixNano(), DurationUS: 5000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: at.UnixNano(),
					Attributes: map[string]string{
						"exception.type":    "BoomErr",
						"exception.message": "boom " + svc,
					},
				}},
			}},
		}}, at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	ingestSvc("b1", "prj_1", "svc_a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", day2025)
	ingestSvc("b2", "prj_1", "svc_b", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", day2025)
	ingestSvc("b3", "prj_1", "svc_a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa02", day2026)
	ingestSvc("b4", "prj_2", "svc_c", "cccccccccccccccccccccccccccccccc", day2026)

	// Roll up into 2025 (sealed 0400) + 2026 (active warm) shards.
	if err := st.RollupWarm(ctx, "org_1", "acme", cur); err != nil {
		t.Fatal(err)
	}
	shard2025 := filepath.Join(st.orgDir("acme"), telemetry.YearFileName(2025))
	info, err := os.Stat(shard2025)
	if err != nil {
		t.Fatalf("expected 2025 otel shard sealed 0400, stat err=%v", err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("expected 2025 otel shard sealed 0400, got %v", info.Mode().Perm())
	}

	// Confirm error issues exist before delete.
	beforeIssues, err := st.QueryErrors(ctx, "org_1", "acme", ErrorFilter{ServiceID: "svc_a", Status: "all"})
	if err != nil || len(beforeIssues.Items) == 0 {
		t.Fatalf("expected error issues for svc_a before delete, got %+v err=%v", beforeIssues, err)
	}

	// Delete svc_a across hot traces.db, metrics.db, active 2026 warm, and sealed 2025 warm!
	if err := st.DeleteServiceData(ctx, "org_1", "acme", "svc_a"); err != nil {
		t.Fatalf("DeleteServiceData(svc_a): %v", err)
	}

	info, err = os.Stat(shard2025)
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("2025 otel shard perm after purge = %v err=%v, want 0400", info.Mode().Perm(), err)
	}
	if _, err := os.Stat(shard2025 + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("2025 otel shard left -wal after purge: %v", err)
	}

	fromAll := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	toAll := cur.Add(24 * time.Hour)

	redA, err := st.QueryRED(ctx, "org_1", "acme", "svc_a", "env_1", fromAll, toAll)
	if err != nil || redA.TotalRequests != 0 {
		t.Fatalf("svc_a RED after delete = %d err=%v, want 0", redA.TotalRequests, err)
	}
	tracesA, err := st.QueryTraces(ctx, "org_1", "acme", TraceFilter{ServiceID: "svc_a", From: fromAll, To: toAll})
	if err != nil || len(tracesA) != 0 {
		t.Fatalf("svc_a traces after delete = %d err=%v, want 0", len(tracesA), err)
	}
	issuesA, err := st.QueryErrors(ctx, "org_1", "acme", ErrorFilter{ServiceID: "svc_a", Status: "all"})
	if err != nil || len(issuesA.Items) != 0 {
		t.Fatalf("svc_a error issues after delete = %d err=%v, want 0", len(issuesA.Items), err)
	}

	// Sibling svc_b in 2025 sealed shard and svc_c in 2026 active shard remain intact!
	redB, err := st.QueryRED(ctx, "org_1", "acme", "svc_b", "env_1", fromAll, toAll)
	if err != nil || redB.TotalRequests != 25 {
		t.Fatalf("svc_b RED after svc_a delete = %d err=%v, want 25", redB.TotalRequests, err)
	}
	redC, err := st.QueryRED(ctx, "org_1", "acme", "svc_c", "env_1", fromAll, toAll)
	if err != nil || redC.TotalRequests != 25 {
		t.Fatalf("svc_c RED after svc_a delete = %d err=%v, want 25", redC.TotalRequests, err)
	}

	// Delete entire project prj_1 (wiping svc_b too, leaving prj_2/svc_c intact).
	if err := st.DeleteProjectData(ctx, "org_1", "acme", "prj_1", []string{"svc_b"}); err != nil {
		t.Fatalf("DeleteProjectData(prj_1): %v", err)
	}
	redB2, err := st.QueryRED(ctx, "org_1", "acme", "svc_b", "env_1", fromAll, toAll)
	if err != nil || redB2.TotalRequests != 0 {
		t.Fatalf("svc_b RED after project delete = %d err=%v, want 0", redB2.TotalRequests, err)
	}
	redC2, err := st.QueryRED(ctx, "org_1", "acme", "svc_c", "env_1", fromAll, toAll)
	if err != nil || redC2.TotalRequests != 25 {
		t.Fatalf("svc_c RED after prj_1 delete = %d err=%v, want 25", redC2.TotalRequests, err)
	}
}
