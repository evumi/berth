package duckquery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
)

const (
	defaultMaxConcurrentQueries = 4
	maxDuckStdoutBytes          = 16 << 20 // 16 MiB cap so berth-panel stays well under GOMEMLIMIT
	maxDuckStderrBytes          = 64 << 10 // 64 KiB cap for sanitized diagnostics
)

// PartitionStager prepares verified, decrypted, purge-scrubbed Parquet partitions for a single org.
type PartitionStager interface {
	StagePartitionsForQuery(ctx context.Context, orgID, orgSlug, dataset, fromDay, toDay string, maxScanBytes int64, dstDir string) (coldarchive.StagedQueryPartitions, error)
}

// rangePartitionStager is optionally implemented by PartitionStager implementations that support
// sub-day MinTime/MaxTime partition pruning in addition to day-level filtering.
type rangePartitionStager interface {
	StagePartitionsForRange(ctx context.Context, orgID, orgSlug, dataset string, from, to time.Time, maxScanBytes int64, dstDir string) (coldarchive.StagedQueryPartitions, error)
}

// SettingsProvider returns the live platform telemetry settings.
type SettingsProvider interface {
	Settings(ctx context.Context) (core.TelemetryPlatform, error)
}

// ExecFunc invokes the isolated DuckDB binary for a single hardened SQL script.
type ExecFunc func(ctx context.Context, binPath, workDir, spillDir, sqlScript string) (stdout []byte, stderr []byte, err error)

// Config configures a duckquery Manager.
type Config struct {
	DataDir             string
	BinaryPath          string // optional operator override (--duckdb-bin / BERTH_DUCKDB_BIN)
	MirrorBaseURL       string // optional HTTPS mirror prefix (BERTH_DUCKDB_MIRROR)
	AllowHTTPMirror     bool   // test-only override for httptest servers
	DisableSystemLookup bool   // test-only override to ignore system PATH
	GOOS                string
	GOARCH              string
	LinuxMusl           *bool // optional override for Linux libc detection in tests
	AssetsOverride      map[string]releaseAsset
	MaxConcurrent       int
	HTTPClient          *http.Client
	Telemetry           SettingsProvider
	Stager              PartitionStager
	Exec                ExecFunc
	Now                 func() time.Time
	Log                 *slog.Logger
}

// Manager coordinates binary lifecycle and isolated on-demand DuckDB queries.
type Manager struct {
	cfg       Config
	sem       chan struct{}
	installMu sync.Mutex
}

// New creates a duckquery Manager. No DuckDB process is spawned until Query is called.
func New(cfg Config) *Manager {
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultMaxConcurrentQueries
	}
	if cfg.Exec == nil {
		cfg.Exec = defaultExecDuckDB
	}
	m := &Manager{
		cfg: cfg,
		sem: make(chan struct{}, cfg.MaxConcurrent),
	}
	// Clean up any orphaned per-query plaintext staging dirs left behind by a prior SIGKILL/OOM.
	if cfg.DataDir != "" {
		_ = os.RemoveAll(filepath.Join(cfg.DataDir, "archive", ".ducktmp"))
	}
	return m
}

