package coldarchive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"
	"github.com/parquet-go/parquet-go/format"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestPlainCacheBypassOverMaxEntriesAndMaxBytes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, _ := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)
	day := "2026-06-10"

	for i := 0; i < 6; i++ {
		ts := time.Date(2026, time.June, 10, i, 0, 0, 0, time.UTC)
		raw := encodeEdgeRows(t, []EdgeEventRow{
			{OrgID: "org_a", ServiceID: "svc_1", AtNS: ts.UnixNano(), RequestID: fmt.Sprintf("req_%d", i), Status: 200},
		})
		if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, day, raw); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Exceeding maxEntries bypasses plainCache completely so large scans never thrash .cache
	// or self-evict earlier partitions before DuckDB runs.
	coldMgr.plainCache.maxEntries = 3
	coldMgr.plainCache.maxBytes = defaultPlainCacheMaxBytes
	dst1 := filepath.Join(t.TempDir(), "over-entries")
	staged1, err := coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, day, day, 64<<20, dst1)
	if err != nil {
		t.Fatalf("StagePartitionsForQuery(>maxEntries): %v", err)
	}
	if staged1.PartitionCount != 6 || len(staged1.Files) != 6 || staged1.TotalRows != 6 {
		t.Fatalf("unexpected staged1: %+v", staged1)
	}
	for _, f := range staged1.Files {
		var rows int
		if err := readParquetRows[EdgeEventRow](f, func(EdgeEventRow) error { rows++; return nil }); err != nil || rows != 1 {
			t.Fatalf("staged file %s unreadable: rows=%d err=%v", f, rows, err)
		}
	}
	coldMgr.plainCache.mu.Lock()
	entriesAfterEntriesBypass := len(coldMgr.plainCache.entries)
	coldMgr.plainCache.mu.Unlock()
	if entriesAfterEntriesBypass != 0 {
		t.Fatalf("expected plainCache bypassed when len(slow) > maxEntries, got %d entries", entriesAfterEntriesBypass)
	}

	// 2. Exceeding maxBytes bypasses plainCache completely as well.
	coldMgr.plainCache.maxEntries = 64
	coldMgr.plainCache.maxBytes = 128 // smaller than plannedBytes of 6 encrypted partitions
	dst2 := filepath.Join(t.TempDir(), "over-bytes")
	staged2, err := coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, day, day, 64<<20, dst2)
	if err != nil {
		t.Fatalf("StagePartitionsForQuery(>maxBytes): %v", err)
	}
	if staged2.PartitionCount != 6 || len(staged2.Files) != 6 || staged2.TotalRows != 6 {
		t.Fatalf("unexpected staged2: %+v", staged2)
	}
	coldMgr.plainCache.mu.Lock()
	entriesAfterBytesBypass := len(coldMgr.plainCache.entries)
	coldMgr.plainCache.mu.Unlock()
	if entriesAfterBytesBypass != 0 {
		t.Fatalf("expected plainCache bypassed when plannedBytes > maxBytes, got %d entries", entriesAfterBytesBypass)
	}
}

