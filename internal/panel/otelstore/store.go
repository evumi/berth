// Package otelstore manages isolated per-organization SQLite storage for
// Berth's built-in OpenTelemetry traces and RED metrics under
// <DataDir>/otel/<org-slug>/{traces.db,metrics.db}. It never touches berth.db.
package otelstore

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	// DefaultMaxOpenOrgs bounds simultaneously cached per-org DB handle pairs.
	DefaultMaxOpenOrgs = 32
	// DefaultIdleTTL closes and checkpoints idle org DB handles after 5 minutes.
	DefaultIdleTTL = 5 * time.Minute
	// DefaultRetentionDays is the default time-based FIFO retention limit.
	DefaultRetentionDays = core.OTelDefaultRetainDay
	// DefaultMaxBytesPerOrg is the default per-org disk budget (100 MiB).
	DefaultMaxBytesPerOrg int64 = int64(core.OTelDefaultMaxMB) << 20
	// MaxOpsPerBucket caps distinct operation keys per (service, env, bucket) before overflowing.
	MaxOpsPerBucket = 200
	// OverflowOperation collects high-cardinality operations beyond MaxOpsPerBucket.
	OverflowOperation = "__other__"

	schemaVersion = 2
)

var (
	// ErrInvalidSlug is returned when an org slug fails strict path-safe validation.
	ErrInvalidSlug = fmt.Errorf("invalid org slug: %w", core.ErrInvalid)
	// ErrOrgMismatch is returned when an existing org directory belongs to a different org_id.
	ErrOrgMismatch = fmt.Errorf("otel storage directory belongs to a different organization: %w", core.ErrConflict)

	validOrgSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// Options tunes the per-org handle pool, sealing grace, and clock.
type Options struct {
	MaxOpenOrgs int
	IdleTTL     time.Duration
	SealGrace   time.Duration
	Now         func() time.Time
}

// Store manages lazy-created, physically isolated per-org OTel SQLite stores.
type Store struct {
	rootDir   string
	maxOpen   int
	idleTTL   time.Duration
	sealGrace time.Duration
	nowFn     func() time.Time

	mu      sync.Mutex
	closed  bool
	bySlug  map[string]*orgHandle
	lru     *list.List // front = most recently used
	opening map[string]*openFlight

	// coldGuard optionally reports the archived UTC day watermark (seconds) and whether
	// hot trace pruning should pause before unarchived days (overflow_policy=pause_prune).
	coldGuard func(ctx context.Context, orgSlug string) (watermarkSec int64, pausePrune bool)
}

// SetColdArchiveGuard registers a callback that returns the archived UTC day boundary
// for otel-traces and whether hot pruning should hold back unarchived days.
func (s *Store) SetColdArchiveGuard(fn func(ctx context.Context, orgSlug string) (watermarkSec int64, pausePrune bool)) {
	s.mu.Lock()
	s.coldGuard = fn
	s.mu.Unlock()
}

func (s *Store) coldTraceGuard(ctx context.Context, orgSlug string) (int64, bool) {
	s.mu.Lock()
	fn := s.coldGuard
	s.mu.Unlock()
	if fn == nil {
		return 0, false
	}
	return fn(ctx, orgSlug)
}

type openFlight struct {
	done chan struct{}
}

type closeJob struct {
	h      *orgHandle
	flight *openFlight
}

type dbPreference int

const (
	dbAny dbPreference = iota
	dbTraces
	dbMetrics
)

type orgHandle struct {
	orgID       string
	orgSlug     string
	dir         string
	tracesPath  string
	metricsPath string

	// dbMu guards lazy creation of tracesDB/metricsDB/yearDBs within an already-pooled orgHandle.
	dbMu                sync.Mutex
	tracesDB            *sql.DB
	tracesReadDB        *sql.DB
	metricsDB           *sql.DB
	metricsReadDB       *sql.DB
	yearDBs             map[int]*otelYearShard
	sealedYears         map[int]bool
	errorSchemaReady    bool
	serviceMapReady     bool

	// writeMu serializes writes, rollups, and prunes for this org while permitting
	// concurrent read-only queries under RLock without blocking any other org.
	writeMu sync.RWMutex

	// Pool fields protected by Store.mu.
	refs     int
	evicted  bool
	lastUsed time.Time
	elem     *list.Element
	closedCh chan struct{}
}

// Open initializes a Store rooted at <dataDir>/otel. It does not create any
// directories or database files until an organization first writes telemetry.
func Open(dataDir string, opts ...Options) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("otelstore: data directory is required: %w", core.ErrInvalid)
	}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.MaxOpenOrgs <= 0 {
		o.MaxOpenOrgs = DefaultMaxOpenOrgs
	}
	if o.IdleTTL <= 0 {
		o.IdleTTL = DefaultIdleTTL
	}
	if o.SealGrace < 0 {
		o.SealGrace = 0
	} else if o.SealGrace == 0 {
		o.SealGrace = telemetry.DefaultSealGrace
	}
	if o.Now == nil {
		o.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Store{
		rootDir:   filepath.Join(dataDir, "otel"),
		maxOpen:   o.MaxOpenOrgs,
		idleTTL:   o.IdleTTL,
		sealGrace: o.SealGrace,
		nowFn:     o.Now,
		bySlug:    map[string]*orgHandle{},
		lru:       list.New(),
		opening:   map[string]*openFlight{},
	}, nil
}