// Query executes a strictly typed, org-scoped analytical query against cold Parquet archives
// using an ephemeral isolated DuckDB subprocess that exits immediately after returning results.
func (m *Manager) Query(ctx context.Context, orgID, orgSlug string, req QueryRequest) (*QueryResult, error) {
	if strings.TrimSpace(orgID) == "" || strings.TrimSpace(orgSlug) == "" {
		return nil, fmt.Errorf("org_id and org_slug are required: %w", core.ErrInvalid)
	}
	if m.cfg.Stager == nil {
		return nil, fmt.Errorf("cold archive partition stager is unavailable: %w", core.ErrConflict)
	}

	platformCfg := core.DefaultTelemetryPlatform()
	if m.cfg.Telemetry != nil {
		var err error
		platformCfg, err = m.cfg.Telemetry.Settings(ctx)
		if err != nil {
			return nil, err
		}
	}
	dcfg := platformCfg.DuckDBQuery
	if !dcfg.Enabled {
		return nil, fmt.Errorf("DuckDB query plugin is disabled in platform telemetry settings: %w", core.ErrConflict)
	}
	if platformCfg.ColdArchive.Mode == core.ColdArchiveModeOff {
		return nil, fmt.Errorf("cold archive storage is disabled: %w", core.ErrConflict)
	}

	st := m.Status()
	if !st.Installed || st.Path == "" {
		return nil, fmt.Errorf("DuckDB plugin binary is not installed; install it in Platform Settings or pass --duckdb-bin: %w", core.ErrConflict)
	}

	now := m.cfg.Now().UTC()
	nq, err := normalizeQueryRequest(req, now)
	if err != nil {
		return nil, err
	}

	// Bound concurrent queries so burst OLAP requests cannot exhaust host memory or CPU.
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	timeout := time.Duration(dcfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(core.DuckDBDefaultTimeoutSec) * time.Second
	}
	qctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	tmpBase := filepath.Join(m.cfg.DataDir, "archive", ".ducktmp")
	if err := os.MkdirAll(tmpBase, 0o700); err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp(tmpBase, "q-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o700); err != nil {
		return nil, err
	}
	dataDir := filepath.Join(workDir, "data")
	spillDir := filepath.Join(workDir, "spill")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(spillDir, 0o700); err != nil {
		return nil, err
	}

	maxScanBytes := int64(dcfg.MaxScanMB) << 20
	var staged coldarchive.StagedQueryPartitions
	if rs, ok := m.cfg.Stager.(rangePartitionStager); ok {
		staged, err = rs.StagePartitionsForRange(qctx, orgID, orgSlug, nq.Dataset, nq.From, nq.To, maxScanBytes, dataDir)
	} else {
		staged, err = m.cfg.Stager.StagePartitionsForQuery(qctx, orgID, orgSlug, nq.Dataset, nq.FromDay, nq.ToDay, maxScanBytes, dataDir)
	}
	if err != nil {
		return nil, err
	}

	res := &QueryResult{
		Dataset:       nq.Dataset,
		Mode:          nq.Mode,
		From:          nq.From,
		To:            nq.To,
		BucketSeconds: nq.BucketSec,
		GroupBy:       nq.GroupBy,
		Partitions:    staged.PartitionCount,
		BytesScanned:  staged.TotalBytes,
		RowsScanned:   staged.TotalRows,
		Rows:          []map[string]any{},
	}
	if staged.PartitionCount == 0 || len(staged.Files) == 0 {
		res.ExecutionMS = time.Since(start).Milliseconds()
		return res, nil
	}

	sqlScript, err := buildHardenedSQL(orgID, staged.Files, nq, dcfg, dataDir, spillDir)
	if err != nil {
		return nil, err
	}

	stdout, stderr, execErr := m.cfg.Exec(qctx, st.Path, workDir, spillDir, sqlScript)
	res.ExecutionMS = time.Since(start).Milliseconds()
	if execErr != nil {
		if errors.Is(qctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("DuckDB query timed out after %ds; narrow the date range or filters: %w", dcfg.TimeoutSeconds, core.ErrConflict)
		}
		errMsg := sanitizeDuckStderr(stderr, m.cfg.DataDir, workDir)
		m.cfg.Log.Warn("duckdb query failed", "org", orgSlug, "dataset", nq.Dataset, "mode", nq.Mode, "err", execErr, "stderr", errMsg)
		return nil, fmt.Errorf("DuckDB query failed: %s", errMsg)
	}

	rows, err := decodeDuckJSON(stdout)
	if err != nil {
		return nil, fmt.Errorf("parse DuckDB JSON output: %w", err)
	}
	res.Rows = rows
	if (nq.Mode == ModeRows || nq.Mode == ModeBreakdown || nq.Mode == ModeTimeseries) && len(rows) >= nq.Limit {
		res.Truncated = true
	}
	return res, nil
}

func defaultExecDuckDB(ctx context.Context, binPath, workDir, spillDir, sqlScript string) ([]byte, []byte, error) {
	// Argv-only execution (Hard Rule 1): never construct a shell string.
	// Transient in-memory DB + -batch -no-stdin -json; all security lock-down happens via SET statements
	// before the SELECT query, and HOME=workDir prevents reading any host ~/.duckdbrc.
	cmd := exec.CommandContext(ctx, binPath, "-batch", "-no-stdin", "-json", "-c", sqlScript)
	cmd.Dir = workDir
	cmd.Env = []string{
		"HOME=" + workDir,
		"TMPDIR=" + spillDir,
		"LC_ALL=C",
		"LANG=C",
		"PATH=/usr/bin:/bin",
	}
	configureIsolatedCmd(cmd)

	stdout := &cappedBuffer{max: maxDuckStdoutBytes}
	stderr := &cappedBuffer{max: maxDuckStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if stdout.overflow {
		return nil, stderr.Bytes(), fmt.Errorf("query result exceeded %d MiB output cap; lower limit or use summary/breakdown mode: %w", maxDuckStdoutBytes>>20, core.ErrInvalid)
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	rem := c.max - c.buf.Len()
	if rem <= 0 {
		c.overflow = true
		return len(p), nil
	}
	if len(p) > rem {
		c.overflow = true
		_, _ = c.buf.Write(p[:rem])
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) Bytes() []byte {
	return c.buf.Bytes()
}

func decodeDuckJSON(raw []byte) ([]map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber() // preserve full 64-bit precision for at_ns / started_at_ns / bucket_ns
	var rows []map[string]any
	if err := dec.Decode(&rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return []map[string]any{}, nil
	}
	return rows, nil
}

func sanitizeDuckStderr(stderr []byte, redactPaths ...string) string {
	s := strings.TrimSpace(string(stderr))
	if s == "" {
		return "execution error"
	}
	for _, p := range redactPaths {
		if p != "" {
			s = strings.ReplaceAll(s, p, "<sandbox>")
		}
	}
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return s
}