func TestPlainCachePinnedLookupConcurrentEviction(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), ".cache")
	c := newPlainParquetCache(cacheDir, 1<<20, 2)
	payload := []byte("PAR1-pinned-test-payload-PAR1")

	k1 := plainCacheKey{orgID: "org_a", orgSlug: "acme", dataset: DatasetEdgeEvents, dayUTC: "2026-06-10", part: "part-0001.parquet.berth", sha256: strings.Repeat("a", 64)}
	k2 := plainCacheKey{orgID: "org_a", orgSlug: "acme", dataset: DatasetEdgeEvents, dayUTC: "2026-06-10", part: "part-0002.parquet.berth", sha256: strings.Repeat("b", 64)}
	k3 := plainCacheKey{orgID: "org_a", orgSlug: "acme", dataset: DatasetEdgeEvents, dayUTC: "2026-06-10", part: "part-0003.parquet.berth", sha256: strings.Repeat("c", 64)}

	fill := func(tmpPath string) error {
		return os.WriteFile(tmpPath, payload, 0o600)
	}

	// Pin k1 while concurrent LRU pressure (k2, k3) and evictOrg("acme") both fire.
	pinnedCh := make(chan string, 1)
	releaseCh := make(chan struct{})
	var openedFile *os.File
	done := make(chan error, 1)
	go func() {
		used, err := c.useOrFill(ctx, cacheDir, k1, fill, func(cachedPath string) error {
			pinnedCh <- cachedPath
			<-releaseCh
			// File MUST still exist on disk because entry is pinned!
			f, oerr := os.Open(cachedPath)
			if oerr != nil {
				return oerr
			}
			openedFile = f
			return nil
		})
		if err == nil && !used {
			err = errors.New("expected used=true")
		}
		done <- err
	}()

	cachedPath := <-pinnedCh

	// Fill k2 and k3 (exceeding maxEntries=2): LRU must skip pinned k1.
	for _, k := range []plainCacheKey{k2, k3} {
		if used, err := c.useOrFill(ctx, cacheDir, k, fill, func(string) error { return nil }); err != nil || !used {
			t.Fatalf("fill %s: used=%v err=%v", k.part, used, err)
		}
	}
	if _, err := os.Stat(cachedPath); err != nil {
		t.Fatalf("pinned k1 was evicted by LRU while still pinned: %v", err)
	}

	// Explicit org eviction while k1 is pinned must defer unlinking k1 until final unpin.
	c.evictOrg("acme")
	if _, err := os.Stat(cachedPath); err != nil {
		t.Fatalf("pinned k1 was unlinked before unpin: %v", err)
	}

	// Release pin: open inside callback succeeds, and unpin immediately removes the deferred file!
	close(releaseCh)
	if err := <-done; err != nil {
		t.Fatalf("pinned useOrFill failed under concurrent eviction: %v", err)
	}
	if openedFile == nil {
		t.Fatal("expected openedFile to be non-nil")
	}
	defer openedFile.Close()
	got, err := io.ReadAll(openedFile)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("opened fd read = %q err=%v, want %q", got, err, payload)
	}

	// After unpin, the evicted file and empty org cache dir must be completely removed.
	if _, err := os.Stat(cachedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected deferred-deleted file removed after unpin, stat err=%v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(cacheDir, "acme")); err == nil && len(entries) != 0 {
		t.Fatalf("expected zero files remaining in .cache/acme, got %d", len(entries))
	}
}

func TestColdArchiveStartupWipesCacheAndDeleteOrgLeavesZeroFiles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	dataDir, telMgr, _, coldMgr, _ := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)

	// 1. Seed leftover plaintext files in .cache, then construct a fresh Manager (simulating restart):
	// coldarchive.New MUST wipe <DataDir>/archive/.cache on startup.
	cacheRoot := filepath.Join(dataDir, "archive", ".cache")
	staleFile := filepath.Join(cacheRoot, "deleted-org", "stale.parquet")
	if err := os.MkdirAll(filepath.Dir(staleFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleFile, []byte("secret-plaintext"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = New(Config{DataDir: dataDir, Now: func() time.Time { return now }})
	if _, err := os.Stat(cacheRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected coldarchive.New to wipe .cache on startup, stat err=%v", err)
	}

	// 2. Populate .cache/<orgSlug> via encrypted lookup, then DeleteOrgCold must leave ZERO files.
	day := "2026-06-10"
	raw := encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_1", AtNS: now.UnixNano(), RequestID: "req_del_1", Status: 200},
	})
	if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, day, raw); err != nil {
		t.Fatal(err)
	}
	rows, err := coldMgr.LookupEdgeRequest(ctx, "org_a", "acme", day, "req_del_1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("LookupEdgeRequest = %+v err=%v", rows, err)
	}
	acmeCacheDir := filepath.Join(cacheRoot, "acme")
	entries, err := os.ReadDir(acmeCacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 cached file under .cache/acme, entries=%v err=%v", entries, err)
	}

	if err := coldMgr.DeleteOrgCold(ctx, "acme"); err != nil {
		t.Fatalf("DeleteOrgCold: %v", err)
	}
	var remaining []string
	_ = filepath.WalkDir(cacheRoot, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			remaining = append(remaining, path)
		}
		return nil
	})
	if len(remaining) != 0 {
		t.Fatalf("DeleteOrgCold left plaintext files in .cache: %v", remaining)
	}
	if _, err := os.Stat(acmeCacheDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .cache/acme directory removed, stat err=%v", err)
	}
}

