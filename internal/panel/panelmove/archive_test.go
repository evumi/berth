package panelmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	if err := os.WriteFile(filepath.Join(partDir, "part-0001.parquet.berth"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Non-canonical files must never be exposed.
	if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "secret.txt"), []byte("nope"), 0o600); err != nil {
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
