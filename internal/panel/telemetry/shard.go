// Package telemetry manages physically isolated, hot/warm sharded SQLite storage
// under <DataDir>/telemetry/{system,orgs/<org-slug>}/{hot.db,stats-<YYYY>.db}.
// It never touches berth.db and works identically on SQLite and PostgreSQL panels.
package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/evumi/berth/internal/core"
)

const (
	// ScopeSystem identifies the platform-wide system telemetry directory.
	ScopeSystem = "system"
	// ScopeOrg identifies a tenant-isolated organization telemetry directory.
	ScopeOrg = "org"

	// ShardKindHot is the active rolling hot.db file.
	ShardKindHot = "hot"
	// ShardKindStatsYear is a yearly warm rollup stats-<YYYY>.db under telemetry/.
	ShardKindStatsYear = "stats_year"
	// ShardKindOTelStatsYear is a yearly warm rollup stats-<YYYY>.db under otel/<org-slug>/.
	ShardKindOTelStatsYear = "otel_stats_year"

	// CurrentSchemaVersion is written to telemetry_meta on newly created shards.
	// Bumped whenever new tables, columns or indexes are added so existing shards migrate once
	// when they are opened for writing. Sealed shards never do: a reader of a yearly table asks
	// hasColumn for every column that is younger than version 2.
	CurrentSchemaVersion = 3

	// DefaultSealGrace is how far past UTC Jan 1 00:00 we wait before sealing the prior year
	// so late-arriving data from Dec 31 finishes rolling up first.
	DefaultSealGrace = 24 * time.Hour
)

var (
	// ErrInvalidSlug is returned when an org slug fails strict path-safe validation.
	ErrInvalidSlug = fmt.Errorf("invalid org slug: %w", core.ErrInvalid)
	// ErrOrgMismatch is returned when an existing shard belongs to a different scope/org/kind/year.
	ErrOrgMismatch = fmt.Errorf("telemetry shard metadata mismatch: %w", core.ErrConflict)
	// ErrShardSealed is returned when attempting a writable open on an immutable sealed yearly shard.
	ErrShardSealed = fmt.Errorf("telemetry shard is sealed read-only: %w", core.ErrConflict)

	validOrgSlug  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	yearFileRegex = regexp.MustCompile(`^stats-([0-9]{4})\.db$`)
)

// ShardMeta is stored in every isolated hot/warm SQLite shard's telemetry_meta table.
type ShardMeta struct {
	Scope         string
	OrgID         string
	ShardKind     string
	ShardYear     int
	SchemaVersion int
	Sealed        bool
	SealedAt      time.Time
	CreatedAt     time.Time
}

