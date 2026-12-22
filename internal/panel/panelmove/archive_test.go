package panelmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

type handlerRoundTripper struct {
	h http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func newInProcessClient(h http.Handler) *http.Client {
	return &http.Client{Transport: handlerRoundTripper{h: h}}
}

// Regression test: when the source archive index is truncated, SyncArchivesFromSource
// must fail BEFORE installing/overwriting destination manifest.json and without pruning
// any destination archive files.
func TestColdArchiveTruncatedIndexDoesNotOverwriteManifest(t *testing.T) {
	srcDir, dstDir, bearer := t.TempDir(), t.TempDir(), "test-move-bearer-secret"
	sum := sha256.Sum256([]byte(bearer))
	if err := writeSidecar(srcDir, sidecar{
		ID:       "pm_test",
		Phase:    PhasePrepared,
		AuthHash: hex.EncodeToString(sum[:]),
	}); err != nil {
		t.Fatal(err)
	}

	// Destination already has a consistent manifest.json and partition from an earlier sync.
	dstPartRel := filepath.Join("archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0001.parquet")
	dstPartPayload := []byte("existing-valid-part")
	dstPartSum := sha256.Sum256(dstPartPayload)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dstDir, dstPartRel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, dstPartRel), dstPartPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	dstManifestPath := filepath.Join(dstDir, "archive", "orgs", "acme", "manifest.json")
	dstManifest := fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"dataset":"waf-events","day_utc":"2025-11-01","part":"part-0001.parquet","size_bytes":%d,"sha256":%q}]}`,
		len(dstPartPayload), hex.EncodeToString(dstPartSum[:]))
	if err := os.WriteFile(dstManifestPath, []byte(dstManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	// Source serves a newer manifest.json claiming two partitions, while returning truncated=true
	// (simulating maxArchiveIndexFiles limit or an unreadable partition directory).
	srcManifest := `{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"dataset":"waf-events","day_utc":"2025-11-01","part":"part-0001.parquet"},{"dataset":"waf-events","day_utc":"2025-11-02","part":"part-0002.parquet"}]}`
	srcManifestSum := sha256.Sum256([]byte(srcManifest))
	manifestFetched := false
	fakeSource := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ArchivePath + "/index":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []ArchiveFileEntry{
					{
						Path:   "orgs/acme/manifest.json",
						Size:   int64(len(srcManifest)),
						SHA256: hex.EncodeToString(srcManifestSum[:]),
					},
				},
				"truncated": true,
			})
		case ArchivePath + "/file/orgs/acme/manifest.json":
			manifestFetched = true
			_, _ = w.Write([]byte(srcManifest))
		default:
			http.NotFound(w, r)
		}
	})

	_, err := SyncArchivesFromSource(context.Background(), newInProcessClient(fakeSource), "http://source.test", bearer, dstDir)
	if err == nil {
		t.Fatal("expected SyncArchivesFromSource to fail on truncated index")
	}
	if manifestFetched {
		t.Fatal("SyncArchivesFromSource fetched manifest.json even though idx.Truncated was true")
	}
	gotManifest, err := os.ReadFile(dstManifestPath)
	if err != nil || string(gotManifest) != dstManifest {
		t.Fatalf("destination manifest.json was overwritten: got %q, want %q (err=%v)", string(gotManifest), dstManifest, err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, dstPartRel)); err != nil {
		t.Fatalf("destination partition was pruned on truncated index: %v", err)
	}

	// Also verify end-to-end with real serveArchive when an org's day folder is unreadable.
	if os.Getuid() != 0 {
		srcPartDir := filepath.Join(srcDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-02")
		if err := os.MkdirAll(srcPartDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json"), []byte(srcManifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(srcPartDir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(srcPartDir, 0o700) })

		client := newInProcessClient(Handler(srcDir, nil))
		if _, err := SyncArchivesFromSource(context.Background(), client, "http://source.test", bearer, dstDir); err == nil {
			t.Fatal("expected SyncArchivesFromSource to fail when source subfolder is unreadable")
		}
		gotManifest, err = os.ReadFile(dstManifestPath)
		if err != nil || string(gotManifest) != dstManifest {
			t.Fatalf("destination manifest.json was overwritten on unreadable source folder: got %q, want %q (err=%v)", string(gotManifest), dstManifest, err)
		}
		if _, err := os.Stat(filepath.Join(dstDir, dstPartRel)); err != nil {
			t.Fatalf("destination partition was pruned on unreadable source folder: %v", err)
		}
	}
}

// Regression test: when os.Lstat(archRoot) fails with a non-ErrNotExist error or archRoot is
// unreadable/invalid, serveArchive must return HTTP 500 (never an empty 200 index) so the
// move target fails instead of wiping its pre-copied cold archives.
func TestColdArchiveServeArchiveErrorRootDoesNotWipeTarget(t *testing.T) {
	dstDir := t.TempDir()
	dstPartRel := filepath.Join("archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0001.parquet")
	dstManifestRel := filepath.Join("archive", "orgs", "acme", "manifest.json")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dstDir, dstPartRel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, dstPartRel), []byte("precious-cold-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, dstManifestRel), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	assertDestIntact := func(t *testing.T, label string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(dstDir, dstPartRel)); err != nil {
			t.Fatalf("%s: destination partition was wiped: %v", label, err)
		}
		if _, err := os.Stat(filepath.Join(dstDir, dstManifestRel)); err != nil {
			t.Fatalf("%s: destination manifest was wiped: %v", label, err)
		}
	}

	// Case 1: os.Lstat(archRoot) fails with ENOTDIR (dataDir is a regular file, works even as root).
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	directHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, ArchivePath)
		serveArchive(w, r, notADir, rest)
	})
	rec := httptest.NewRecorder()
	serveArchive(rec, httptest.NewRequest(http.MethodGet, ArchivePath+"/index", nil), notADir, "/index")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("ENOTDIR archRoot status = %d, want 500 (body=%q)", rec.Code, rec.Body.String())
	}
	if _, err := SyncArchivesFromSource(context.Background(), newInProcessClient(directHandler), "http://source.test", "tok", dstDir); err == nil {
		t.Fatal("expected SyncArchivesFromSource to fail on HTTP 500 from ENOTDIR archRoot")
	}
	assertDestIntact(t, "ENOTDIR")

	// Case 2: archRoot exists as a regular file instead of a directory.
	srcFileRoot := t.TempDir()
	bearer := "test-move-bearer-secret"
	sum := sha256.Sum256([]byte(bearer))
	if err := writeSidecar(srcFileRoot, sidecar{ID: "pm_test", Phase: PhasePrepared, AuthHash: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcFileRoot, "archive"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncArchivesFromSource(context.Background(), newInProcessClient(Handler(srcFileRoot, nil)), "http://source.test", bearer, dstDir); err == nil {
		t.Fatal("expected SyncArchivesFromSource to fail when archRoot is a regular file")
	}
	assertDestIntact(t, "regular-file-archRoot")

	if os.Getuid() == 0 {
		return
	}

	// Case 3: os.Lstat(archRoot) fails with EACCES (parent dataDir has mode 0000).
	noPermParent := filepath.Join(t.TempDir(), "no-access")
	if err := os.MkdirAll(filepath.Join(noPermParent, "archive"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(noPermParent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noPermParent, 0o700) })
	rec = httptest.NewRecorder()
	serveArchive(rec, httptest.NewRequest(http.MethodGet, ArchivePath+"/index", nil), noPermParent, "/index")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("EACCES os.Lstat(archRoot) status = %d, want 500 (body=%q)", rec.Code, rec.Body.String())
	}

	// Case 4: archRoot itself has mode 0000 (WalkDir cannot read archRoot).
	srcNoRead := t.TempDir()
	if err := writeSidecar(srcNoRead, sidecar{ID: "pm_test", Phase: PhasePrepared, AuthHash: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatal(err)
	}
	archDir := filepath.Join(srcNoRead, "archive")
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(archDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(archDir, 0o700) })
	if _, err := SyncArchivesFromSource(context.Background(), newInProcessClient(Handler(srcNoRead, nil)), "http://source.test", bearer, dstDir); err == nil {
		t.Fatal("expected SyncArchivesFromSource to fail when archRoot is unreadable (0000)")
	}
	assertDestIntact(t, "unreadable-archRoot")
}

// In-process verification of normal archive sync, stale reconciliation, and corrupt source
// manifest handling (sets truncated=true and preserves destination manifest/partitions).
func TestColdArchiveInProcessSyncAndCorruptManifest(t *testing.T) {
	srcDir, dstDir, bearer := t.TempDir(), t.TempDir(), "test-move-bearer-secret"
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
	payload := []byte("cold-parquet-bytes")
	pSum := sha256.Sum256(payload)
	if err := os.WriteFile(filepath.Join(partDir, "part-0001.parquet.berth"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partDir, "part-0099.parquet.berth"), []byte("unlisted-orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestJSON := fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"dataset":"waf-events","day_utc":"2025-11-01","part":"part-0001.parquet.berth","size_bytes":%d,"sha256":%q}]}`,
		len(payload), hex.EncodeToString(pSum[:]))
	srcManifestPath := filepath.Join(srcDir, "archive", "orgs", "acme", "manifest.json")
	if err := os.WriteFile(srcManifestPath, []byte(manifestJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	staleDst := filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-10-01", "part-0001.parquet.berth")
	if err := os.MkdirAll(filepath.Dir(staleDst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleDst, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	client := newInProcessClient(Handler(srcDir, nil))
	ctx := context.Background()
	n, err := SyncArchivesFromSource(ctx, client, "http://source.test", bearer, dstDir)
	if err != nil || n != 2 {
		t.Fatalf("first sync = %d, err=%v (want 2, nil)", n, err)
	}
	n2, err := SyncArchivesFromSource(ctx, client, "http://source.test", bearer, dstDir)
	if err != nil || n2 != 0 {
		t.Fatalf("second sync = %d, err=%v (want 0, nil)", n2, err)
	}
	if _, err := os.Stat(staleDst); !os.IsNotExist(err) {
		t.Fatalf("stale destination partition was not pruned")
	}
	if _, err := os.Stat(filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0099.parquet.berth")); !os.IsNotExist(err) {
		t.Fatalf("unlisted orphan partition should not have been copied")
	}

	// Corrupt source manifest.json: loadOrgManifestIndex must mark truncated=true so target's
	// valid manifest.json and partition are neither overwritten nor pruned.
	if err := os.WriteFile(srcManifestPath, []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncArchivesFromSource(ctx, client, "http://source.test", bearer, dstDir); err == nil {
		t.Fatal("expected SyncArchivesFromSource to fail when source manifest.json is corrupt")
	}
	dstManifest, err := os.ReadFile(filepath.Join(dstDir, "archive", "orgs", "acme", "manifest.json"))
	if err != nil || string(dstManifest) != manifestJSON {
		t.Fatalf("corrupt source manifest overwrote destination manifest: got %q err=%v", string(dstManifest), err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "archive", "orgs", "acme", "waf-events", "dt=2025-11-01", "part-0001.parquet.berth")); err != nil {
		t.Fatalf("destination partition was pruned when source manifest was corrupt: %v", err)
	}
}
