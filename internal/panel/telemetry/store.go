package telemetry

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	// DefaultMaxOpenOrgs bounds simultaneously cached per-org telemetry handle sets.
	DefaultMaxOpenOrgs = 32
	// DefaultIdleTTL closes and checkpoints idle org/system DB handles after 5 minutes.
	DefaultIdleTTL = 5 * time.Minute
)

// Options tunes the LRU handle pool, sealing grace period, and clock.
type Options struct {
	MaxOpenOrgs int
	IdleTTL     time.Duration
	SealGrace   time.Duration
	Now         func() time.Time
}

// Store manages lazy-created, physically isolated hot/warm SQLite shards under
// <dataDir>/telemetry/{system,orgs/<org-slug>}/.
type Store struct {
	rootDir   string
	maxOpen   int
	idleTTL   time.Duration
	sealGrace time.Duration
	nowFn     func() time.Time

	mu      sync.Mutex
	closed  bool
	bySlug  map[string]*orgHandle
	lru     *list.List
	opening map[string]*openFlight

	sys *systemHandle
}

type openFlight struct {
	done chan struct{}
}

type closeJob struct {
	h      *orgHandle
	flight *openFlight
}

type yearShard struct {
	year     int
	path     string
	db       *sql.DB
	readDB   *sql.DB
	readOnly bool
	sealed   bool
	meta     ShardMeta
}

type orgHandle struct {
	orgID   string
	orgSlug string
	dir     string
	hotPath string

	dbMu          sync.Mutex
	hotDB         *sql.DB
	hotReadDB     *sql.DB
	hotMeta       ShardMeta
	hotMetaLoaded bool
	yearDBs       map[int]*yearShard
	yearMeta      map[int]ShardMeta
	sealedYears   map[int]bool

	writeMu sync.RWMutex

	// Pool fields protected by Store.mu.
	refs     int
	evicted  bool
	lastUsed time.Time
	elem     *list.Element
	closedCh chan struct{}
}

type systemHandle struct {
	dir     string
	hotPath string

	writeMu     sync.RWMutex
	dbMu        sync.Mutex
	hotDB       *sql.DB
	hotReadDB   *sql.DB
	yearDBs     map[int]*yearShard
	sealedYears map[int]bool
	lastUsed    time.Time
}

// Open initializes a Store rooted at <dataDir>/telemetry without creating files eagerly.
func Open(dataDir string, opts ...Options) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("telemetry: data directory is required: %w", core.ErrInvalid)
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
		o.SealGrace = DefaultSealGrace
	}
	if o.Now == nil {
		o.Now = func() time.Time { return time.Now().UTC() }
	}
	root := filepath.Join(dataDir, "telemetry")
	sysDir := filepath.Join(root, "system")
	return &Store{
		rootDir:   root,
		maxOpen:   o.MaxOpenOrgs,
		idleTTL:   o.IdleTTL,
		sealGrace: o.SealGrace,
		nowFn:     o.Now,
		bySlug:    map[string]*orgHandle{},
		lru:       list.New(),
		opening:   map[string]*openFlight{},
		sys: &systemHandle{
			dir:     sysDir,
			hotPath: filepath.Join(sysDir, "hot.db"),
			yearDBs: map[int]*yearShard{},
		},
	}, nil
}

// RootDir returns <dataDir>/telemetry.
func (s *Store) RootDir() string { return s.rootDir }

func (s *Store) now() time.Time { return s.nowFn().UTC() }

func (s *Store) orgDir(orgSlug string) string {
	return filepath.Join(s.rootDir, "orgs", orgSlug)
}

// OpenCount returns the number of currently pooled org handle sets.
func (s *Store) OpenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bySlug)
}

// SweepIdle checkpoints and closes any org/system handles idle longer than IdleTTL.
func (s *Store) SweepIdle() {
	now := s.now()
	s.mu.Lock()
	toClose := s.collectExpiredLocked(now)
	s.mu.Unlock()
	_ = s.finishClose(toClose)

	s.sys.writeMu.Lock()
	s.sys.dbMu.Lock()
	if !s.sys.lastUsed.IsZero() && now.Sub(s.sys.lastUsed) >= s.idleTTL {
		s.sys.dbMu.Unlock()
		_ = s.sys.closeDBs()
	} else {
		s.sys.dbMu.Unlock()
	}
	s.sys.writeMu.Unlock()
}

