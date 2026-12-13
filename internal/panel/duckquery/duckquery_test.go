package duckquery

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeSettings struct {
	cfg core.TelemetryPlatform
}

func (f fakeSettings) Settings(context.Context) (core.TelemetryPlatform, error) {
	return f.cfg, nil
}

type fakeStager struct {
	files   []string
	err     error
	lastOrg string
	lastMax int64
}

func (f *fakeStager) StagePartitionsForQuery(_ context.Context, orgID, _ string, _ string, _, _ string, maxScanBytes int64, dstDir string) (coldarchive.StagedQueryPartitions, error) {
	f.lastOrg = orgID
	f.lastMax = maxScanBytes
	if f.err != nil {
		return coldarchive.StagedQueryPartitions{}, f.err
	}
	if len(f.files) == 0 {
		return coldarchive.StagedQueryPartitions{}, nil
	}
	out := make([]string, 0, len(f.files))
	for _, name := range f.files {
		p := filepath.Join(dstDir, name)
		if err := os.WriteFile(p, []byte("PAR1"), 0o600); err != nil {
			return coldarchive.StagedQueryPartitions{}, err
		}
		out = append(out, p)
	}
	return coldarchive.StagedQueryPartitions{
		Files:          out,
		PartitionCount: len(out),
		TotalBytes:     4096,
		TotalRows:      120,
	}, nil
}

func buildTarGz(t *testing.T, name string, content []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o755,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestBuildHardenedSQLSecurityAndEscaping(t *testing.T) {
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)

	// Reject SQL-injection attempts via group_by, dataset, bucket, NUL byte.
	badReqs := []QueryRequest{
		{Dataset: "edge-events; DROP TABLE x"},
		{Dataset: core.ColdDatasetEdgeEvents, Mode: ModeBreakdown, GroupBy: "host; SELECT * FROM '/etc/passwd'"},
		{Dataset: core.ColdDatasetEdgeEvents, Mode: ModeTimeseries, Bucket: "1h; DROP"},
		{Dataset: core.ColdDatasetEdgeEvents, Filters: QueryFilters{Host: "bad\x00host"}},
		{Dataset: core.ColdDatasetEdgeEvents, From: "2026-06-10", To: "2026-06-01"},
		{Dataset: core.ColdDatasetEdgeEvents, Limit: 99999},
	}
	for i, req := range badReqs {
		if _, err := normalizeQueryRequest(req, now); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("case %d: expected ErrInvalid, got %v", i, err)
		}
	}

	// Valid request with adversarial quote and LIKE wildcard characters is strictly escaped.
	nq, err := normalizeQueryRequest(QueryRequest{
		Dataset: core.ColdDatasetEdgeEvents,
		From:    "2026-06-01",
		To:      "2026-06-10",
		Mode:    ModeBreakdown,
		GroupBy: "route_key",
		Filters: QueryFilters{
			Host:       "evil' OR 1=1 --",
			PathPrefix: `/api/100%_test\path`,
			StatusCode: 500,
		},
		Limit: 25,
	}, now)
	if err != nil {
		t.Fatalf("normalizeQueryRequest: %v", err)
	}

	dcfg := core.DefaultTelemetryPlatform().DuckDBQuery
	sql, err := buildHardenedSQL("org_tenant_1", []string{"/tmp/q/data/p-00000.parquet"}, nq, dcfg, "/tmp/q/data", "/tmp/q/spill")
	if err != nil {
		t.Fatalf("buildHardenedSQL: %v", err)
	}

	// Hardening ordering check: allowed_directories before enable_external_access=false before lock_configuration=true.
	idxAllowed := strings.Index(sql, "SET allowed_directories = ['/tmp/q/data', '/tmp/q/spill'];")
	idxExtOff := strings.Index(sql, "SET enable_external_access = false;")
	idxLock := strings.Index(sql, "SET lock_configuration = true;")
	idxSelect := strings.Index(sql, "SELECT")
	if idxAllowed < 0 || idxExtOff <= idxAllowed || idxLock <= idxExtOff || idxSelect <= idxLock {
		t.Fatalf("unexpected hardening order in SQL:\n%s", sql)
	}
	if !strings.Contains(sql, "SET autoinstall_known_extensions = false;") || !strings.Contains(sql, "SET autoload_known_extensions = false;") {
		t.Fatalf("missing extension auto-load lockdown:\n%s", sql)
	}
	if !strings.Contains(sql, "org_id = 'org_tenant_1'") {
		t.Fatalf("missing mandatory org_id predicate:\n%s", sql)
	}
	if !strings.Contains(sql, "host = 'evil'' OR 1=1 --'") {
		t.Fatalf("host single quote was not properly escaped:\n%s", sql)
	}
	if !strings.Contains(sql, `path LIKE '/api/100\%\_test\\path%' ESCAPE '\'`) {
		t.Fatalf("LIKE prefix escaping incorrect:\n%s", sql)
	}

	// Many staged files (>32) MUST use a single glob inside allowedDir to avoid Linux MAX_ARG_STRLEN (E2BIG).
	many := make([]string, 100)
	for i := range many {
		many[i] = "/tmp/q/data/p-00000.parquet"
	}
	globSQL, err := buildHardenedSQL("org_tenant_1", many, nq, dcfg, "/tmp/q/data", "/tmp/q/spill")
	if err != nil {
		t.Fatalf("buildHardenedSQL(many): %v", err)
	}
	if !strings.Contains(globSQL, "read_parquet('/tmp/q/data/p-*.parquet', union_by_name=true)") {
		t.Fatalf("expected glob read_parquet for >32 files, got:\n%s", globSQL)
	}
}