// ValidateOrgSlug verifies that slug matches ^[a-z0-9][a-z0-9-]{0,62}$ and cannot
// traverse directories.
func ValidateOrgSlug(slug string) error {
	if strings.ContainsAny(slug, `/\`) || strings.Contains(slug, "..") || !validOrgSlug.MatchString(slug) {
		return ErrInvalidSlug
	}
	return nil
}

func (s *Store) now() time.Time { return s.nowFn().UTC() }

func (s *Store) orgDir(orgSlug string) string {
	return filepath.Join(s.rootDir, orgSlug)
}

// OpenCount returns the number of currently pooled org handle pairs.
func (s *Store) OpenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bySlug)
}

// SweepIdle checkpoints and closes any pooled handles idle longer than IdleTTL.
func (s *Store) SweepIdle() {
	s.mu.Lock()
	toClose := s.collectExpiredLocked(s.now())
	s.mu.Unlock()
	_ = s.finishClose(toClose)
}

// Close checkpoints and closes all pooled org DB handles.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	var toClose []closeJob
	for slug, h := range s.bySlug {
		delete(s.bySlug, slug)
		if h.elem != nil {
			s.lru.Remove(h.elem)
			h.elem = nil
		}
		h.evicted = true
		if h.refs == 0 {
			toClose = append(toClose, s.wrapCloseLocked(h))
		}
	}
	s.mu.Unlock()

	return s.finishClose(toClose)
}

// DeleteOrg closes any open handles for orgSlug and removes <DataDir>/otel/<org-slug>/.
func (s *Store) DeleteOrg(ctx context.Context, orgSlug string) error {
	if err := ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	var waitCh chan struct{}
	var closeNow *orgHandle
	var barrier *openFlight
	for {
		s.mu.Lock()
		if flight, ok := s.opening[orgSlug]; ok {
			s.mu.Unlock()
			select {
			case <-flight.done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if h, ok := s.bySlug[orgSlug]; ok {
			delete(s.bySlug, orgSlug)
			if h.elem != nil {
				s.lru.Remove(h.elem)
				h.elem = nil
			}
			h.evicted = true
			if h.refs == 0 {
				closeNow = h
			} else {
				waitCh = h.closedCh
			}
		}
		// Keep a barrier in s.opening across handle shutdown and os.RemoveAll so no
		// concurrent acquire can reopen or recreate files while the directory is deleted.
		barrier = &openFlight{done: make(chan struct{})}
		s.opening[orgSlug] = barrier
		s.mu.Unlock()
		break
	}
	releaseBarrier := func() {
		s.mu.Lock()
		if s.opening[orgSlug] == barrier {
			delete(s.opening, orgSlug)
		}
		close(barrier.done)
		s.mu.Unlock()
	}
	barrierHandedOff := false
	defer func() {
		if !barrierHandedOff {
			releaseBarrier()
		}
	}()
	if closeNow != nil {
		_ = closeNow.closeDBs()
	}
	if waitCh != nil {
		select {
		case <-waitCh:
		case <-ctx.Done():
			// Keep the opening barrier active until the evicted handle actually finishes closing,
			// preventing a second orgHandle from opening concurrently on the same SQLite files.
			barrierHandedOff = true
			go func() {
				<-waitCh
				releaseBarrier()
			}()
			return ctx.Err()
		}
	}
	return os.RemoveAll(s.orgDir(orgSlug))
}

// acquire returns a pooled orgHandle with its refcount incremented. When create is
// false and the org has no existing on-disk database files, acquire returns (nil, nil, nil)
// without creating any directory or file.
func (s *Store) acquire(ctx context.Context, orgID, orgSlug string, create bool) (*orgHandle, func(), error) {
	return s.acquireFor(ctx, orgID, orgSlug, create, dbAny)
}

func (s *Store) acquireFor(ctx context.Context, orgID, orgSlug string, create bool, prefer dbPreference) (*orgHandle, func(), error) {
	if strings.TrimSpace(orgID) == "" {
		return nil, nil, fmt.Errorf("missing org_id: %w", core.ErrInvalid)
	}
	if err := ValidateOrgSlug(orgSlug); err != nil {
		return nil, nil, err
	}

	for {
		now := s.now()
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, nil, errors.New("otelstore is closed")
		}
		expired := s.collectExpiredLocked(now)
		if h, ok := s.bySlug[orgSlug]; ok {
			if h.orgID != orgID {
				s.mu.Unlock()
				_ = s.finishClose(expired)
				return nil, nil, ErrOrgMismatch
			}
			h.refs++
			h.lastUsed = now
			if h.elem != nil {
				s.lru.MoveToFront(h.elem)
			}
			s.mu.Unlock()
			_ = s.finishClose(expired)
			return h, s.makeRelease(h), nil
		}
		if flight, ok := s.opening[orgSlug]; ok {
			s.mu.Unlock()
			_ = s.finishClose(expired)
			select {
			case <-flight.done:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		flight := &openFlight{done: make(chan struct{})}
		s.opening[orgSlug] = flight
		s.mu.Unlock()

		_ = s.finishClose(expired)

		h, err := s.openOrgHandle(ctx, orgID, orgSlug, create, prefer)

		s.mu.Lock()
		delete(s.opening, orgSlug)
		close(flight.done)
		if err != nil || h == nil {
			s.mu.Unlock()
			return nil, nil, err
		}
		if s.closed {
			s.mu.Unlock()
			_ = h.closeDBs()
			return nil, nil, errors.New("otelstore is closed")
		}
		h.refs = 1
		h.lastUsed = s.now()
		h.elem = s.lru.PushFront(h)
		s.bySlug[orgSlug] = h
		evicted := s.evictOverflowLocked()
		s.mu.Unlock()

		_ = s.finishClose(evicted)
		return h, s.makeRelease(h), nil
	}
}

func (s *Store) makeRelease(h *orgHandle) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			h.refs--
			h.lastUsed = s.now()
			var toClose []closeJob
			if h.refs == 0 && h.evicted {
				toClose = append(toClose, s.wrapCloseLocked(h))
			}
			toClose = append(toClose, s.evictOverflowLocked()...)
			s.mu.Unlock()
			_ = s.finishClose(toClose)
		})
	}
}

func (s *Store) wrapCloseLocked(h *orgHandle) closeJob {
	var f *openFlight
	if _, exists := s.opening[h.orgSlug]; !exists {
		f = &openFlight{done: make(chan struct{})}
		s.opening[h.orgSlug] = f
	}
	return closeJob{h: h, flight: f}
}

func (s *Store) finishClose(jobs []closeJob) error {
	var firstErr error
	for _, j := range jobs {
		if err := j.h.closeDBs(); err != nil && firstErr == nil {
			firstErr = err
		}
		if j.flight != nil {
			s.mu.Lock()
			if s.opening[j.h.orgSlug] == j.flight {
				delete(s.opening, j.h.orgSlug)
			}
			close(j.flight.done)
			s.mu.Unlock()
		}
	}
	return firstErr
}

func (s *Store) collectExpiredLocked(now time.Time) []closeJob {
	var out []closeJob
	for elem := s.lru.Back(); elem != nil; {
		prev := elem.Prev()
		h := elem.Value.(*orgHandle)
		if h.refs == 0 && now.Sub(h.lastUsed) >= s.idleTTL {
			delete(s.bySlug, h.orgSlug)
			s.lru.Remove(elem)
			h.elem = nil
			h.evicted = true
			out = append(out, s.wrapCloseLocked(h))
		}
		elem = prev
	}
	return out
}

func (s *Store) evictOverflowLocked() []closeJob {
	var out []closeJob
	for elem := s.lru.Back(); elem != nil && len(s.bySlug) > s.maxOpen; {
		prev := elem.Prev()
		h := elem.Value.(*orgHandle)
		if h.refs == 0 {
			delete(s.bySlug, h.orgSlug)
			s.lru.Remove(elem)
			h.elem = nil
			h.evicted = true
			out = append(out, s.wrapCloseLocked(h))
		}
		elem = prev
	}
	return out
}

func (s *Store) openOrgHandle(ctx context.Context, orgID, orgSlug string, create bool, prefer dbPreference) (*orgHandle, error) {
	dir := s.orgDir(orgSlug)
	tracesPath := filepath.Join(dir, "traces.db")
	metricsPath := filepath.Join(dir, "metrics.db")

	tracesExists := fileExists(tracesPath)
	metricsExists := fileExists(metricsPath)
	warmYears, _ := telemetry.ListShardYears(dir)
	if !create && !tracesExists && !metricsExists && len(warmYears) == 0 {
		return nil, nil
	}

	h := &orgHandle{
		orgID:       orgID,
		orgSlug:     orgSlug,
		dir:         dir,
		tracesPath:  tracesPath,
		metricsPath: metricsPath,
		yearDBs:     map[int]*otelYearShard{},
		closedCh:    make(chan struct{}),
	}

	// Verify org ownership lazily: open only the DB needed by the caller (or one existing DB
	// when the preferred DB doesn't exist yet), leaving the other DB unopened until first use.
	now := s.now()
	switch {
	case prefer == dbMetrics && metricsExists:
		wdb, rdb, err := openDBPair(ctx, metricsPath, orgID, false, initMetricsSchema, now)
		if err != nil {
			return nil, err
		}
		h.metricsDB, h.metricsReadDB = wdb, rdb
	case prefer == dbTraces && tracesExists:
		wdb, rdb, err := openDBPair(ctx, tracesPath, orgID, false, initTracesSchema, now)
		if err != nil {
			return nil, err
		}
		h.tracesDB, h.tracesReadDB = wdb, rdb
	case tracesExists:
		wdb, rdb, err := openDBPair(ctx, tracesPath, orgID, false, initTracesSchema, now)
		if err != nil {
			return nil, err
		}
		h.tracesDB, h.tracesReadDB = wdb, rdb
	case metricsExists:
		wdb, rdb, err := openDBPair(ctx, metricsPath, orgID, false, initMetricsSchema, now)
		if err != nil {
			return nil, err
		}
		h.metricsDB, h.metricsReadDB = wdb, rdb
	case len(warmYears) > 0:
		y := warmYears[len(warmYears)-1]
		meta, err := telemetry.ReadShardMeta(ctx, filepath.Join(dir, telemetry.YearFileName(y)))
		if err != nil {
			return nil, ErrOrgMismatch
		}
		if meta.Scope != telemetry.ScopeOrg || meta.OrgID != orgID || meta.ShardKind != telemetry.ShardKindOTelStatsYear || meta.ShardYear != y {
			return nil, ErrOrgMismatch
		}
	}
	return h, nil
}

func (h *orgHandle) getTracesDB(ctx context.Context, create bool, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	defer h.dbMu.Unlock()
	if h.tracesDB != nil {
		return h.tracesDB, nil
	}
	if !create && !fileExists(h.tracesPath) {
		return nil, nil
	}
	if create {
		if err := os.MkdirAll(h.dir, 0o700); err != nil {
			return nil, err
		}
	}
	wdb, rdb, err := openDBPair(ctx, h.tracesPath, h.orgID, create, initTracesSchema, now)
	if err != nil {
		return nil, err
	}
	h.tracesDB = wdb
	h.tracesReadDB = rdb
	return wdb, nil
}

func (h *orgHandle) getTracesReadDB(ctx context.Context, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	if h.tracesReadDB != nil {
		rdb := h.tracesReadDB
		h.dbMu.Unlock()
		return rdb, nil
	}
	h.dbMu.Unlock()
	wdb, err := h.getTracesDB(ctx, false, now)
	if err != nil || wdb == nil {
		return nil, err
	}
	h.dbMu.Lock()
	rdb := h.tracesReadDB
	if rdb == nil {
		rdb = h.tracesDB
	}
	h.dbMu.Unlock()
	return rdb, nil
}

func (h *orgHandle) getMetricsDB(ctx context.Context, create bool, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	defer h.dbMu.Unlock()
	if h.metricsDB != nil {
		return h.metricsDB, nil
	}
	if !create && !fileExists(h.metricsPath) {
		return nil, nil
	}
	if create {
		if err := os.MkdirAll(h.dir, 0o700); err != nil {
			return nil, err
		}
	}
	wdb, rdb, err := openDBPair(ctx, h.metricsPath, h.orgID, create, initMetricsSchema, now)
	if err != nil {
		return nil, err
	}
	h.metricsDB = wdb
	h.metricsReadDB = rdb
	return wdb, nil
}

func (h *orgHandle) getMetricsReadDB(ctx context.Context, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	if h.metricsReadDB != nil {
		rdb := h.metricsReadDB
		h.dbMu.Unlock()
		return rdb, nil
	}
	h.dbMu.Unlock()
	wdb, err := h.getMetricsDB(ctx, false, now)
	if err != nil || wdb == nil {
		return nil, err
	}
	h.dbMu.Lock()
	rdb := h.metricsReadDB
	if rdb == nil {
		rdb = h.metricsDB
	}
	h.dbMu.Unlock()
	return rdb, nil
}

func (h *orgHandle) closeDBs() error {
	h.dbMu.Lock()
	tdb, trdb := h.tracesDB, h.tracesReadDB
	mdb, mrdb := h.metricsDB, h.metricsReadDB
	h.tracesDB, h.tracesReadDB = nil, nil
	h.metricsDB, h.metricsReadDB = nil, nil
	years := h.yearDBs
	h.yearDBs = nil
	h.errorSchemaReady = false
	h.serviceMapReady = false
	h.dbMu.Unlock()

	var firstErr error
	for _, rdb := range []*sql.DB{trdb, mrdb} {
		if rdb == nil || rdb == tdb || rdb == mdb {
			continue
		}
		if err := rdb.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, db := range []*sql.DB{tdb, mdb} {
		if db == nil {
			continue
		}
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, ys := range years {
		if err := closeOTelYearShard(ys); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	select {
	case <-h.closedCh:
	default:
		close(h.closedCh)
	}
	return firstErr
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func uriPath(p string) string {
	return strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(p)
}

func isMemorySQLitePath(path string) bool {
	if path == "" || path == ":memory:" {
		return true
	}
	lower := strings.ToLower(path)
	return strings.HasPrefix(lower, "file::memory:") || strings.Contains(lower, "mode=memory")
}

func openDBPair(ctx context.Context, path, expectedOrgID string, create bool, initSchema func(context.Context, *sql.DB) error, now time.Time) (writeDB, readDB *sql.DB, err error) {
	isMem := isMemorySQLitePath(path)
	existed := !isMem && fileExists(path)
	if !create && !existed && !isMem {
		return nil, nil, os.ErrNotExist
	}
	v := url.Values{}
	v.Add("_pragma", "busy_timeout(5000)")
	v.Add("_pragma", "auto_vacuum(INCREMENTAL)")
	v.Add("_pragma", "journal_mode(WAL)")
	v.Add("_pragma", "synchronous(NORMAL)")
	v.Add("_pragma", "foreign_keys(1)")
	v.Add("_pragma", "cache_size(-4000)")
	v.Add("_pragma", "temp_store(MEMORY)")
	v.Add("_pragma", "mmap_size(67108864)")
	v.Add("_txlock", "immediate")

	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+v.Encode())
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	failNew := func(cause error) (*sql.DB, *sql.DB, error) {
		_ = db.Close()
		if !existed && !isMem {
			_ = os.Remove(path)
			_ = os.Remove(path + "-wal")
			_ = os.Remove(path + "-shm")
		}
		return nil, nil, cause
	}

	if !existed {
		if !isMem {
			// Ensure auto_vacuum=INCREMENTAL is set before any table allocates page 2.
			if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
				return failNew(fmt.Errorf("set auto_vacuum on %s: %w", filepath.Base(path), err))
			}
			if _, err := db.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
				return failNew(fmt.Errorf("set WAL on %s: %w", filepath.Base(path), err))
			}
		}
		if err := initSchema(ctx, db); err != nil {
			return failNew(fmt.Errorf("init schema %s: %w", filepath.Base(path), err))
		}
	}

	gotVer, err := verifyOrInitMeta(ctx, db, expectedOrgID, create && !existed, now)
	if err != nil {
		return failNew(err)
	}
	// Gate schema DDL on schema_version so reopening an up-to-date DB avoids DDL and ALTER TABLE overhead.
	if existed && gotVer < schemaVersion {
		if err := initSchema(ctx, db); err != nil {
			_ = db.Close()
			return nil, nil, fmt.Errorf("ensure schema %s: %w", filepath.Base(path), err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE otel_meta SET schema_version = ?`, schemaVersion); err != nil {
			_ = db.Close()
			return nil, nil, fmt.Errorf("update schema_version %s: %w", filepath.Base(path), err)
		}
	}

	if isMem {
		return db, db, nil
	}
	rv := url.Values{}
	rv.Add("_pragma", "busy_timeout(5000)")
	rv.Add("_pragma", "journal_mode(WAL)")
	rv.Add("_pragma", "query_only(1)")
	rv.Add("_pragma", "cache_size(-2000)")
	rv.Add("_pragma", "temp_store(MEMORY)")
	rv.Add("_pragma", "mmap_size(67108864)")
	rdb, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+rv.Encode())
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("open reader %s: %w", filepath.Base(path), err)
	}
	telemetry.LimitReaders(rdb)
	return db, rdb, nil
}

