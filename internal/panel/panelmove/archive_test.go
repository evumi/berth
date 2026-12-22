package panelmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestColdArchiveIncrementalMoveCopy(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	bearer := "test-move-bearer-secret"
	sum := sha256.Sum256([]byte(bearer))
	if err := writeSidecar(srcDir, sidecar{
		ID:       "pm_test",
		Phase:    PhasePrepared,
		AuthHash: hex.EncodeToString(sum[:]),
	}); err != nil {
		t.Fatal(err)
	}

	partDir := filepath.Join(srcDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01")
	if err := os.MkdirAll(partDir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("cold-parquet-encrypted-bytes")
	pSum := sha256.Sum256(payload)
	if err := os.WriteFile(filepath.Join(partDir, "part-0001.parquet.berth"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	// Orphaned partition not listed in manifest.json must NEVER be served to the move target.
	if err := os.WriteFile(filepath.Join(partDir, "part-0099.parquet.berth"), []byte("orphaned-purged-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestJSON := fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"dataset":"waf-events","day_utc":"2025-11-01","part":"part-0001.parquet.berth","size_bytes":%d,"sha256":%q}]}`,
		len(payload), hex.EncodeToString(pSum[:]))
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json"), []byte(manifestJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Non-canonical files must never be exposed.
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "secret.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pre-seed a stale partition on destination (simulating prep standby before a purge/rewrite).
	staleDst := filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-10-01", "part-0001.parquet.berth")
	if err := os.MkdirAll(filepath.Dir(staleDst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleDst, []byte("stale-purged-on-source"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(Handler(srcDir, nil))
	defer srv.Close()

	// Unauthenticated request gets 404.
	if resp, err := http.Get(srv.URL + ArchivePath + "/index"); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("unauthenticated archive index = %d, want 404", resp.StatusCode)
		}
	}

	ctx := context.Background()
	n, err := SyncArchivesFromSource(ctx, srv.Client(), srv.URL, bearer, dstDir)
	if err != nil || n != 2 {
		t.Fatalf("first SyncArchivesFromSource = %d, err=%v", n, err)
	}
	// Second run skips already-identical SHA-256 files!
	n2, err := SyncArchivesFromSource(ctx, srv.Client(), srv.URL, bearer, dstDir)
	if err != nil || n2 != 0 {
		t.Fatalf("second SyncArchivesFromSource = %d, err=%v", n2, err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0001.parquet.berth"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("copied payload mismatch: %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0099.parquet.berth")); !os.IsNotExist(err) {
		t.Fatalf("orphaned unlisted source partition should not be copied")
	}
	if _, err := os.Stat(staleDst); !os.IsNotExist(err) {
		t.Fatalf("stale destination partition not present on source should be pruned")
	}
	if _, err := os.Stat(filepath.Join(dstDir, "archive", "orgs", "acme", "secret.txt")); !os.IsNotExist(err) {
		t.Fatalf("disallowed file should not be copied")
	}

	// Symlink at destination archive path must be rejected cleanly.
	symDst := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symDst, "archive", "orgs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symDst, "archive", "orgs", "acme")); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncArchivesFromSource(ctx, srv.Client(), srv.URL, bearer, symDst); err == nil {
		t.Fatal("expected SyncArchivesFromSource to reject symlink in destination archive tree")
	}
}

// A move retires the old machine, so every dataset's partitions have to be copied.
func TestColdArchiveMoveCopiesEdgeEvents(t *testing.T) {
	srcDir, dstDir, bearer := t.TempDir(), t.TempDir(), "test-move-bearer-secret"
	sum := sha256.Sum256([]byte(bearer))
	if err := writeSidecar(srcDir, sidecar{ID: "pm_test", Phase: PhasePrepared, AuthHash: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join("archive", "orgs", "acme", "edge-events", "dt=2025-11-01", "part-0001.parquet")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(srcDir, rel)), 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("edge-payload")
	pSum := sha256.Sum256(payload)
	if err := os.WriteFile(filepath.Join(srcDir, rel), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"partitions":[{"dataset":"edge-events","day_utc":"2025-11-01","part":"part-0001.parquet","size_bytes":%d,"sha256":%q}]}`,
		len(payload), hex.EncodeToString(pSum[:]))
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(srcDir, nil))
	defer srv.Close()
	if _, err := SyncArchivesFromSource(context.Background(), srv.Client(), srv.URL, bearer, dstDir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, rel))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("edge-events partition not copied: %q, %v", got, err)
	}
}

// The source lists a bounded number of files. A move that could not list them all must say so
// instead of reporting a complete copy and pruning the target to the partial list.
func TestColdArchiveMoveReportsTruncatedIndex(t *testing.T) {
	srcDir, dstDir, bearer := t.TempDir(), t.TempDir(), "test-move-bearer-secret"
	sum := sha256.Sum256([]byte(bearer))
	if err := writeSidecar(srcDir, sidecar{ID: "pm_test", Phase: PhasePrepared, AuthHash: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(srcDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	// The target already holds every file, as after an earlier pass, so nothing is transferred.
	dstDay := filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01")
	if err := os.MkdirAll(dstDay, 0o700); err != nil {
		t.Fatal(err)
	}
	empty := sha256.Sum256(nil)
	var parts []string
	for i := range maxArchiveIndexFiles + 1 {
		name := fmt.Sprintf("part-%06d.parquet", i)
		for _, dir := range []string{day, dstDay} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		parts = append(parts, fmt.Sprintf(`{"dataset":"waf-events","day_utc":"2025-11-01","part":%q,"size_bytes":0,"sha256":%q}`, name, hex.EncodeToString(empty[:])))
	}
	manifest := `{"partitions":[` + strings.Join(parts, ",") + `]}`
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	// Past the end of the truncated list.
	beyond := filepath.Join(dstDay, fmt.Sprintf("part-%06d.parquet", maxArchiveIndexFiles))
	srv := httptest.NewServer(Handler(srcDir, nil))
	defer srv.Close()
	if _, err := SyncArchivesFromSource(context.Background(), srv.Client(), srv.URL, bearer, dstDir); err == nil {
		t.Fatal("a truncated index was reported as a complete copy")
	}
	if _, err := os.Stat(beyond); err != nil {
		t.Fatalf("a file the source still has was pruned: %v", err)
	}
}

// A folder the source cannot read still exists there: the target must not delete its copy.
func TestColdArchiveUnreadableFolderIsNotPruned(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every folder")
	}
	srcDir, dstDir, bearer := t.TempDir(), t.TempDir(), "test-move-bearer-secret"
	sum := sha256.Sum256([]byte(bearer))
	if err := writeSidecar(srcDir, sidecar{ID: "pm_test", Phase: PhasePrepared, AuthHash: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatal(err)
	}
	empty := sha256.Sum256(nil)
	rel := filepath.Join("archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0001.parquet")
	for _, dir := range []string{srcDir, dstDir} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := fmt.Sprintf(`{"partitions":[{"dataset":"waf-events","day_utc":"2025-11-01","part":"part-0001.parquet","size_bytes":0,"sha256":%q}]}`, hex.EncodeToString(empty[:]))
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	day := filepath.Dir(filepath.Join(srcDir, rel))
	if err := os.Chmod(day, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(day, 0o700) })
	srv := httptest.NewServer(Handler(srcDir, nil))
	defer srv.Close()
	if _, err := SyncArchivesFromSource(context.Background(), srv.Client(), srv.URL, bearer, dstDir); err == nil {
		t.Error("a list with an unreadable folder was reported as a complete copy")
	}
	if _, err := os.Stat(filepath.Join(dstDir, rel)); err != nil {
		t.Errorf("a file the source still has was pruned: %v", err)
	}
}