func TestInstallBinarySHA256VerificationAndExtraction(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	binContent := []byte("#!/bin/sh\necho ok\n")
	archiveBytes, validSHA := buildTarGz(t, "./duckdb", binContent)

	// 1) Tampered archive MUST fail SHA-256 verification and leave nothing installed.
	tampered := append([]byte(nil), archiveBytes...)
	tampered[len(tampered)-1] ^= 0xff
	mgrBad := New(Config{
		DataDir:             dataDir,
		GOOS:                "linux",
		GOARCH:              "amd64",
		DisableSystemLookup: true,
		MirrorBaseURL:       "https://mirror.example.test/duckdb",
		AssetsOverride: map[string]releaseAsset{
			"linux/amd64": {Filename: "duckdb.tar.gz", SHA256: validSHA},
		},
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(tampered)),
				}, nil
			}),
		},
	})
	if _, err := mgrBad.Install(ctx); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}
	if mgrBad.Status().Installed {
		t.Fatalf("expected tampered install not to mark binary installed")
	}

	// 2) Non-HTTPS mirror MUST be rejected by default.
	mgrHTTP := New(Config{
		DataDir:             dataDir,
		GOOS:                "linux",
		GOARCH:              "amd64",
		DisableSystemLookup: true,
		MirrorBaseURL:       "http://insecure.example.test/duckdb",
		AssetsOverride: map[string]releaseAsset{
			"linux/amd64": {Filename: "duckdb.tar.gz", SHA256: validSHA},
		},
	})
	if _, err := mgrHTTP.Install(ctx); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for http mirror, got %v", err)
	}

	// 3) Valid archive succeeds and installs executable binary with Source="managed".
	mgrGood := New(Config{
		DataDir:             dataDir,
		GOOS:                "linux",
		GOARCH:              "amd64",
		DisableSystemLookup: true,
		MirrorBaseURL:       "https://mirror.example.test/duckdb",
		AssetsOverride: map[string]releaseAsset{
			"linux/amd64": {Filename: "duckdb.tar.gz", SHA256: validSHA},
		},
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != "https://mirror.example.test/duckdb/duckdb.tar.gz" {
					t.Errorf("unexpected download URL: %s", r.URL.String())
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(archiveBytes)),
				}, nil
			}),
		},
	})
	st, err := mgrGood.Install(ctx)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if !st.Installed || st.Source != "managed" || !strings.HasSuffix(st.Path, "/plugins/duckdb/"+DuckDBVersion+"/linux-amd64/duckdb") {
		t.Fatalf("unexpected BinaryStatus after install: %+v", st)
	}
	gotBytes, err := os.ReadFile(st.Path)
	if err != nil || !bytes.Equal(gotBytes, binContent) {
		t.Fatalf("extracted binary mismatch: err=%v len=%d", err, len(gotBytes))
	}

	// 4) Linux libc selection: glibc defaults to linux/amd64; musl selects linux/amd64-musl.
	muslFalse := false
	muslTrue := true
	stGlibc := New(Config{DataDir: dataDir, GOOS: "linux", GOARCH: "amd64", LinuxMusl: &muslFalse, DisableSystemLookup: true}).Status()
	stMusl := New(Config{DataDir: dataDir, GOOS: "linux", GOARCH: "amd64", LinuxMusl: &muslTrue, DisableSystemLookup: true}).Status()
	if !strings.HasSuffix(stGlibc.DownloadURL, "/duckdb-cli-linux-amd64.tar.gz") {
		t.Fatalf("expected glibc tarball for linux/amd64, got %s", stGlibc.DownloadURL)
	}
	if !strings.HasSuffix(stMusl.DownloadURL, "/duckdb-cli-linux-amd64-musl.tar.gz") {
		t.Fatalf("expected musl tarball for linux/amd64-musl, got %s", stMusl.DownloadURL)
	}
}