func verifyOrInitMeta(ctx context.Context, db *sql.DB, expectedOrgID string, allowInsert bool, now time.Time) (int, error) {
	var (
		gotOrgID string
		gotVer   int
	)
	err := db.QueryRowContext(ctx, `SELECT org_id, schema_version FROM otel_meta LIMIT 1`).Scan(&gotOrgID, &gotVer)
	if err == nil {
		if gotOrgID != expectedOrgID {
			return 0, ErrOrgMismatch
		}
		return gotVer, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		// Missing otel_meta table or unreadable file on an existing DB is treated as mismatch/corrupt.
		return 0, fmt.Errorf("verify otel_meta: %w", ErrOrgMismatch)
	}
	if !allowInsert {
		return 0, ErrOrgMismatch
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO otel_meta(org_id, schema_version, created_at) VALUES (?, ?, ?)`,
		expectedOrgID, schemaVersion, now.Unix()); err != nil {
		return 0, fmt.Errorf("write otel_meta: %w", err)
	}
	return schemaVersion, nil
}

func initTracesSchema(ctx context.Context, db *sql.DB) error {
	// service_map_since is the first hour service_map_1h fully covers; see QueryServiceMap.
	const ddl = `
CREATE TABLE IF NOT EXISTS otel_meta (
	org_id TEXT PRIMARY KEY,
	schema_version INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	service_map_since INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS acked_batches (
	batch_id TEXT PRIMARY KEY,
	acked_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS trace_summaries (
	id INTEGER PRIMARY KEY,
	trace_id TEXT NOT NULL UNIQUE,
	request_id TEXT NOT NULL DEFAULT '',
	service_id TEXT NOT NULL,
	service_name TEXT NOT NULL DEFAULT '',
	environment_id TEXT NOT NULL,
	deployment_id TEXT NOT NULL DEFAULT '',
	instance_id TEXT NOT NULL DEFAULT '',
	root_span_name TEXT NOT NULL DEFAULT '',
	root_kind TEXT NOT NULL DEFAULT '',
	has_root INTEGER NOT NULL DEFAULT 0,
	http_method TEXT NOT NULL DEFAULT '',
	http_route TEXT NOT NULL DEFAULT '',
	http_status INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'unset',
	started_at_ns INTEGER NOT NULL,
	ended_at_ns INTEGER NOT NULL,
	duration_us INTEGER NOT NULL,
	span_count INTEGER NOT NULL DEFAULT 0,
	error_span_count INTEGER NOT NULL DEFAULT 0,
	error_type TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	error_group TEXT NOT NULL DEFAULT '',
	size_bytes INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_trace_summaries_svc_env_start
	ON trace_summaries(service_id, environment_id, started_at_ns DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_trace_summaries_svc_status_start
	ON trace_summaries(service_id, status, started_at_ns DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_trace_summaries_fifo
	ON trace_summaries(started_at_ns ASC, id ASC);

CREATE TABLE IF NOT EXISTS trace_spans (
	id INTEGER PRIMARY KEY,
	trace_row_id INTEGER NOT NULL,
	trace_id TEXT NOT NULL,
	span_id TEXT NOT NULL,
	parent_span_id TEXT NOT NULL DEFAULT '',
	service_id TEXT NOT NULL,
	service_name TEXT NOT NULL DEFAULT '',
	environment_id TEXT NOT NULL,
	name TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT '',
	start_ns INTEGER NOT NULL,
	duration_us INTEGER NOT NULL,
	status TEXT NOT NULL DEFAULT 'unset',
	status_message TEXT NOT NULL DEFAULT '',
	attrs_json TEXT NOT NULL DEFAULT '{}',
	events_json TEXT NOT NULL DEFAULT '[]',
	size_bytes INTEGER NOT NULL DEFAULT 0,
	UNIQUE(trace_id, span_id),
	FOREIGN KEY(trace_row_id) REFERENCES trace_summaries(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_trace_spans_trace_start
	ON trace_spans(trace_id, start_ns ASC);
CREATE INDEX IF NOT EXISTS idx_trace_spans_svc_env_time_row
	ON trace_spans(service_id, environment_id, start_ns DESC, trace_row_id);
CREATE INDEX IF NOT EXISTS idx_trace_spans_row_parent
	ON trace_spans(trace_row_id, parent_span_id);
CREATE INDEX IF NOT EXISTS idx_trace_spans_start
	ON trace_spans(start_ns);
DROP INDEX IF EXISTS idx_trace_spans_svc_time;
DROP INDEX IF EXISTS idx_trace_spans_row_id;

CREATE TABLE IF NOT EXISTS trace_usage (
	service_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	bytes INTEGER NOT NULL DEFAULT 0,
	trace_count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(service_id, environment_id)
) WITHOUT ROWID;
`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return err
	}
	// Idempotently add request_id on pre-existing per-org traces.db files without triggering an error.
	if err := ensureTableColumn(ctx, db, "trace_summaries", "request_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_trace_summaries_request_id ON trace_summaries(request_id) WHERE request_id != ''`); err != nil {
		return err
	}
	// Spans stored before service_map_1h existed were never counted in it, so in an older file it
	// is complete only from the hour after the newest of them. -1 marks "not worked out yet" in
	// case the panel stops between the two statements.
	if err := ensureTableColumn(ctx, db, "otel_meta", "service_map_since", "INTEGER NOT NULL DEFAULT -1"); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE otel_meta
		SET service_map_since = COALESCE((SELECT (MAX(start_ns) / 3600000000000 + 1) * 3600 FROM trace_spans), 0)
		WHERE service_map_since < 0`)
	return err
}

// ensureServiceMapSchemaTx lazily creates service_map_1h inside tx on first cross-service
// edge write so single-service orgs pay zero extra SQLite schema pages. Callers invoke
// markServiceMapReady only after tx commits.
func (h *orgHandle) ensureServiceMapSchemaTx(ctx context.Context, tx *sql.Tx) error {
	h.dbMu.Lock()
	ready := h.serviceMapReady
	h.dbMu.Unlock()
	if ready {
		return nil
	}

	const ddl = `
CREATE TABLE IF NOT EXISTS service_map_1h (
	bucket_ts INTEGER NOT NULL,
	source_service_id TEXT NOT NULL,
	source_service_name TEXT NOT NULL DEFAULT '',
	source_environment_id TEXT NOT NULL DEFAULT '',
	target_service_id TEXT NOT NULL,
	target_service_name TEXT NOT NULL DEFAULT '',
	target_environment_id TEXT NOT NULL DEFAULT '',
	calls INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	duration_sum_us INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(bucket_ts, source_service_id, source_environment_id, target_service_id, target_environment_id)
) WITHOUT ROWID;`
	_, err := tx.ExecContext(ctx, ddl)
	return err
}

func (h *orgHandle) markServiceMapReady() {
	h.dbMu.Lock()
	h.serviceMapReady = true
	h.dbMu.Unlock()
}

// ensureErrorSchema idempotently creates the error tracking tables inside traces.db on
// first error write so orgs with zero errors pay zero schema page overhead.
func (h *orgHandle) ensureErrorSchema(ctx context.Context, db *sql.DB) error {
	h.dbMu.Lock()
	if h.errorSchemaReady {
		h.dbMu.Unlock()
		return nil
	}
	h.dbMu.Unlock()

	if err := initErrorsSchema(ctx, db); err != nil {
		return err
	}

	h.dbMu.Lock()
	h.errorSchemaReady = true
	h.dbMu.Unlock()
	return nil
}

func (h *orgHandle) hasErrorSchema(ctx context.Context, db *sql.DB) (bool, error) {
	h.dbMu.Lock()
	ready := h.errorSchemaReady
	h.dbMu.Unlock()
	if ready {
		return true, nil
	}
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'error_issues'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Check whether all current error tables/indexes exist before attempting DDL on the writer pool
	// (so read-only queries on tracesReadDB never fail with query_only=1).
	var present int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('error_events_1m', 'error_issue_buckets_1m', 'idx_error_issues_last_seen', 'idx_error_issues_status_last_seen')`).Scan(&present)
	hasCol, colErr := tableHasColumn(ctx, db, "error_issues", "resolved_in_deployment_at")
	if colErr != nil {
		return false, colErr
	}
	if present < 4 || !hasCol {
		wdb, err := h.getTracesDB(ctx, false, time.Now().UTC())
		if err != nil || wdb == nil {
			return false, err
		}
		if err := initErrorsSchema(ctx, wdb); err != nil {
			return false, err
		}
	}
	h.dbMu.Lock()
	h.errorSchemaReady = true
	h.dbMu.Unlock()
	return true, nil
}

func initErrorsSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS error_issues (
	id TEXT PRIMARY KEY,
	org_id TEXT NOT NULL,
	project_id TEXT NOT NULL DEFAULT '',
	service_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	error_type TEXT NOT NULL,
	title TEXT NOT NULL,
	culprit TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	assigned_to TEXT NOT NULL DEFAULT '',
	resolved_at INTEGER NOT NULL DEFAULT 0,
	resolved_in_deployment_id TEXT NOT NULL DEFAULT '',
	resolved_in_deployment_at INTEGER NOT NULL DEFAULT 0,
	regressed_at INTEGER NOT NULL DEFAULT 0,
	first_seen_at INTEGER NOT NULL,
	first_deployment_id TEXT NOT NULL DEFAULT '',
	first_commit_sha TEXT NOT NULL DEFAULT '',
	last_seen_at INTEGER NOT NULL,
	last_deployment_id TEXT NOT NULL DEFAULT '',
	last_commit_sha TEXT NOT NULL DEFAULT '',
	total_count INTEGER NOT NULL DEFAULT 1,
	sample_trace_id TEXT NOT NULL DEFAULT '',
	sample_span_id TEXT NOT NULL DEFAULT '',
	sample_message TEXT NOT NULL DEFAULT '',
	sample_stacktrace TEXT NOT NULL DEFAULT '',
	sample_route TEXT NOT NULL DEFAULT '',
	sample_attrs_json TEXT NOT NULL DEFAULT '{}',
	UNIQUE(org_id, service_id, environment_id, fingerprint)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_error_issues_proj_env_status
	ON error_issues(org_id, project_id, environment_id, status, last_seen_at DESC);
CREATE INDEX IF NOT EXISTS idx_error_issues_svc_env_status
	ON error_issues(org_id, service_id, environment_id, status, last_seen_at DESC);
CREATE INDEX IF NOT EXISTS idx_error_issues_last_seen
	ON error_issues(last_seen_at);
CREATE INDEX IF NOT EXISTS idx_error_issues_status_last_seen
	ON error_issues(status, last_seen_at);

CREATE TABLE IF NOT EXISTS error_buckets_1h (
	issue_id TEXT NOT NULL REFERENCES error_issues(id) ON DELETE CASCADE,
	org_id TEXT NOT NULL,
	bucket_ts INTEGER NOT NULL,
	count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (issue_id, bucket_ts)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_error_buckets_org_ts
	ON error_buckets_1h(org_id, bucket_ts);

CREATE TABLE IF NOT EXISTS error_events_1m (
	org_id TEXT NOT NULL,
	service_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	bucket_ts INTEGER NOT NULL,
	count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (org_id, service_id, environment_id, bucket_ts)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_error_events_1m_org_ts
	ON error_events_1m(org_id, bucket_ts);

CREATE TABLE IF NOT EXISTS error_issue_buckets_1m (
	issue_id TEXT NOT NULL REFERENCES error_issues(id) ON DELETE CASCADE,
	org_id TEXT NOT NULL,
	bucket_ts INTEGER NOT NULL,
	count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (issue_id, bucket_ts)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_error_issue_buckets_1m_org_ts
	ON error_issue_buckets_1m(org_id, bucket_ts);
`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return err
	}
	return ensureTableColumn(ctx, db, "error_issues", "resolved_in_deployment_at", "INTEGER NOT NULL DEFAULT 0")
}

func tableHasColumn(ctx context.Context, db *sql.DB, tableName, colName string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+tableName+`)`)
	if err != nil {
		return false, err
	}
	found := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return false, err
		}
		if name == colName {
			found = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	return found, nil
}

func ensureTableColumn(ctx context.Context, db *sql.DB, tableName, colName, colDef string) error {
	found, err := tableHasColumn(ctx, db, tableName, colName)
	if err != nil || found {
		return err
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE `+tableName+` ADD COLUMN `+colName+` `+colDef)
	return err
}

func initMetricsSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS otel_meta (
	org_id TEXT PRIMARY KEY,
	schema_version INTEGER NOT NULL,
	created_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS acked_batches (
	batch_id TEXT PRIMARY KEY,
	acked_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS service_red_1m (
	service_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	bucket_ts INTEGER NOT NULL,
	operation_key TEXT NOT NULL,
	requests INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	duration_sum_us INTEGER NOT NULL DEFAULT 0,
	duration_max_us INTEGER NOT NULL DEFAULT 0,
	hist_blob BLOB NOT NULL,
	PRIMARY KEY(service_id, environment_id, bucket_ts, operation_key)
);
CREATE INDEX IF NOT EXISTS idx_red_1m_bucket ON service_red_1m(bucket_ts);

CREATE TABLE IF NOT EXISTS service_red_1h (
	service_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	bucket_ts INTEGER NOT NULL,
	operation_key TEXT NOT NULL,
	requests INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	duration_sum_us INTEGER NOT NULL DEFAULT 0,
	duration_max_us INTEGER NOT NULL DEFAULT 0,
	hist_blob BLOB NOT NULL,
	PRIMARY KEY(service_id, environment_id, bucket_ts, operation_key)
);
CREATE INDEX IF NOT EXISTS idx_red_1h_bucket ON service_red_1h(bucket_ts);

CREATE TABLE IF NOT EXISTS metric_usage (
	service_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	bytes INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(service_id, environment_id)
) WITHOUT ROWID;
`
	_, err := db.ExecContext(ctx, ddl)
	return err
}
