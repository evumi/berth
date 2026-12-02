package buildwire

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTempUsageAndPruneTempDirs(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	oldTime := now.Add(-12 * time.Hour)
	newTime := now.Add(-1 * time.Hour)

	mk := func(name string, payload string, mod time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "f"), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	mk("berth-src-old", "12345", oldTime)
	mk("berth-static-old", "1234567", oldTime)
	mk("berth-plan-new", "123", newTime)
	mk("unrelated-old", "1234567890", oldTime)

	total, reclaim, n, err := TempUsage(dir, 6*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if total != 15 || reclaim != 12 || n != 2 {
		t.Fatalf("TempUsage = (%d, %d, %d), want (15, 12, 2)", total, reclaim, n)
	}

	removed, freed, err := PruneTempDirs(dir, 6*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 || freed != 12 {
		t.Fatalf("PruneTempDirs = (%d, %d), want (2, 12)", removed, freed)
	}
	if _, err := os.Stat(filepath.Join(dir, "berth-plan-new")); err != nil {
		t.Fatalf("fresh dir removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unrelated-old")); err != nil {
		t.Fatalf("unrelated dir removed: %v", err)
	}
}