func TestQueryLifecycleIsolationAndInt64Precision(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	fakeBin := filepath.Join(dataDir, "fake-duckdb")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := core.DefaultTelemetryPlatform()
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.DuckDBQuery.Enabled = false

	stager := &fakeStager{files: []string{"p-00000.parquet"}}
	var capturedWorkDir string
	var capturedSQL string
	execCalls := 0

	mgr := New(Config{
		DataDir:             dataDir,
		BinaryPath:          fakeBin,
		DisableSystemLookup: true,
		Telemetry:           fakeSettings{cfg: cfg},
		Stager:              stager,
		Exec: func(_ context.Context, binPath, workDir, spillDir, sqlScript string) ([]byte, []byte, error) {
			execCalls++
			capturedWorkDir = workDir
			capturedSQL = sqlScript
			if binPath != fakeBin {
				t.Errorf("unexpected binPath: %s", binPath)
			}
			if _, err := os.Stat(spillDir); err != nil {
				t.Errorf("expected spillDir to exist: %v", err)
			}
			// Return a 64-bit Unix nanosecond timestamp that would lose precision as float64.
			return []byte(`[{"bucket_ns":1781000000123456789,"requests":42,"errors":1}]`), nil, nil
		},
	})

	// Disabled plugin must return ErrConflict without invoking DuckDB.
	if _, err := mgr.Query(ctx, "org_a", "acme", QueryRequest{Dataset: core.ColdDatasetEdgeEvents}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict when DuckDB disabled, got %v", err)
	}

	// Enable DuckDB and test empty-partitions fast path (no subprocess spawned).
	cfg.DuckDBQuery.Enabled = true
	mgr.cfg.Telemetry = fakeSettings{cfg: cfg}
	stager.files = nil
	emptyRes, err := mgr.Query(ctx, "org_a", "acme", QueryRequest{
		Dataset: core.ColdDatasetEdgeEvents,
		From:    "2026-06-01",
		To:      "2026-06-10",
		Mode:    ModeSummary,
	})
	if err != nil {
		t.Fatalf("empty Query failed: %v", err)
	}
	if execCalls != 0 || emptyRes.Partitions != 0 || len(emptyRes.Rows) != 0 {
		t.Fatalf("expected fast-path 0 exec calls on empty partitions, got calls=%d res=%+v", execCalls, emptyRes)
	}

	// Non-empty partitions run isolated subprocess, preserve exact int64 precision, and remove workDir afterward.
	stager.files = []string{"p-00000.parquet"}
	res, err := mgr.Query(ctx, "org_a", "acme", QueryRequest{
		Dataset: core.ColdDatasetEdgeEvents,
		From:    "2026-06-01",
		To:      "2026-06-10",
		Mode:    ModeTimeseries,
		Bucket:  "1h",
		Limit:   100,
	})
	if err != nil {
		t.Fatalf("Query failed: %v", err)
	}
	if execCalls != 1 || res.Partitions != 1 || len(res.Rows) != 1 {
		t.Fatalf("unexpected QueryResult: %+v", res)
	}
	if num, ok := res.Rows[0]["bucket_ns"].(json.Number); !ok || num.String() != "1781000000123456789" {
		t.Fatalf("expected exact int64 json.Number 1781000000123456789, got %#v", res.Rows[0]["bucket_ns"])
	}
	if !strings.Contains(capturedSQL, "org_id = 'org_a'") {
		t.Fatalf("missing org_id filter in executed SQL")
	}
	if _, err := os.Stat(capturedWorkDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ephemeral workDir %s to be deleted after query exit", capturedWorkDir)
	}
}
