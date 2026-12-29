package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// A prune that stops half way must leave the pruned range recorded: rolling a partly deleted day
// up again would replace its totals with what is left.
func TestPruneRecordsRangeBeforeDeleting(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	s, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := now.Add(-400 * 24 * time.Hour)
	today := utcDayStart(now)

	for _, tc := range []struct {
		table, insert, watermark, pruned string
		prune                            func() error
	}{
		{"metrics_1m", `INSERT INTO metrics_1m(instance_id, at) VALUES ('ins_1', %[1]d000000000)`, "svc_metrics_1h", "svc_metrics_1m_pruned_before",
			func() error { return s.PruneServiceMetrics(ctx, "org_1", "acme", 7, 30, now) }},
		{"edge_traffic_hourly", `INSERT INTO edge_traffic_hourly(service_id, environment_id, hour_unix, visitor_hll) VALUES ('svc_1', 'env_1', %[1]d, x'')`, "edge_daily", "edge_daily_pruned_before",
			func() error { return s.PruneEdgeTraffic(ctx, "org_1", "acme", 30, now) }},
		{"waf_events", `INSERT INTO waf_events(id, project_id, environment_id, service_id, at, action, event) VALUES ('wev_1', 'prj_1', 'env_1', 'svc_1', %[1]d000000000, 'block', '{}')`, "waf_daily", "waf_daily_pruned_before",
			func() error {
				return s.PruneWAFEvents(ctx, "org_1", "acme", now.Add(-30*24*time.Hour), 0, false, now)
			}},
	} {
		t.Run(tc.table, func(t *testing.T) {
			hot := func(fn func(db *sql.DB) error) {
				t.Helper()
				if err := s.WithOrgHot(ctx, "org_1", "acme", true, fn); err != nil {
					t.Fatal(err)
				}
			}
			hot(func(db *sql.DB) error {
				if err := saveWatermark(ctx, db, tc.watermark, today, now); err != nil {
					return err
				}
				for _, q := range []string{fmt.Sprintf(tc.insert, old.Unix()),
					`CREATE TRIGGER stop_` + tc.table + ` BEFORE DELETE ON ` + tc.table + ` BEGIN SELECT RAISE(ABORT, 'stopped'); END`} {
					if _, err := db.Exec(q); err != nil {
						return fmt.Errorf("%s: %w", q, err)
					}
				}
				return nil
			})
			if err := tc.prune(); err == nil {
				t.Fatal("the prune was not interrupted")
			}
			hot(func(db *sql.DB) error {
				if got := loadWatermark(ctx, db, tc.pruned); got <= old.Unix() {
					t.Errorf("%s = %d, want the pruned range recorded", tc.pruned, got)
				}
				_, err := db.Exec(`DROP TRIGGER stop_` + tc.table)
				return err
			})
		})
	}
}

// Many organizations' shards are open at once, so each reader must stay small.
func TestShardReadersAreBounded(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.WithOrgHot(ctx, "org_1", "acme", true, func(*sql.DB) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.WithOrgHot(ctx, "org_1", "acme", false, func(db *sql.DB) error {
		var kib int
		if err := db.QueryRow(`PRAGMA cache_size`).Scan(&kib); err != nil {
			return err
		}
		if kib != -2000 || db.Stats().MaxOpenConnections != readerMaxOpen {
			t.Errorf("reader cache_size = %d, max connections = %d", kib, db.Stats().MaxOpenConnections)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