// ValidateOrgSlug verifies that slug matches ^[a-z0-9][a-z0-9-]{0,62}$ and cannot traverse directories.
func ValidateOrgSlug(slug string) error {
	if strings.ContainsAny(slug, `/\`) || strings.Contains(slug, "..") || !validOrgSlug.MatchString(slug) {
		return ErrInvalidSlug
	}
	return nil
}

// YearFileName returns the canonical filename for a yearly warm shard (e.g. "stats-2026.db").
func YearFileName(year int) string {
	return fmt.Sprintf("stats-%04d.db", year)
}

// ParseYearFileName extracts the 4-digit year from a canonical "stats-YYYY.db" filename.
func ParseYearFileName(name string) (int, bool) {
	m := yearFileRegex.FindStringSubmatch(name)
	if len(m) != 2 {
		return 0, false
	}
	y, err := strconv.Atoi(m[1])
	if err != nil || y < 1970 || y > 9999 {
		return 0, false
	}
	return y, true
}

// ListShardYears returns sorted 4-digit years for all existing stats-YYYY.db files in dir.
func ListShardYears(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var years []int
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if y, ok := ParseYearFileName(e.Name()); ok {
			years = append(years, y)
		}
	}
	sort.Ints(years)
	return years, nil
}

// ExpiredYears returns those years whose final instant (Dec 31 23:59:59 UTC) is strictly
// before now - retentionDays. Keeping the partial oldest boundary year guarantees queries
// across the full retention window never lose the leading days.
func ExpiredYears(years []int, now time.Time, retentionDays int) []int {
	if retentionDays <= 0 || len(years) == 0 {
		return nil
	}
	cutoff := now.UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	var expired []int
	for _, y := range years {
		nextYearStart := time.Date(y+1, time.January, 1, 0, 0, 0, 0, time.UTC)
		if !nextYearStart.After(cutoff) {
			expired = append(expired, y)
		}
	}
	return expired
}

// SealableYears returns years strictly before now.Year() once now is past grace into the new year.
func SealableYears(years []int, now time.Time, grace time.Duration) []int {
	now = now.UTC()
	curYear := now.Year()
	curYearStart := time.Date(curYear, time.January, 1, 0, 0, 0, 0, time.UTC)
	var out []int
	for _, y := range years {
		if y < curYear-1 {
			out = append(out, y)
		} else if y == curYear-1 && !now.Before(curYearStart.Add(grace)) {
			out = append(out, y)
		}
	}
	return out
}

// YearRange returns all calendar years overlapped by [from, to].
func YearRange(from, to time.Time) []int {
	fromY := from.UTC().Year()
	toY := to.UTC().Year()
	if toY < fromY {
		return nil
	}
	out := make([]int, 0, toY-fromY+1)
	for y := fromY; y <= toY; y++ {
		out = append(out, y)
	}
	return out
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

// A panel keeps shards of many organizations open at once and each reader has its own page cache,
// so readers stay small and leave soon after a burst; mmap serves most of their pages anyway.
const (
	readerCache    = "cache_size(-2000)"
	readerMaxOpen  = 4
	readerMaxIdle  = 2
	readerIdleTime = time.Minute
)

// LimitReaders bounds a shard's reader pool.
func LimitReaders(db *sql.DB) {
	db.SetMaxOpenConns(readerMaxOpen)
	db.SetMaxIdleConns(readerMaxIdle)
	db.SetConnMaxIdleTime(readerIdleTime)
}

func openShardReadPool(path string) (*sql.DB, error) {
	if isMemorySQLitePath(path) {
		return nil, nil
	}
	rv := url.Values{}
	rv.Add("_pragma", "busy_timeout(5000)")
	rv.Add("_pragma", "journal_mode(WAL)")
	rv.Add("_pragma", "query_only(1)")
	rv.Add("_pragma", readerCache)
	rv.Add("_pragma", "temp_store(MEMORY)")
	rv.Add("_pragma", "mmap_size(67108864)")
	rdb, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+rv.Encode())
	if err != nil {
		return nil, fmt.Errorf("open reader %s: %w", filepath.Base(path), err)
	}
	LimitReaders(rdb)
	return rdb, nil
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// DBDiskBytes sums the physical size of a SQLite database file plus its -wal and -shm sidecars.
func DBDiskBytes(path string) int64 {
	var total int64
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			total += st.Size()
		}
	}
	return total
}

// ReclaimDB returns freed SQLite pages to the OS and truncates the WAL file.
func ReclaimDB(ctx context.Context, db *sql.DB) {
	if db == nil {
		return
	}
	_, _ = db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	TruncateWAL(ctx, db)
}

// TruncateWAL checkpoints db without waiting out its busy timeout: callers hold the
// organization's write lock, and one long query would otherwise stall ingest for seconds. With a
// reader in the way SQLite still copies what it can, and a later checkpoint truncates the file.
func TruncateWAL(ctx context.Context, db *sql.DB) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	var busy int
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
		return
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout = `+strconv.Itoa(busy))
	}()
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = 100`); err != nil {
		return
	}
	_, _ = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
}

const telemetryMetaDDL = `
CREATE TABLE IF NOT EXISTS telemetry_meta (
	scope          TEXT PRIMARY KEY,
	org_id         TEXT NOT NULL DEFAULT '',
	shard_kind     TEXT NOT NULL,
	shard_year     INTEGER NOT NULL DEFAULT 0,
	schema_version INTEGER NOT NULL,
	sealed         INTEGER NOT NULL DEFAULT 0,
	sealed_at      INTEGER NOT NULL DEFAULT 0,
	created_at     INTEGER NOT NULL
) WITHOUT ROWID;
`

// OpenWritableShard opens (or lazily creates) a writable WAL SQLite shard and verifies its
// telemetry_meta ownership. If the shard is already marked sealed, it returns ErrShardSealed.
func OpenWritableShard(ctx context.Context, path string, expected ShardMeta, create bool, initSchema func(context.Context, *sql.DB) error, now time.Time) (*sql.DB, error) {
	wdb, _, err := openWritableShardSingle(ctx, path, expected, create, initSchema, now)
	return wdb, err
}

// OpenWritableShardPair opens (or lazily creates) a writable WAL SQLite shard with a dedicated
// single-connection writer pool and a 4-connection query_only reader pool, returning both pools
// alongside the verified ShardMeta. For :memory: paths, writeDB and readDB share one pool.
func OpenWritableShardPair(ctx context.Context, path string, expected ShardMeta, create bool, initSchema func(context.Context, *sql.DB) error, now time.Time) (writeDB, readDB *sql.DB, meta ShardMeta, err error) {
	wdb, meta, err := openWritableShardSingle(ctx, path, expected, create, initSchema, now)
	if err != nil {
		return nil, nil, ShardMeta{}, err
	}
	rdb, err := openShardReadPool(path)
	if err != nil {
		_ = wdb.Close()
		return nil, nil, ShardMeta{}, err
	}
	if rdb == nil {
		rdb = wdb
	}
	return wdb, rdb, meta, nil
}

func openWritableShardSingle(ctx context.Context, path string, expected ShardMeta, create bool, initSchema func(context.Context, *sql.DB) error, now time.Time) (*sql.DB, ShardMeta, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	isMem := isMemorySQLitePath(path)
	var existed bool
	var perm os.FileMode
	if !isMem {
		st, statErr := os.Stat(path)
		if statErr == nil && !st.IsDir() {
			existed = true
			perm = st.Mode().Perm()
		}
	}
	if !create && !existed && !isMem {
		return nil, ShardMeta{}, os.ErrNotExist
	}
	if existed {
		// Only pre-read via immutable ro handle when file permissions are read-only (0400 sealed),
		// avoiding a double open on normal writable shards.
		if perm&0o200 == 0 {
			meta, err := ReadShardMeta(ctx, path)
			if err != nil {
				return nil, ShardMeta{}, err
			}
			if err := matchShardMeta(meta, expected); err != nil {
				return nil, ShardMeta{}, err
			}
			if meta.Sealed {
				return nil, ShardMeta{}, ErrShardSealed
			}
		}
	} else if !isMem {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, ShardMeta{}, err
		}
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
		return nil, ShardMeta{}, fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	targetVer := expected.SchemaVersion
	if targetVer <= 0 {
		targetVer = CurrentSchemaVersion
	}

	if !existed {
		failNew := func(cause error) (*sql.DB, ShardMeta, error) {
			_ = db.Close()
			if !isMem {
				_ = os.Remove(path)
				_ = os.Remove(path + "-wal")
				_ = os.Remove(path + "-shm")
			}
			return nil, ShardMeta{}, cause
		}
		if !isMem {
			if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
				return failNew(fmt.Errorf("set auto_vacuum on %s: %w", filepath.Base(path), err))
			}
			if _, err := db.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
				return failNew(fmt.Errorf("set WAL on %s: %w", filepath.Base(path), err))
			}
		}
		if _, err := db.ExecContext(ctx, telemetryMetaDDL); err != nil {
			return failNew(fmt.Errorf("init meta on %s: %w", filepath.Base(path), err))
		}
		if initSchema != nil {
			if err := initSchema(ctx, db); err != nil {
				return failNew(fmt.Errorf("init schema on %s: %w", filepath.Base(path), err))
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO telemetry_meta(scope, org_id, shard_kind, shard_year, schema_version, sealed, sealed_at, created_at)
			VALUES (?, ?, ?, ?, ?, 0, 0, ?)`,
			expected.Scope, expected.OrgID, expected.ShardKind, expected.ShardYear, targetVer, now.Unix()); err != nil {
			return failNew(fmt.Errorf("write telemetry_meta on %s: %w", filepath.Base(path), err))
		}
		if !isMem {
			_ = os.Chmod(path, 0o600)
		}
		meta := ShardMeta{
			Scope:         expected.Scope,
			OrgID:         expected.OrgID,
			ShardKind:     expected.ShardKind,
			ShardYear:     expected.ShardYear,
			SchemaVersion: targetVer,
			CreatedAt:     now,
		}
		return db, meta, nil
	}

	meta, err := verifyMetaOnDB(ctx, db, expected, true)
	if err != nil {
		_ = db.Close()
		return nil, ShardMeta{}, err
	}
	// Gate schema initialization by schema_version so reopening an up-to-date shard pays zero DDL overhead.
	if initSchema != nil && meta.SchemaVersion < targetVer {
		if err := initSchema(ctx, db); err != nil {
			_ = db.Close()
			return nil, ShardMeta{}, fmt.Errorf("ensure schema on %s: %w", filepath.Base(path), err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE telemetry_meta SET schema_version = ?`, targetVer); err != nil {
			_ = db.Close()
			return nil, ShardMeta{}, fmt.Errorf("update schema_version on %s: %w", filepath.Base(path), err)
		}
		meta.SchemaVersion = targetVer
	}
	return db, meta, nil
}

// OpenReadOnlyShard opens an existing shard in read-only mode (using immutable=1 when sealed,
// so no WAL/SHM or lock files are created) and verifies telemetry_meta ownership in a single open.
func OpenReadOnlyShard(ctx context.Context, path string, expected ShardMeta) (*sql.DB, ShardMeta, error) {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ShardMeta{}, os.ErrNotExist
		}
		return nil, ShardMeta{}, err
	}
	if st.IsDir() {
		return nil, ShardMeta{}, os.ErrNotExist
	}

	v := url.Values{}
	v.Set("mode", "ro")
	v.Add("_pragma", "busy_timeout(5000)")
	v.Add("_pragma", "query_only(1)")
	v.Add("_pragma", readerCache)
	v.Add("_pragma", "temp_store(MEMORY)")
	v.Add("_pragma", "mmap_size(67108864)")
	if st.Mode().Perm()&0o200 == 0 && !fileExists(path+"-wal") {
		v.Set("immutable", "1")
	}
	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+v.Encode())
	if err != nil {
		return nil, ShardMeta{}, fmt.Errorf("open ro %s: %w", filepath.Base(path), err)
	}
	if isMemorySQLitePath(path) {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		LimitReaders(db)
	}
	meta, err := scanMeta(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, ShardMeta{}, err
	}
	if err := matchShardMeta(meta, expected); err != nil {
		_ = db.Close()
		return nil, ShardMeta{}, err
	}
	return db, meta, nil
}

// ReadShardMeta inspects telemetry_meta from an existing SQLite shard in read-only mode.
func ReadShardMeta(ctx context.Context, path string) (ShardMeta, error) {
	if !fileExists(path) {
		return ShardMeta{}, os.ErrNotExist
	}
	// If the file is read-only (0400, sealed) and has no WAL sidecar, open with immutable=1
	// so SQLite never tries to create -shm in a read-only state.
	st, err := os.Stat(path)
	if err != nil {
		return ShardMeta{}, err
	}
	v := url.Values{}
	v.Set("mode", "ro")
	v.Add("_pragma", "busy_timeout(5000)")
	if st.Mode().Perm()&0o200 == 0 && !fileExists(path+"-wal") {
		v.Set("immutable", "1")
	}
	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+v.Encode())
	if err != nil {
		return ShardMeta{}, fmt.Errorf("open meta %s: %w", filepath.Base(path), err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	return scanMeta(ctx, db)
}

func scanMeta(ctx context.Context, db *sql.DB) (ShardMeta, error) {
	var m ShardMeta
	var sealedInt int
	var sealedAt, createdAt int64
	err := db.QueryRowContext(ctx, `SELECT scope, org_id, shard_kind, shard_year, schema_version, sealed, sealed_at, created_at FROM telemetry_meta LIMIT 1`).Scan(
		&m.Scope, &m.OrgID, &m.ShardKind, &m.ShardYear, &m.SchemaVersion, &sealedInt, &sealedAt, &createdAt,
	)
	if err != nil {
		return ShardMeta{}, fmt.Errorf("read telemetry_meta: %w", ErrOrgMismatch)
	}
	m.Sealed = sealedInt != 0
	if sealedAt > 0 {
		m.SealedAt = time.Unix(sealedAt, 0).UTC()
	}
	if createdAt > 0 {
		m.CreatedAt = time.Unix(createdAt, 0).UTC()
	}
	return m, nil
}

func matchShardMeta(got, want ShardMeta) error {
	if want.Scope != "" && got.Scope != want.Scope {
		return ErrOrgMismatch
	}
	if want.OrgID != "" && got.OrgID != want.OrgID {
		return ErrOrgMismatch
	}
	if want.Scope == ScopeSystem && got.OrgID != "" {
		return ErrOrgMismatch
	}
	if want.ShardKind != "" && got.ShardKind != want.ShardKind {
		return ErrOrgMismatch
	}
	if want.ShardYear != 0 && got.ShardYear != want.ShardYear {
		return ErrOrgMismatch
	}
	return nil
}

func verifyMetaOnDB(ctx context.Context, db *sql.DB, want ShardMeta, rejectSealed bool) (ShardMeta, error) {
	got, err := scanMeta(ctx, db)
	if err != nil {
		return ShardMeta{}, err
	}
	if err := matchShardMeta(got, want); err != nil {
		return ShardMeta{}, err
	}
	if rejectSealed && got.Sealed {
		return got, ErrShardSealed
	}
	return got, nil
}

// ShardFullySealed reports whether a shard has finished every phase of sealing
// (telemetry_meta.sealed = 1, no lingering -wal sidecar, and 0400 permissions).
// Shards interrupted mid-seal return false so callers invoke SealShard recovery.
func ShardFullySealed(path string, meta ShardMeta) bool {
	if !meta.Sealed || fileExists(path+"-wal") {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().Perm() == 0o400
}

// SealShard marks a yearly shard sealed=1, checkpoints WAL, switches journal_mode to DELETE,
// runs VACUUM to produce a compact single-file SQLite database, removes any WAL/SHM sidecars,
// and sets permissions to 0400. Callers must ensure no other connections to path remain open.
// Sealing an already-sealed shard is idempotent and returns nil.
func SealShard(ctx context.Context, path string, expected ShardMeta, now time.Time) error {
	if !fileExists(path) {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	meta, err := ReadShardMeta(ctx, path)
	if err != nil {
		return err
	}
	if err := matchShardMeta(meta, expected); err != nil {
		return err
	}
	if meta.Sealed {
		st, statErr := os.Stat(path)
		if statErr == nil && !fileExists(path+"-wal") && st.Mode().Perm() == 0o400 {
			_ = os.Remove(path + "-shm")
			return nil
		}
		// Previous seal was interrupted before WAL checkpoint / DELETE / chmod 0400:
		// restore write permission temporarily so SQLite finishes checkpointing safely.
		if statErr == nil && st.Mode().Perm()&0o200 == 0 {
			if err := os.Chmod(path, 0o600); err != nil {
				return fmt.Errorf("chmod for seal recovery %s: %w", filepath.Base(path), err)
			}
		}
	}

	v := url.Values{}
	v.Add("_pragma", "busy_timeout(5000)")
	v.Add("_pragma", "synchronous(FULL)")
	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+v.Encode())
	if err != nil {
		return fmt.Errorf("seal open %s: %w", filepath.Base(path), err)
	}
	db.SetMaxOpenConns(1)

	closeErr := func(cause error) error {
		_ = db.Close()
		return cause
	}
	if !meta.Sealed {
		if _, err := db.ExecContext(ctx, `UPDATE telemetry_meta SET sealed = 1, sealed_at = ?`, now.Unix()); err != nil {
			return closeErr(fmt.Errorf("mark sealed %s: %w", filepath.Base(path), err))
		}
	}
	var busy, logPages, checkpointed int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed); err != nil {
		return closeErr(fmt.Errorf("checkpoint %s: %w", filepath.Base(path), err))
	}
	if busy != 0 || logPages != checkpointed {
		return closeErr(fmt.Errorf("checkpoint incomplete on %s (busy=%d log=%d checkpointed=%d)", filepath.Base(path), busy, logPages, checkpointed))
	}
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&mode); err != nil {
		return closeErr(fmt.Errorf("journal_mode DELETE %s: %w", filepath.Base(path), err))
	}
	if !strings.EqualFold(mode, "delete") {
		return closeErr(fmt.Errorf("journal_mode remained %q on %s", mode, filepath.Base(path)))
	}
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		return closeErr(fmt.Errorf("vacuum %s: %w", filepath.Base(path), err))
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("close sealed %s: %w", filepath.Base(path), err)
	}
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
	if err := os.Chmod(path, 0o400); err != nil {
		return fmt.Errorf("chmod sealed %s: %w", filepath.Base(path), err)
	}
	return nil
}

// PurgeSealedShard removes rows from a sealed (0400) yearly SQLite shard while keeping it
// compact and read-only afterward. It first performs a read-only check via hasRows so shards
// containing no matching data are left completely untouched. Callers must close any pooled
// connections to path before calling PurgeSealedShard.
func PurgeSealedShard(
	ctx context.Context,
	path string,
	expected ShardMeta,
	hasRows func(ctx context.Context, ro *sql.DB) (bool, error),
	purgeTx func(ctx context.Context, tx *sql.Tx) error,
) error {
	if !fileExists(path) {
		return nil
	}
	ro, meta, err := OpenReadOnlyShard(ctx, path, expected)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	found, err := hasRows(ctx, ro)
	_ = ro.Close()
	if err != nil {
		return err
	}
	if !found {
		return nil
	}

	restoreSealed := func() {
		if meta.Sealed && !fileExists(path+"-wal") {
			_ = os.Chmod(path, 0o400)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod rw for purge %s: %w", filepath.Base(path), err)
	}
	v := url.Values{}
	v.Add("_pragma", "busy_timeout(5000)")
	v.Add("_pragma", "synchronous(FULL)")
	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+v.Encode())
	if err != nil {
		restoreSealed()
		return fmt.Errorf("open sealed shard for purge %s: %w", filepath.Base(path), err)
	}
	db.SetMaxOpenConns(1)
	closeErr := func(cause error) error {
		_ = db.Close()
		restoreSealed()
		return cause
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return closeErr(err)
	}
	if err := purgeTx(ctx, tx); err != nil {
		_ = tx.Rollback()
		return closeErr(err)
	}
	if err := tx.Commit(); err != nil {
		return closeErr(err)
	}

	var busy, logPages, checkpointed int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed); err != nil {
		return closeErr(fmt.Errorf("wal_checkpoint purge %s: %w", filepath.Base(path), err))
	}
	if busy != 0 || logPages != checkpointed {
		return closeErr(fmt.Errorf("wal_checkpoint incomplete on %s (busy=%d log=%d checkpointed=%d)", filepath.Base(path), busy, logPages, checkpointed))
	}
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&journalMode); err != nil {
		return closeErr(fmt.Errorf("journal_mode delete purge %s: %w", filepath.Base(path), err))
	}
	if !strings.EqualFold(journalMode, "delete") {
		return closeErr(fmt.Errorf("journal_mode purge %s = %q, want delete", filepath.Base(path), journalMode))
	}
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		return closeErr(fmt.Errorf("vacuum purge %s: %w", filepath.Base(path), err))
	}
	if err := db.Close(); err != nil {
		restoreSealed()
		return err
	}
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
	if meta.Sealed {
		if err := os.Chmod(path, 0o400); err != nil {
			return fmt.Errorf("re-seal chmod 0400 %s: %w", filepath.Base(path), err)
		}
	}
	return nil
}
