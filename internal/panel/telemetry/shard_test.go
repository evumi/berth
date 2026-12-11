package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestSlugAndYearHelpers(t *testing.T) {
	for _, bad := range []string{"", "../etc", "a/b", "A", "-abc", "a_b", "foo..bar"} {
		if !errors.Is(ValidateOrgSlug(bad), ErrInvalidSlug) {
			t.Fatalf("expected ErrInvalidSlug for %q", bad)
		}
	}
	for _, good := range []string{"acme", "org-1", "a", "my-org-123"} {
		if err := ValidateOrgSlug(good); err != nil {
			t.Fatalf("valid slug %q rejected: %v", good, err)
		}
	}

	if y, ok := ParseYearFileName("stats-2026.db"); !ok || y != 2026 {
		t.Fatalf("ParseYearFileName failed: %d %v", y, ok)
	}
	for _, bad := range []string{"stats-26.db", "hot.db", "stats-2026.db-wal", "stats-abcd.db"} {
		if _, ok := ParseYearFileName(bad); ok {
			t.Fatalf("unexpected match for %q", bad)
		}
	}

	// 3-year retention (1095 days) on 2029-06-15 -> cutoff is 2026-06-15 -> 2025 and earlier expired, 2026..2029 retained.
	now := time.Date(2029, 6, 15, 12, 0, 0, 0, time.UTC)
	got := ExpiredYears([]int{2024, 2025, 2026, 2027, 2028, 2029}, now, 1095)
	if !reflect.DeepEqual(got, []int{2024, 2025}) {
		t.Fatalf("ExpiredYears(1095d) = %v, want [2024 2025]", got)
	}

	// SealableYears respects 24h grace on Jan 1.
	jan1Morning := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	if s := SealableYears([]int{2025, 2026, 2027}, jan1Morning, 24*time.Hour); !reflect.DeepEqual(s, []int{2025}) {
		t.Fatalf("SealableYears within grace = %v, want [2025]", s)
	}
	jan2 := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	if s := SealableYears([]int{2025, 2026, 2027}, jan2, 24*time.Hour); !reflect.DeepEqual(s, []int{2025, 2026}) {
		t.Fatalf("SealableYears after grace = %v, want [2025 2026]", s)
	}
}

