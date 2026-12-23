package disaster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Raw ingest writes an edge-events dataset: a backup with the cold archive must carry it.
func TestColdEdgeEventsArchiveRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := fixture(t)
	root := filepath.Join(f.dir, "archive", "orgs", "recovery")
	rel := filepath.Join("edge-events", "dt=2025-05-01", "part-0001.parquet")
	must(t, os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o700))
	payload := []byte("edge-payload")
	sum := sha256.Sum256(payload)
	must(t, os.WriteFile(filepath.Join(root, rel), payload, 0o600))
	manifest := fmt.Sprintf(`{"version":1,"org_id":%q,"org_slug":"recovery","partitions":[{"org_id":%q,"org_slug":"recovery","dataset":"edge-events","day_utc":"2025-05-01","part":"part-0001.parquet","size_bytes":%d,"sha256":%q,"local_present":true}],"pending_deletes":[{"dataset":"edge-events","day_utc":"2025-05-01","part":"part-0002.parquet"}]}`,
		f.org, f.org, len(payload), hex.EncodeToString(sum[:]))
	must(t, os.WriteFile(filepath.Join(root, "manifest.json"), []byte(manifest), 0o600))

	arch := filepath.Join(t.TempDir(), "cold.bdr")
	_, err := CreateWithOptions(ctx, f.dir, arch, f.key, "test", CreateOptions{IncludeColdArchive: true})
	must(t, err)
	dest := filepath.Join(t.TempDir(), "restored")
	_, err = Restore(ctx, arch, dest, f.key)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(dest, "archive", "orgs", "recovery", rel))
	must(t, err)
	if string(got) != string(payload) {
		t.Fatalf("restored payload = %q", got)
	}
}