func TestPlainCacheInflightFillVsEvictOrg(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), ".cache")
	c := newPlainParquetCache(cacheDir, 1<<20, 16)
	key := plainCacheKey{
		orgID: "org_a", orgSlug: "acme", dataset: DatasetEdgeEvents,
		dayUTC: "2026-06-10", part: "part-0001.parquet.berth", sha256: strings.Repeat("d", 64),
	}

	inFill := make(chan struct{})
	releaseFill := make(chan struct{})
	useCalled := atomic.Bool{}
	resCh := make(chan struct {
		used bool
		err  error
	}, 1)

	go func() {
		used, err := c.useOrFill(ctx, cacheDir, key, func(tmpPath string) error {
			close(inFill)
			<-releaseFill
			return os.WriteFile(tmpPath, []byte("PAR1-inflight-PAR1"), 0o600)
		}, func(string) error {
			useCalled.Store(true)
			return nil
		})
		resCh <- struct {
			used bool
			err  error
		}{used: used, err: err}
	}()

	<-inFill
	// Org is deleted while fill is in flight.
	c.evictOrg("acme")
	close(releaseFill)

	res := <-resCh
	if res.err != nil || res.used {
		t.Fatalf("expected evicted inflight fill to return (false, nil), got (%v, %v)", res.used, res.err)
	}
	if useCalled.Load() {
		t.Fatal("use callback must not run for evicted inflight fill")
	}
	c.mu.Lock()
	nEntries := len(c.entries)
	c.mu.Unlock()
	if nEntries != 0 {
		t.Fatalf("expected 0 cached entries after inflight evictOrg, got %d", nEntries)
	}
	var leftover []string
	_ = filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			leftover = append(leftover, path)
		}
		return nil
	})
	if len(leftover) != 0 {
		t.Fatalf("evicted inflight fill leaked files in .cache: %v", leftover)
	}
}

type failFirstPartRemote struct {
	*memRemote
	failKey  string
	failErr  error
	delay    time.Duration
	onFail   func()
	failOnce sync.Once
}

func (r *failFirstPartRemote) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == r.failKey {
		triggered := false
		r.failOnce.Do(func() {
			triggered = true
			if r.onFail != nil {
				r.onFail()
			}
		})
		if triggered {
			return nil, r.failErr
		}
	}
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return r.memRemote.Download(ctx, key)
}