func TestShardSealImmutableAndCrossTenantIsolation(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		MaxOpenOrgs: 4,
		IdleTTL:     time.Minute,
		SealGrace:   24 * time.Hour,
		Now:         func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Write a daily row into org-a's 2026 yearly shard.
	err = st.WithOrgYear(ctx, "org_a", "org-a", 2026, true, func(db *sql.DB) error {
		_, err := db.ExecContext(ctx, `INSERT INTO waf_daily_stats(project_id, service_id, environment_id, day_utc, action, rule_id, count)
			VALUES ('prj_1', 'svc_1', 'env_1', 1780272000, 'block', 942100, 42)`)
		return err
	})
	if err != nil {
		t.Fatalf("write 2026 shard: %v", err)
	}

	// Cross-tenant access to org-a's slug with org_b must fail with ErrOrgMismatch.
	err = st.WithOrgYear(ctx, "org_b", "org-a", 2026, false, func(db *sql.DB) error { return nil })
	if !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("cross-tenant read got %v, want ErrOrgMismatch", err)
	}
	if _, err := st.OrgUsage(ctx, "org_b", "org-a"); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("cross-tenant usage got %v, want ErrOrgMismatch", err)
	}

	// Advance into 2027 past seal grace and seal 2026.
	cur = time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC)
	sealed, err := st.SealPastYears(ctx, "org_a", "org-a", cur)
	if err != nil {
		t.Fatalf("SealPastYears: %v", err)
	}
	if !reflect.DeepEqual(sealed, []int{2026}) {
		t.Fatalf("sealed = %v, want [2026]", sealed)
	}

	// Verify file is 0400, has no WAL/SHM sidecars, and telemetry_meta.sealed == true.
	shardPath := filepath.Join(st.RootDir(), "orgs", "org-a", "stats-2026.db")
	info, err := os.Stat(shardPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("sealed perm = %o, want 0400", info.Mode().Perm())
	}
	if fileExists(shardPath+"-wal") || fileExists(shardPath+"-shm") {
		t.Fatalf("sealed shard should not retain WAL/SHM sidecars")
	}

	// Sealed shard rejects writable opens...
	err = st.WithOrgYear(ctx, "org_a", "org-a", 2026, true, func(db *sql.DB) error { return nil })
	if !errors.Is(err, ErrShardSealed) {
		t.Fatalf("writable open on sealed shard got %v, want ErrShardSealed", err)
	}

	// ...but serves read-only immutable queries accurately.
	var gotCount int64
	err = st.WithOrgYear(ctx, "org_a", "org-a", 2026, false, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count FROM waf_daily_stats WHERE rule_id = 942100`).Scan(&gotCount)
	})
	if err != nil || gotCount != 42 {
		t.Fatalf("read sealed shard = %d, err=%v", gotCount, err)
	}

	// Advance 4 years (2030-06-01): 2026 is expired under 1095d (3-year) retention and removed O(1).
	cur = time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	removed, err := st.ExpireOldYears(ctx, "org_a", "org-a", 1095, cur)
	if err != nil {
		t.Fatalf("ExpireOldYears: %v", err)
	}
	if !reflect.DeepEqual(removed, []int{2026}) {
		t.Fatalf("removed = %v, want [2026]", removed)
	}
	if fileExists(shardPath) {
		t.Fatalf("expired sealed shard still exists on disk")
	}
}

func TestStoreLRUEvictionIdleSweepAndDeleteOrg(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	cur := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		MaxOpenOrgs: 2,
		IdleTTL:     5 * time.Minute,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return cur
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, slug := range []string{"org-1", "org-2", "org-3"} {
		if err := st.WithOrgHot(ctx, "id_"+slug, slug, true, func(db *sql.DB) error { return nil }); err != nil {
			t.Fatalf("open %s: %v", slug, err)
		}
	}
	if n := st.OpenCount(); n != 2 {
		t.Fatalf("LRU OpenCount = %d, want 2", n)
	}

	// Reading an org with no files must not create directories or files.
	u, err := st.OrgUsage(ctx, "id_ghost", "org-ghost")
	if err != nil || u.TotalBytes != 0 {
		t.Fatalf("ghost usage = %+v, %v", u, err)
	}
	if _, err := os.Stat(filepath.Join(st.RootDir(), "orgs", "org-ghost")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OrgUsage created directory for missing org")
	}

	// Idle sweep closes everything after IdleTTL.
	mu.Lock()
	cur = cur.Add(6 * time.Minute)
	mu.Unlock()
	st.SweepIdle()
	if n := st.OpenCount(); n != 0 {
		t.Fatalf("OpenCount after SweepIdle = %d, want 0", n)
	}

	// DeleteOrg removes the org directory completely.
	if err := st.DeleteOrg(ctx, "org-1"); err != nil {
		t.Fatalf("DeleteOrg: %v", err)
	}
	if _, err := os.Stat(filepath.Join(st.RootDir(), "orgs", "org-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DeleteOrg left directory behind: %v", err)
	}
}

func TestSystemShardLifecycle(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.WithSystemYear(ctx, 2026, true, func(db *sql.DB) error {
		_, err := db.ExecContext(ctx, `INSERT INTO node_metrics_1d(node_id, day_utc, detailed, mem_total_mb, mem_used_mb_avg, mem_used_mb_max, sample_count)
			VALUES ('nod_1', 1777593600, 1, 4096, 1200, 1800, 1440)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	hotB, warmB, years, err := st.SystemUsage()
	if err != nil || hotB != 0 || warmB == 0 || !reflect.DeepEqual(years, []int{2026}) {
		t.Fatalf("SystemUsage = hot=%d warm=%d years=%v err=%v", hotB, warmB, years, err)
	}

	cur = time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	sealed, err := st.SealSystemPastYears(ctx, cur)
	if err != nil || !reflect.DeepEqual(sealed, []int{2026}) {
		t.Fatalf("SealSystemPastYears = %v, %v", sealed, err)
	}

	var maxMB int64
	if err := st.WithSystemYear(ctx, 2026, false, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT mem_used_mb_max FROM node_metrics_1d WHERE node_id = 'nod_1'`).Scan(&maxMB)
	}); err != nil || maxMB != 1800 {
		t.Fatalf("read sealed system shard = %d, %v", maxMB, err)
	}
}

func TestSealPastYearsRecoversInterruptedSeal(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.WithOrgYear(ctx, "org_1", "acme", 2026, true, func(db *sql.DB) error {
		if _, err := db.ExecContext(ctx, `INSERT INTO waf_daily_stats(project_id, service_id, environment_id, day_utc, action, rule_id, count)
			VALUES ('prj_1', 'svc_1', 'env_1', 1780272000, 'block', 0, 42)`); err != nil {
			return err
		}
		// Simulate crash right after UPDATE telemetry_meta SET sealed = 1 (before checkpoint/DELETE/chmod 0400).
		_, err := db.ExecContext(ctx, `UPDATE telemetry_meta SET sealed = 1`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	cur = time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	sealed, err := st.SealPastYears(ctx, "org_1", "acme", cur)
	if err != nil || !reflect.DeepEqual(sealed, []int{2026}) {
		t.Fatalf("SealPastYears recovery = %v, %v", sealed, err)
	}
	shardPath := filepath.Join(st.RootDir(), "orgs", "acme", YearFileName(2026))
	if _, err := os.Stat(shardPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected WAL removed after recovery, stat err = %v", err)
	}
	info, err := os.Stat(shardPath)
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("expected 0400 perms after recovery, got %v err=%v", info.Mode().Perm(), err)
	}
	var got int64
	if err := st.WithOrgYear(ctx, "org_1", "acme", 2026, false, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count FROM waf_daily_stats WHERE project_id = 'prj_1'`).Scan(&got)
	}); err != nil || got != 42 {
		t.Fatalf("read recovered sealed shard = %d, %v", got, err)
	}
}