// Close checkpoints and closes all open system and org DB handles.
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

	err1 := s.finishClose(toClose)
	s.sys.writeMu.Lock()
	err2 := s.sys.closeDBs()
	s.sys.writeMu.Unlock()
	if err1 != nil {
		return err1
	}
	return err2
}

// DeleteOrg closes any open handles for orgSlug and removes <DataDir>/telemetry/orgs/<org-slug>/.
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

func (s *Store) acquire(ctx context.Context, orgID, orgSlug string, create bool) (*orgHandle, func(), error) {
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
			return nil, nil, errors.New("telemetry store is closed")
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

		h, err := s.openOrgHandle(ctx, orgID, orgSlug, create)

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
			return nil, nil, errors.New("telemetry store is closed")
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

func (s *Store) openOrgHandle(ctx context.Context, orgID, orgSlug string, create bool) (*orgHandle, error) {
	dir := s.orgDir(orgSlug)
	hotPath := filepath.Join(dir, "hot.db")
	hotExists := fileExists(hotPath)
	years, err := ListShardYears(dir)
	if err != nil {
		return nil, err
	}
	if !create && !hotExists && len(years) == 0 {
		return nil, nil
	}

	h := &orgHandle{
		orgID:    orgID,
		orgSlug:  orgSlug,
		dir:      dir,
		hotPath:  hotPath,
		yearDBs:  map[int]*yearShard{},
		yearMeta: map[int]ShardMeta{},
		closedCh: make(chan struct{}),
	}

	// Verify ownership of existing shards before pooling.
	if hotExists {
		wdb, rdb, meta, err := OpenWritableShardPair(ctx, hotPath, ShardMeta{
			Scope: ScopeOrg, OrgID: orgID, ShardKind: ShardKindHot,
		}, false, initOrgHotSchema, s.now())
		if err != nil {
			return nil, err
		}
		h.hotDB = wdb
		h.hotReadDB = rdb
		h.hotMeta = meta
		h.hotMetaLoaded = true
	} else if len(years) > 0 {
		// Verify at least the newest existing yearly shard belongs to orgID.
		y := years[len(years)-1]
		meta, err := ReadShardMeta(ctx, filepath.Join(dir, YearFileName(y)))
		if err != nil {
			return nil, err
		}
		if err := matchShardMeta(meta, ShardMeta{
			Scope: ScopeOrg, OrgID: orgID, ShardKind: ShardKindStatsYear, ShardYear: y,
		}); err != nil {
			return nil, err
		}
		h.yearMeta[y] = meta
	}
	return h, nil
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

// ---- Org handle DB getters ----

func (h *orgHandle) getHotDB(ctx context.Context, create bool, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	defer h.dbMu.Unlock()
	if h.hotDB != nil {
		return h.hotDB, nil
	}
	if !create && !fileExists(h.hotPath) {
		return nil, nil
	}
	wdb, rdb, meta, err := OpenWritableShardPair(ctx, h.hotPath, ShardMeta{
		Scope: ScopeOrg, OrgID: h.orgID, ShardKind: ShardKindHot,
	}, create, initOrgHotSchema, now)
	if err != nil {
		if !create && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	h.hotDB = wdb
	h.hotReadDB = rdb
	h.hotMeta = meta
	h.hotMetaLoaded = true
	return wdb, nil
}

func (h *orgHandle) getHotReadDB(ctx context.Context, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	if h.hotReadDB != nil {
		rdb := h.hotReadDB
		h.dbMu.Unlock()
		return rdb, nil
	}
	h.dbMu.Unlock()
	wdb, err := h.getHotDB(ctx, false, now)
	if err != nil || wdb == nil {
		return nil, err
	}
	h.dbMu.Lock()
	rdb := h.hotReadDB
	if rdb == nil {
		rdb = h.hotDB
	}
	h.dbMu.Unlock()
	return rdb, nil
}

func (h *orgHandle) getYearDB(ctx context.Context, year int, writable bool, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	defer h.dbMu.Unlock()
	if ys, ok := h.yearDBs[year]; ok {
		if writable && ys.readOnly {
			if ys.sealed {
				return nil, ErrShardSealed
			}
			_ = closeYearShard(ys)
			delete(h.yearDBs, year)
		} else if !writable && ys.readDB != nil {
			return ys.readDB, nil
		} else {
			return ys.db, nil
		}
	}
	if writable && h.sealedYears[year] {
		return nil, ErrShardSealed
	}
	path := filepath.Join(h.dir, YearFileName(year))
	expected := ShardMeta{
		Scope:     ScopeOrg,
		OrgID:     h.orgID,
		ShardKind: ShardKindStatsYear,
		ShardYear: year,
	}
	if !writable {
		if !fileExists(path) {
			return nil, nil
		}
		db, meta, err := OpenReadOnlyShard(ctx, path, expected)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		h.yearDBs[year] = &yearShard{year: year, path: path, db: db, readDB: db, readOnly: true, sealed: meta.Sealed, meta: meta}
		if h.yearMeta == nil {
			h.yearMeta = map[int]ShardMeta{}
		}
		h.yearMeta[year] = meta
		if meta.Sealed {
			if h.sealedYears == nil {
				h.sealedYears = map[int]bool{}
			}
			h.sealedYears[year] = true
		}
		return db, nil
	}
	wdb, rdb, meta, err := OpenWritableShardPair(ctx, path, expected, true, initOrgYearSchema, now)
	if err != nil {
		if errors.Is(err, ErrShardSealed) {
			if h.sealedYears == nil {
				h.sealedYears = map[int]bool{}
			}
			h.sealedYears[year] = true
		}
		return nil, err
	}
	h.yearDBs[year] = &yearShard{year: year, path: path, db: wdb, readDB: rdb, readOnly: false, sealed: false, meta: meta}
	if h.yearMeta == nil {
		h.yearMeta = map[int]ShardMeta{}
	}
	h.yearMeta[year] = meta
	return wdb, nil
}

func (h *orgHandle) closeYearLocked(year int) error {
	delete(h.sealedYears, year)
	delete(h.yearMeta, year)
	ys, ok := h.yearDBs[year]
	if !ok {
		return nil
	}
	delete(h.yearDBs, year)
	return closeYearShard(ys)
}

func (h *orgHandle) closeDBs() error {
	h.dbMu.Lock()
	hot := h.hotDB
	hotRead := h.hotReadDB
	h.hotDB = nil
	h.hotReadDB = nil
	h.hotMetaLoaded = false
	years := h.yearDBs
	h.yearDBs = map[int]*yearShard{}
	h.yearMeta = map[int]ShardMeta{}
	h.dbMu.Unlock()

	var firstErr error
	if hotRead != nil && hotRead != hot {
		if err := hotRead.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if hot != nil {
		_, _ = hot.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := hot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, ys := range years {
		if err := closeYearShard(ys); err != nil && firstErr == nil {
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

// ---- System handle DB getters ----

func (sh *systemHandle) getHotDB(ctx context.Context, create bool, now time.Time) (*sql.DB, error) {
	sh.dbMu.Lock()
	defer sh.dbMu.Unlock()
	sh.lastUsed = now
	if sh.hotDB != nil {
		return sh.hotDB, nil
	}
	if !create && !fileExists(sh.hotPath) {
		return nil, nil
	}
	wdb, rdb, _, err := OpenWritableShardPair(ctx, sh.hotPath, ShardMeta{
		Scope: ScopeSystem, ShardKind: ShardKindHot,
	}, create, initSystemHotSchema, now)
	if err != nil {
		if !create && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	sh.hotDB = wdb
	sh.hotReadDB = rdb
	return wdb, nil
}

func (sh *systemHandle) getHotReadDB(ctx context.Context, now time.Time) (*sql.DB, error) {
	sh.dbMu.Lock()
	sh.lastUsed = now
	if sh.hotReadDB != nil {
		rdb := sh.hotReadDB
		sh.dbMu.Unlock()
		return rdb, nil
	}
	sh.dbMu.Unlock()
	wdb, err := sh.getHotDB(ctx, false, now)
	if err != nil || wdb == nil {
		return nil, err
	}
	sh.dbMu.Lock()
	rdb := sh.hotReadDB
	if rdb == nil {
		rdb = sh.hotDB
	}
	sh.dbMu.Unlock()
	return rdb, nil
}

func (sh *systemHandle) getYearDB(ctx context.Context, year int, writable bool, now time.Time) (*sql.DB, error) {
	sh.dbMu.Lock()
	defer sh.dbMu.Unlock()
	sh.lastUsed = now
	if ys, ok := sh.yearDBs[year]; ok {
		if writable && ys.readOnly {
			if ys.sealed {
				return nil, ErrShardSealed
			}
			_ = closeYearShard(ys)
			delete(sh.yearDBs, year)
		} else if !writable && ys.readDB != nil {
			return ys.readDB, nil
		} else {
			return ys.db, nil
		}
	}
	if writable && sh.sealedYears[year] {
		return nil, ErrShardSealed
	}
	path := filepath.Join(sh.dir, YearFileName(year))
	expected := ShardMeta{
		Scope:     ScopeSystem,
		ShardKind: ShardKindStatsYear,
		ShardYear: year,
	}
	if !writable {
		if !fileExists(path) {
			return nil, nil
		}
		db, meta, err := OpenReadOnlyShard(ctx, path, expected)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		sh.yearDBs[year] = &yearShard{year: year, path: path, db: db, readDB: db, readOnly: true, sealed: meta.Sealed, meta: meta}
		if meta.Sealed {
			if sh.sealedYears == nil {
				sh.sealedYears = map[int]bool{}
			}
			sh.sealedYears[year] = true
		}
		return db, nil
	}
	wdb, rdb, meta, err := OpenWritableShardPair(ctx, path, expected, true, initSystemYearSchema, now)
	if err != nil {
		if errors.Is(err, ErrShardSealed) {
			if sh.sealedYears == nil {
				sh.sealedYears = map[int]bool{}
			}
			sh.sealedYears[year] = true
		}
		return nil, err
	}
	sh.yearDBs[year] = &yearShard{year: year, path: path, db: wdb, readDB: rdb, readOnly: false, sealed: false, meta: meta}
	return wdb, nil
}

func (sh *systemHandle) closeYearLocked(year int) error {
	delete(sh.sealedYears, year)
	ys, ok := sh.yearDBs[year]
	if !ok {
		return nil
	}
	delete(sh.yearDBs, year)
	return closeYearShard(ys)
}

func (sh *systemHandle) closeDBs() error {
	sh.dbMu.Lock()
	hot := sh.hotDB
	hotRead := sh.hotReadDB
	sh.hotDB = nil
	sh.hotReadDB = nil
	years := sh.yearDBs
	sh.yearDBs = map[int]*yearShard{}
	sh.dbMu.Unlock()

	var firstErr error
	if hotRead != nil && hotRead != hot {
		if err := hotRead.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if hot != nil {
		_, _ = hot.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := hot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, ys := range years {
		if err := closeYearShard(ys); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func closeYearShard(ys *yearShard) error {
	if ys == nil {
		return nil
	}
	var rerr error
	if ys.readDB != nil && ys.readDB != ys.db {
		rerr = ys.readDB.Close()
	}
	if ys.db == nil {
		return rerr
	}
	if !ys.readOnly {
		_, _ = ys.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return errors.Join(rerr, ys.db.Close())
}

// ---- Lifecycle: sealing, expiry, and usage reporting ----

// SealPastYears seals all completed prior-year stats-<YYYY>.db files for an organization.
func (s *Store) SealPastYears(ctx context.Context, orgID, orgSlug string, now time.Time) ([]int, error) {
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	years, err := ListShardYears(h.dir)
	if err != nil {
		return nil, err
	}
	candidates := SealableYears(years, now, s.sealGrace)
	var sealed []int
	for _, y := range candidates {
		path := filepath.Join(h.dir, YearFileName(y))
		meta, err := ReadShardMeta(ctx, path)
		if err != nil {
			return sealed, err
		}
		if ShardFullySealed(path, meta) {
			continue
		}
		h.dbMu.Lock()
		_ = h.closeYearLocked(y)
		h.dbMu.Unlock()
		if err := SealShard(ctx, path, ShardMeta{
			Scope: ScopeOrg, OrgID: orgID, ShardKind: ShardKindStatsYear, ShardYear: y,
		}, now); err != nil {
			return sealed, err
		}
		sealed = append(sealed, y)
	}
	return sealed, nil
}

// ExpireOldYears removes yearly stats-<YYYY>.db shards older than retentionDays (up to 3 years).
func (s *Store) ExpireOldYears(ctx context.Context, orgID, orgSlug string, retentionDays int, now time.Time) ([]int, error) {
	if retentionDays <= 0 {
		retentionDays = core.TelemetryDefaultWarmDays
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	years, err := ListShardYears(h.dir)
	if err != nil {
		return nil, err
	}
	expired := ExpiredYears(years, now, retentionDays)
	var removed []int
	for _, y := range expired {
		h.dbMu.Lock()
		_ = h.closeYearLocked(y)
		h.dbMu.Unlock()
		path := filepath.Join(h.dir, YearFileName(y))
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, y)
	}
	return removed, nil
}

// ExpireWarmOverBytes evicts the oldest completed prior-year stats-<YYYY>.db shards when an
// organization's warm telemetry footprint exceeds maxBytes. The active current year is preserved.
func (s *Store) ExpireWarmOverBytes(ctx context.Context, orgID, orgSlug string, maxBytes int64, now time.Time) ([]int, error) {
	if maxBytes < 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	years, err := ListShardYears(h.dir)
	if err != nil || len(years) == 0 {
		return nil, err
	}
	var total int64
	sizes := make(map[int]int64, len(years))
	for _, y := range years {
		sz := DBDiskBytes(filepath.Join(h.dir, YearFileName(y)))
		sizes[y] = sz
		total += sz
	}
	if total <= maxBytes {
		return nil, nil
	}
	curYear := now.Year()
	var removed []int
	for _, y := range years {
		if total <= maxBytes || y >= curYear {
			break
		}
		h.dbMu.Lock()
		_ = h.closeYearLocked(y)
		h.dbMu.Unlock()
		path := filepath.Join(h.dir, YearFileName(y))
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		total -= sizes[y]
		removed = append(removed, y)
	}
	return removed, nil
}

// SealSystemPastYears seals completed prior-year shards under telemetry/system/.
func (s *Store) SealSystemPastYears(ctx context.Context, now time.Time) ([]int, error) {
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	s.sys.writeMu.Lock()
	defer s.sys.writeMu.Unlock()

	years, err := ListShardYears(s.sys.dir)
	if err != nil {
		return nil, err
	}
	var sealed []int
	for _, y := range SealableYears(years, now, s.sealGrace) {
		path := filepath.Join(s.sys.dir, YearFileName(y))
		meta, err := ReadShardMeta(ctx, path)
		if err != nil {
			return sealed, err
		}
		if ShardFullySealed(path, meta) {
			continue
		}
		s.sys.dbMu.Lock()
		_ = s.sys.closeYearLocked(y)
		s.sys.dbMu.Unlock()
		if err := SealShard(ctx, path, ShardMeta{
			Scope: ScopeSystem, ShardKind: ShardKindStatsYear, ShardYear: y,
		}, now); err != nil {
			return sealed, err
		}
		sealed = append(sealed, y)
	}
	return sealed, nil
}

// ExpireSystemOldYears removes expired yearly system shards older than retentionDays.
func (s *Store) ExpireSystemOldYears(ctx context.Context, retentionDays int, now time.Time) ([]int, error) {
	if retentionDays <= 0 {
		retentionDays = core.TelemetryDefaultWarmDays
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	s.sys.writeMu.Lock()
	defer s.sys.writeMu.Unlock()

	years, err := ListShardYears(s.sys.dir)
	if err != nil {
		return nil, err
	}
	var removed []int
	for _, y := range ExpiredYears(years, now, retentionDays) {
		s.sys.dbMu.Lock()
		_ = s.sys.closeYearLocked(y)
		s.sys.dbMu.Unlock()
		path := filepath.Join(s.sys.dir, YearFileName(y))
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, y)
	}
	return removed, nil
}

// OrgUsage reports an organization's telemetry/ disk usage without creating any files.
func (s *Store) OrgUsage(ctx context.Context, orgID, orgSlug string) (core.TelemetryOrgUsage, error) {
	usage := core.TelemetryOrgUsage{
		OrgID:     orgID,
		OrgSlug:   orgSlug,
		WarmYears: []int{},
	}
	if err := ValidateOrgSlug(orgSlug); err != nil {
		return usage, err
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return usage, err
	}
	defer release()

	// Hold RLock so sealed-shard purges (which temporarily chmod 0600 + VACUUM) cannot race
	// with immutable=1 ReadShardMeta calls.
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	dir := h.dir
	hotPath := h.hotPath
	years, err := ListShardYears(dir)
	if err != nil {
		return usage, err
	}
	if !fileExists(hotPath) && len(years) == 0 {
		return usage, nil
	}
	// Verify ownership before reporting bytes, reusing cached ShardMeta on the pooled handle
	// so OrgUsage avoids repeatedly opening/closing every shard DB.
	if fileExists(hotPath) {
		h.dbMu.Lock()
		meta, ok := h.hotMeta, h.hotMetaLoaded
		h.dbMu.Unlock()
		if !ok {
			var rerr error
			meta, rerr = ReadShardMeta(ctx, hotPath)
			if rerr != nil {
				return usage, rerr
			}
			if err := matchShardMeta(meta, ShardMeta{Scope: ScopeOrg, OrgID: orgID, ShardKind: ShardKindHot}); err != nil {
				return usage, err
			}
			h.dbMu.Lock()
			h.hotMeta = meta
			h.hotMetaLoaded = true
			h.dbMu.Unlock()
		} else if err := matchShardMeta(meta, ShardMeta{Scope: ScopeOrg, OrgID: orgID, ShardKind: ShardKindHot}); err != nil {
			return usage, err
		}
		usage.HotBytes = DBDiskBytes(hotPath)
	}
	for _, y := range years {
		p := filepath.Join(dir, YearFileName(y))
		h.dbMu.Lock()
		meta, ok := h.yearMeta[y]
		h.dbMu.Unlock()
		want := ShardMeta{Scope: ScopeOrg, OrgID: orgID, ShardKind: ShardKindStatsYear, ShardYear: y}
		if !ok {
			var rerr error
			meta, rerr = ReadShardMeta(ctx, p)
			if rerr != nil {
				return usage, rerr
			}
			if err := matchShardMeta(meta, want); err != nil {
				return usage, err
			}
			h.dbMu.Lock()
			if h.yearMeta == nil {
				h.yearMeta = map[int]ShardMeta{}
			}
			h.yearMeta[y] = meta
			h.dbMu.Unlock()
		} else if err := matchShardMeta(meta, want); err != nil {
			return usage, err
		}
		usage.WarmBytes += DBDiskBytes(p)
		usage.WarmYears = append(usage.WarmYears, y)
	}
	usage.TotalBytes = usage.HotBytes + usage.WarmBytes
	return usage, nil
}

// SystemUsage reports system/ hot and warm disk bytes and existing shard years.
func (s *Store) SystemUsage() (hotBytes, warmBytes int64, years []int, err error) {
	s.sys.writeMu.RLock()
	defer s.sys.writeMu.RUnlock()
	years, err = ListShardYears(s.sys.dir)
	if err != nil {
		return 0, 0, nil, err
	}
	hotBytes = DBDiskBytes(s.sys.hotPath)
	for _, y := range years {
		warmBytes += DBDiskBytes(filepath.Join(s.sys.dir, YearFileName(y)))
	}
	if years == nil {
		years = []int{}
	}
	return hotBytes, warmBytes, years, nil
}

// AllOrgUsage collects usage across all orgs in orgs (map[orgID]orgSlug) with on-disk files.
func (s *Store) AllOrgUsage(ctx context.Context, orgs map[string]string) ([]core.TelemetryOrgUsage, error) {
	out := []core.TelemetryOrgUsage{}
	for orgID, orgSlug := range orgs {
		if ValidateOrgSlug(orgSlug) != nil {
			continue
		}
		u, err := s.OrgUsage(ctx, orgID, orgSlug)
		if err != nil {
			return nil, err
		}
		if u.TotalBytes > 0 || len(u.WarmYears) > 0 {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalBytes != out[j].TotalBytes {
			return out[i].TotalBytes > out[j].TotalBytes
		}
		return out[i].OrgSlug < out[j].OrgSlug
	})
	return out, nil
}

// WithOrgHot executes fn against the organization's hot.db under writeMu (Lock when create, RLock when read-only).
func (s *Store) WithOrgHot(ctx context.Context, orgID, orgSlug string, create bool, fn func(*sql.DB) error) error {
	h, release, err := s.acquire(ctx, orgID, orgSlug, create)
	if err != nil || h == nil {
		return err
	}
	defer release()
	if create {
		h.writeMu.Lock()
		defer h.writeMu.Unlock()
		db, err := h.getHotDB(ctx, true, s.now())
		if err != nil || db == nil {
			return err
		}
		return fn(db)
	}
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()
	db, err := h.getHotReadDB(ctx, s.now())
	if err != nil || db == nil {
		return err
	}
	return fn(db)
}

// WithOrgYear executes fn against the organization's stats-<year>.db.
func (s *Store) WithOrgYear(ctx context.Context, orgID, orgSlug string, year int, writable bool, fn func(*sql.DB) error) error {
	h, release, err := s.acquire(ctx, orgID, orgSlug, writable)
	if err != nil || h == nil {
		return err
	}
	defer release()
	if writable {
		h.writeMu.Lock()
		defer h.writeMu.Unlock()
	} else {
		h.writeMu.RLock()
		defer h.writeMu.RUnlock()
	}
	db, err := h.getYearDB(ctx, year, writable, s.now())
	if err != nil || db == nil {
		return err
	}
	return fn(db)
}

// WithSystemHot executes fn against telemetry/system/hot.db.
func (s *Store) WithSystemHot(ctx context.Context, create bool, fn func(*sql.DB) error) error {
	if create {
		s.sys.writeMu.Lock()
		defer s.sys.writeMu.Unlock()
		db, err := s.sys.getHotDB(ctx, true, s.now())
		if err != nil || db == nil {
			return err
		}
		return fn(db)
	}
	s.sys.writeMu.RLock()
	defer s.sys.writeMu.RUnlock()
	db, err := s.sys.getHotReadDB(ctx, s.now())
	if err != nil || db == nil {
		return err
	}
	return fn(db)
}

// ReclaimOrgHot runs incremental vacuum + WAL truncate checkpoint once on an org's hot.db
// if it exists, allowing SweepAll to coalesce reclamation after pruning all datasets.
func (s *Store) ReclaimOrgHot(ctx context.Context, orgID, orgSlug string) error {
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return err
	}
	defer release()
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	hdb, err := h.getHotDB(ctx, false, s.now())
	if err != nil || hdb == nil {
		return err
	}
	ReclaimDB(ctx, hdb)
	return nil
}

const telemetryPruneChunk = 2000

// deleteInChunksYielding executes a bounded DELETE statement (whose last argument is
// telemetryPruneChunk) in chunks, releasing and re-acquiring mu between full chunks so
// concurrent ingest and read traffic is not starved. Caller MUST hold mu.Lock() on entry;
// mu.Lock() is held on return.
func deleteInChunksYielding(ctx context.Context, mu *sync.RWMutex, db *sql.DB, query string, args ...any) (int64, error) {
	var total int64
	for {
		res, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < telemetryPruneChunk {
			return total, nil
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
			mu.Lock()
			return total, ctx.Err()
		default:
			runtime.Gosched()
		}
		mu.Lock()
	}
}

// WithSystemYear executes fn against telemetry/system/stats-<year>.db.
func (s *Store) WithSystemYear(ctx context.Context, year int, writable bool, fn func(*sql.DB) error) error {
	if writable {
		s.sys.writeMu.Lock()
		defer s.sys.writeMu.Unlock()
	} else {
		s.sys.writeMu.RLock()
		defer s.sys.writeMu.RUnlock()
	}
	db, err := s.sys.getYearDB(ctx, year, writable, s.now())
	if err != nil || db == nil {
		return err
	}
	return fn(db)
}

const backfillDoneKey = "backfill_done_v1"

// IsSystemBackfilled reports whether system node metrics have already been backfilled from the main store.
func (s *Store) IsSystemBackfilled(ctx context.Context) bool {
	var done bool
	_ = s.WithSystemHot(ctx, false, func(db *sql.DB) error {
		done = loadWatermark(ctx, db, backfillDoneKey) > 0
		return nil
	})
	return done
}

// MarkSystemBackfilled records completion of system node metrics backfill in system/hot.db.
func (s *Store) MarkSystemBackfilled(ctx context.Context, now time.Time) error {
	return s.WithSystemHot(ctx, true, func(db *sql.DB) error {
		return saveWatermark(ctx, db, backfillDoneKey, 1, now)
	})
}

// IsOrgBackfilled reports whether an organization's legacy hot telemetry has already been backfilled.
func (s *Store) IsOrgBackfilled(ctx context.Context, orgID, orgSlug string) bool {
	var done bool
	_ = s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		done = loadWatermark(ctx, db, backfillDoneKey) > 0
		return nil
	})
	return done
}

// MarkOrgBackfilled records per-org backfill completion in <org>/hot.db so retries never double-count.
func (s *Store) MarkOrgBackfilled(ctx context.Context, orgID, orgSlug string, now time.Time) error {
	return s.WithOrgHot(ctx, orgID, orgSlug, true, func(db *sql.DB) error {
		return saveWatermark(ctx, db, backfillDoneKey, 1, now)
	})
}