func TestStagePartitionsPreservesRealWorkerErrorAndRetriesErrNotExist(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, baseRemote := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)

	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3Only
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		t.Fatal(err)
	}

	day := "2026-06-10"
	var parts []*core.ColdArchivePartition
	for i := 0; i < 4; i++ {
		raw := encodeEdgeRows(t, []EdgeEventRow{
			{OrgID: "org_a", ServiceID: "svc_1", AtNS: now.Add(time.Duration(i) * time.Second).UnixNano(), RequestID: fmt.Sprintf("r_%d", i), Status: 200},
		})
		p, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, day, raw)
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, p)
	}

	// 1. Real S3/IO error on a worker must NOT be masked by context.Canceled from cancelled siblings.
	realErr := errors.New("simulated s3 503 backend failure")
	fr := &failFirstPartRemote{
		memRemote: baseRemote,
		failKey:   parts[3].RemoteKey,
		failErr:   realErr,
		delay:     30 * time.Millisecond,
	}
	coldMgr.cfg.RemoteClient = func(_ core.TelemetryColdS3Config, _ telemetry.ColdS3Credentials) (Remote, error) {
		return fr, nil
	}
	dstFail := filepath.Join(t.TempDir(), "stage-fail")
	_, err = coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, day, day, 64<<20, dstFail)
	if !errors.Is(err, realErr) {
		t.Fatalf("expected root cause %v (not context.Canceled), got %v", realErr, err)
	}
	// Ensure no raw-*.parquet leftovers remain in dstFail.
	if entries, rerr := os.ReadDir(dstFail); rerr == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "raw-") {
				t.Fatalf("leftover worker temp file %s after failure", e.Name())
			}
		}
	}

	// 2. os.ErrNotExist on attempt 0 must trigger a clean retry on attempt 1.
	coldMgr.plainCache.evictOrg("acme")
	frRetry := &failFirstPartRemote{
		memRemote: baseRemote,
		failKey:   parts[1].RemoteKey,
		failErr:   fmt.Errorf("disappeared mid-stage: %w", os.ErrNotExist),
	}
	coldMgr.cfg.RemoteClient = func(_ core.TelemetryColdS3Config, _ telemetry.ColdS3Credentials) (Remote, error) {
		return frRetry, nil
	}
	dstOK := filepath.Join(t.TempDir(), "stage-retry")
	staged, err := coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, day, day, 64<<20, dstOK)
	if err != nil {
		t.Fatalf("expected retry on os.ErrNotExist to succeed, got %v", err)
	}
	if staged.PartitionCount != 4 || staged.TotalRows != 4 {
		t.Fatalf("unexpected staged after retry: %+v", staged)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestS3UploadFileSSEKMSAndCompositeChecksum(t *testing.T) {
	ctx := context.Background()
	payload := []byte("PAR1-cold-archive-s3-sse-kms-test-payload-PAR1")
	sum256 := sha256.Sum256(payload)
	sum256Hex := hex.EncodeToString(sum256[:])
	sum256B64 := base64.StdEncoding.EncodeToString(sum256[:])

	tmpFile := filepath.Join(t.TempDir(), "part-0001.parquet.berth")
	if err := os.WriteFile(tmpFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		mu            sync.Mutex
		respETag      string
		respSHA256    string
		sawContentMD5 bool
	)
	cli, err := minio.New("s3.example.test", &minio.Options{
		Creds:        credentials.NewStaticV4("AKIA_TEST_KMS", "SECRET_TEST_KMS", ""),
		Secure:       false,
		Region:       "us-east-1",
		BucketLookup: minio.BucketLookupPath,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
			}
			mu.Lock()
			etag := respETag
			shaHdr := respSHA256
			if r.Header.Get("Content-Md5") != "" {
				sawContentMD5 = true
			}
			mu.Unlock()
			hdr := make(http.Header)
			if etag != "" {
				hdr.Set("ETag", etag)
			}
			if shaHdr != "" {
				hdr.Set("x-amz-checksum-sha256", shaHdr)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Request:    r,
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}
	rem := &s3Remote{client: cli, bucket: "berth-cold"}

	// 1. SSE-KMS single-part upload: server returns a 32-hex ETag that does NOT equal plaintext MD5.
	mu.Lock()
	respETag = `"0123456789abcdef0123456789abcdef"`
	respSHA256 = ""
	sawContentMD5 = false
	mu.Unlock()
	if err := rem.UploadFile(ctx, "orgs/acme/edge-events/dt=2026-06-10/part-0001.parquet.berth", tmpFile, sum256Hex); err != nil {
		t.Fatalf("SSE-KMS non-MD5 ETag upload rejected: %v", err)
	}
	mu.Lock()
	md5Sent := sawContentMD5
	mu.Unlock()
	if !md5Sent {
		t.Fatal("expected Content-MD5 header to be sent with SendContentMd5=true")
	}

	// 2. Composite multipart ChecksumSHA256 ("<hash>-<N>") must be accepted without false mismatch.
	mu.Lock()
	respETag = `"abcdef0123456789abcdef0123456789-3"`
	respSHA256 = "deadbeef1234567890deadbeef1234567890deadbee=-3"
	mu.Unlock()
	if err := rem.UploadFile(ctx, "orgs/acme/edge-events/dt=2026-06-10/part-0002.parquet.berth", tmpFile, sum256Hex); err != nil {
		t.Fatalf("composite multipart ChecksumSHA256 upload rejected: %v", err)
	}

	// 3. Single-part matching ChecksumSHA256 succeeds.
	mu.Lock()
	respETag = `"fedcba9876543210fedcba9876543210"`
	respSHA256 = sum256B64
	mu.Unlock()
	if err := rem.UploadFile(ctx, "orgs/acme/edge-events/dt=2026-06-10/part-0003.parquet.berth", tmpFile, sum256Hex); err != nil {
		t.Fatalf("matching single-part ChecksumSHA256 rejected: %v", err)
	}

	// 4. Single-part mismatched ChecksumSHA256 (no "-") MUST fail.
	mu.Lock()
	respETag = `"fedcba9876543210fedcba9876543210"`
	respSHA256 = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	mu.Unlock()
	if err := rem.UploadFile(ctx, "orgs/acme/edge-events/dt=2026-06-10/part-0004.parquet.berth", tmpFile, sum256Hex); err == nil {
		t.Fatal("expected single-part ChecksumSHA256 mismatch to fail")
	}

	// Direct unit check on helper as well.
	if err := verifyUploadedChecksumSHA256("k", "abc123==-4", sum256B64); err != nil {
		t.Fatalf("composite checksum rejected: %v", err)
	}
	if err := verifyUploadedChecksumSHA256("k", "wrongbase64digest", sum256B64); err == nil {
		t.Fatal("non-composite mismatched checksum accepted")
	}
}

func TestVerifyParquetFooterOverflowAndSchemaMismatch(t *testing.T) {
	// 1. Signed int64 overflow in footer metadata must be rejected with core.ErrInvalid.
	overflowCols := &format.FileMetaData{
		RowGroups: []format.RowGroup{{
			TotalByteSize: 1024,
			Columns: []format.ColumnChunk{
				{MetaData: format.ColumnMetaData{TotalUncompressedSize: math.MaxInt64 - 10}},
				{MetaData: format.ColumnMetaData{TotalUncompressedSize: 100}},
			},
		}},
	}
	if err := validateParquetFooterDecompressedSize(overflowCols); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on int64 column sum overflow, got %v", err)
	}

	overflowRGs := &format.FileMetaData{
		RowGroups: []format.RowGroup{
			{TotalByteSize: maxDecompressedPartitionBytes - 10},
			{TotalByteSize: 100},
		},
	}
	if err := validateParquetFooterDecompressedSize(overflowRGs); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on row-group total overflow, got %v", err)
	}

	hugeRG := &format.FileMetaData{
		RowGroups: []format.RowGroup{
			{TotalByteSize: math.MaxInt64},
		},
	}
	if err := validateParquetFooterDecompressedSize(hugeRG); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on MaxInt64 row-group size, got %v", err)
	}

	// 2. Schema mismatches must be rejected with core.ErrInvalid before committing.
	ts := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC).UnixNano()
	day := "2026-06-10"

	// 2a. Missing columns (only org_id + at_ns present).
	type minimalRow struct {
		OrgID string `parquet:"org_id"`
		AtNS  int64  `parquet:"at_ns"`
	}
	var minBuf bytes.Buffer
	mw := parquet.NewGenericWriter[minimalRow](&minBuf, parquet.Compression(&zstd.Codec{}))
	if _, err := mw.Write([]minimalRow{{OrgID: "org_a", AtNS: ts}}); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := verifyParquetPayload(DatasetEdgeEvents, "org_a", day, minBuf.Bytes()); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for missing columns schema, got %v", err)
	}

	// 2b. Wrong physical type (status is string instead of int32).
	type wrongTypeEdge struct {
		OrgID         string `parquet:"org_id"`
		ServiceID     string `parquet:"service_id"`
		EnvironmentID string `parquet:"environment_id"`
		AtNS          int64  `parquet:"at_ns"`
		NodeID        string `parquet:"node_id"`
		RequestID     string `parquet:"request_id"`
		Host          string `parquet:"host"`
		Method        string `parquet:"method"`
		Path          string `parquet:"path"`
		RouteKey      string `parquet:"route_key"`
		Status        string `parquet:"status"` // wrong: should be int32
		Bytes         int64  `parquet:"bytes"`
		DurationUS    int64  `parquet:"duration_us"`
		TrafficClass  string `parquet:"traffic_class"`
		ReferrerHost  string `parquet:"referrer_host"`
		VisitorHash   string `parquet:"visitor_hash"`
	}
	var wtBuf bytes.Buffer
	wtw := parquet.NewGenericWriter[wrongTypeEdge](&wtBuf, parquet.Compression(&zstd.Codec{}))
	if _, err := wtw.Write([]wrongTypeEdge{{OrgID: "org_a", AtNS: ts, Status: "200"}}); err != nil {
		t.Fatal(err)
	}
	if err := wtw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := verifyParquetPayload(DatasetEdgeEvents, "org_a", day, wtBuf.Bytes()); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for physical type mismatch, got %v", err)
	}

	// 2c. Wrong optionality (optional service_id instead of required).
	type optionalFieldEdge struct {
		OrgID         string  `parquet:"org_id"`
		ServiceID     *string `parquet:"service_id,optional"`
		EnvironmentID string  `parquet:"environment_id"`
		AtNS          int64   `parquet:"at_ns"`
		NodeID        string  `parquet:"node_id"`
		RequestID     string  `parquet:"request_id"`
		Host          string  `parquet:"host"`
		Method        string  `parquet:"method"`
		Path          string  `parquet:"path"`
		RouteKey      string  `parquet:"route_key"`
		Status        int32   `parquet:"status"`
		Bytes         int64   `parquet:"bytes"`
		DurationUS    int64   `parquet:"duration_us"`
		TrafficClass  string  `parquet:"traffic_class"`
		ReferrerHost  string  `parquet:"referrer_host"`
		VisitorHash   string  `parquet:"visitor_hash"`
	}
	svc := "svc_1"
	var optBuf bytes.Buffer
	ow := parquet.NewGenericWriter[optionalFieldEdge](&optBuf, parquet.Compression(&zstd.Codec{}))
	if _, err := ow.Write([]optionalFieldEdge{{OrgID: "org_a", ServiceID: &svc, AtNS: ts, Status: 200}}); err != nil {
		t.Fatal(err)
	}
	if err := ow.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := verifyParquetPayload(DatasetEdgeEvents, "org_a", day, optBuf.Bytes()); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for optionality mismatch, got %v", err)
	}

	// 2d. Wrong dataset schema (WAFEventRow uploaded as edge-events).
	var wafBuf bytes.Buffer
	ww := parquet.NewGenericWriter[WAFEventRow](&wafBuf, parquet.Compression(&zstd.Codec{}))
	if _, err := ww.Write([]WAFEventRow{{OrgID: "org_a", ProjectID: "p1", EventID: "e1", AtNS: ts, Action: "block", Count: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := ww.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := verifyParquetPayload(DatasetEdgeEvents, "org_a", day, wafBuf.Bytes()); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid when WAF schema is uploaded as edge-events, got %v", err)
	}
}
