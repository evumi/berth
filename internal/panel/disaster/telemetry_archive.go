package disaster

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	maxArchiveFiles       = 16384
	maxWarmStateBytes     = 1 << 20
	maxColdManifestBytes  = 16 << 20
	manifestKindTelemetry = "telemetry"
)

var (
	coldDayDirRegex   = regexp.MustCompile(`^dt=[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	coldDayUTCRegex   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	coldPartFileRegex = regexp.MustCompile(`^part-[0-9]{4,8}\.parquet(\.berth)?$`)
	sha256HexRegex    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// CreateOptions controls optional telemetry and cold archive data included in a .bdr backup.
// The zero value includes 3-year warm shards (telemetry/**/stats-<YYYY>.db and
// otel/<slug>/stats-<YYYY>.db) while skipping high-churn hot working databases and cold archives.
type CreateOptions struct {
	ExcludeTelemetry    bool // skip all telemetry/ and otel/ warm & hot shards
	IncludeHotTelemetry bool // also snapshot active hot.db, otel/<slug>/metrics.db, and otel/<slug>/traces.db
	IncludeColdArchive  bool // also include local archive/orgs/<slug>/... Parquet files
}

// isTelemetryOrArchivePath strictly allows canonical telemetry, OTel, and cold archive relative
// slash paths. WAL/SHM/journal files, tmp files, unknown filenames, and traversal segments are
// rejected. Note: hot.db, metrics.db, traces.db, and archive/ are only staged when explicitly
// enabled via CreateOptions.
func isTelemetryOrArchivePath(name string) bool {
	if !fs.ValidPath(name) || strings.Contains(name, "\\") {
		return false
	}
	parts := strings.Split(name, "/")
	switch parts[0] {
	case "telemetry":
		if len(parts) == 3 && parts[1] == "system" {
			if parts[2] == "hot.db" {
				return true
			}
			_, ok := telemetry.ParseYearFileName(parts[2])
			return ok
		}
		if len(parts) == 4 && parts[1] == "orgs" {
			if telemetry.ValidateOrgSlug(parts[2]) != nil {
				return false
			}
			if parts[3] == "hot.db" {
				return true
			}
			_, ok := telemetry.ParseYearFileName(parts[3])
			return ok
		}
		return false
	case "otel":
		if len(parts) == 3 {
			if telemetry.ValidateOrgSlug(parts[1]) != nil {
				return false
			}
			if parts[2] == "metrics.db" || parts[2] == "traces.db" || parts[2] == "warm-state.json" {
				return true
			}
			_, ok := telemetry.ParseYearFileName(parts[2])
			return ok
		}
		return false
	case "archive":
		return isColdArchivePath(parts)
	default:
		return false
	}
}

func isColdArchivePath(parts []string) bool {
	if len(parts) < 4 || parts[0] != "archive" || parts[1] != "orgs" {
		return false
	}
	if telemetry.ValidateOrgSlug(parts[2]) != nil {
		return false
	}
	if len(parts) == 4 && parts[3] == "manifest.json" {
		return true
	}
	if len(parts) == 6 && slices.Contains(core.ColdArchiveDatasets, parts[3]) {
		return coldDayDirRegex.MatchString(parts[4]) && coldPartFileRegex.MatchString(parts[5])
	}
	return false
}

func openReadOnlyDB(path string) (*sql.DB, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	v := url.Values{"mode": {"ro"}}
	if st.Mode().Perm()&0o222 == 0 {
		v.Set("immutable", "1")
	} else {
		v.Set("_pragma", "busy_timeout(5000)")
	}
	u.RawQuery = v.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func rejectSymlinkComponents(root, rel string) error {
	cur := root
	for part := range strings.SplitSeq(rel, "/") {
		cur = filepath.Join(cur, part)
		if st, err := os.Lstat(cur); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlinks are not allowed in recovery material")
		}
	}
	return nil
}

// stageSQLiteShard copies a sealed 0400 shard directly (fast path) or snapshots a writable shard
// cleanly via VACUUM INTO so WAL pages are folded into a standalone file.
func stageSQLiteShard(ctx context.Context, src, dst string, checkSealed bool) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("telemetry shard must be a regular file")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if checkSealed {
		// Fast-copy sealed shards ONLY when metadata is sealed, permissions are 0400,
		// AND no lingering -wal sidecar exists (otherwise VACUUM INTO folds WAL safely).
		if _, walErr := os.Lstat(src + "-wal"); errors.Is(walErr, os.ErrNotExist) && st.Mode().Perm() == 0o400 {
			if meta, err := telemetry.ReadShardMeta(ctx, src); err == nil && meta.Sealed {
				return copyPrivate(src, dst)
			}
		}
	}
	if err := snapshotDB(ctx, src, dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
}

// HasLocalColdArchive reports whether dataDir/archive/orgs contains at least one canonical local
// cold Parquet partition file. Callers use this to warn operators running default backups without
// --include-cold-archive when local cold archives exist on disk.
func HasLocalColdArchive(dataDir string) bool {
	if rejectSymlinkComponents(dataDir, "archive/orgs") != nil {
		return false
	}
	archDir := filepath.Join(dataDir, "archive", "orgs")
	if _, err := os.Lstat(archDir); err != nil {
		return false
	}
	found := false
	errFound := errors.New("found")
	_ = filepath.WalkDir(archDir, func(path string, e fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if e.Type()&os.ModeSymlink != 0 {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if e.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dataDir, path)
		if err != nil {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 6 && isColdArchivePath(parts) {
			found = true
			return errFound
		}
		return nil
	})
	return found
}

// stageTelemetryTree stages warm telemetry/OTel shards (and optional hot/cold data) from dataDir
// into stage. It returns a per-tier summary of staged files.
func stageTelemetryTree(ctx context.Context, dataDir, stage string, opts CreateOptions) (TelemetrySummary, error) {
	var summary TelemetrySummary
	if !opts.ExcludeTelemetry {
		// 1. telemetry/system/{stats-YYYY.db, optional hot.db}
		if err := rejectSymlinkComponents(dataDir, "telemetry/system"); err != nil {
			return TelemetrySummary{}, err
		}
		sysDir := filepath.Join(dataDir, "telemetry", "system")
		if entries, err := os.ReadDir(sysDir); err == nil {
			for _, e := range entries {
				if ctx.Err() != nil {
					return TelemetrySummary{}, ctx.Err()
				}
				if e.Type()&os.ModeSymlink != 0 {
					return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
				}
				if e.IsDir() {
					continue
				}
				name := e.Name()
				_, isYear := telemetry.ParseYearFileName(name)
				isHot := name == "hot.db" && opts.IncludeHotTelemetry
				if !isYear && !isHot {
					continue
				}
				src := filepath.Join(sysDir, name)
				dst := filepath.Join(stage, "telemetry", "system", name)
				if err := stageSQLiteShard(ctx, src, dst, isYear); err != nil {
					return TelemetrySummary{}, fmt.Errorf("snapshot telemetry/system/%s: %w", name, err)
				}
				if isHot {
					summary.Hot = true
					summary.HotFiles++
				} else {
					summary.Warm = true
					summary.WarmFiles++
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return TelemetrySummary{}, err
		}

		// 2. telemetry/orgs/<slug>/{stats-YYYY.db, optional hot.db}
		if err := rejectSymlinkComponents(dataDir, "telemetry/orgs"); err != nil {
			return TelemetrySummary{}, err
		}
		orgsDir := filepath.Join(dataDir, "telemetry", "orgs")
		if orgEntries, err := os.ReadDir(orgsDir); err == nil {
			for _, oe := range orgEntries {
				if ctx.Err() != nil {
					return TelemetrySummary{}, ctx.Err()
				}
				if oe.Type()&os.ModeSymlink != 0 {
					return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
				}
				if !oe.IsDir() {
					continue
				}
				slug := oe.Name()
				if telemetry.ValidateOrgSlug(slug) != nil {
					continue
				}
				orgPath := filepath.Join(orgsDir, slug)
				entries, err := os.ReadDir(orgPath)
				if err != nil {
					return TelemetrySummary{}, err
				}
				for _, e := range entries {
					if e.Type()&os.ModeSymlink != 0 {
						return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
					}
					if e.IsDir() {
						continue
					}
					name := e.Name()
					_, isYear := telemetry.ParseYearFileName(name)
					isHot := name == "hot.db" && opts.IncludeHotTelemetry
					if !isYear && !isHot {
						continue
					}
					src := filepath.Join(orgPath, name)
					dst := filepath.Join(stage, "telemetry", "orgs", slug, name)
					if err := stageSQLiteShard(ctx, src, dst, isYear); err != nil {
						return TelemetrySummary{}, fmt.Errorf("snapshot telemetry/orgs/%s/%s: %w", slug, name, err)
					}
					if isHot {
						summary.Hot = true
						summary.HotFiles++
					} else {
						summary.Warm = true
						summary.WarmFiles++
					}
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return TelemetrySummary{}, err
		}

		// 3. otel/<slug>/{stats-YYYY.db, warm-state.json, optional metrics.db & traces.db}
		if err := rejectSymlinkComponents(dataDir, "otel"); err != nil {
			return TelemetrySummary{}, err
		}
		otelDir := filepath.Join(dataDir, "otel")
		if orgEntries, err := os.ReadDir(otelDir); err == nil {
			for _, oe := range orgEntries {
				if ctx.Err() != nil {
					return TelemetrySummary{}, ctx.Err()
				}
				if oe.Type()&os.ModeSymlink != 0 {
					return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
				}
				if !oe.IsDir() {
					continue
				}
				slug := oe.Name()
				if telemetry.ValidateOrgSlug(slug) != nil {
					continue
				}
				orgPath := filepath.Join(otelDir, slug)
				entries, err := os.ReadDir(orgPath)
				if err != nil {
					return TelemetrySummary{}, err
				}
				for _, e := range entries {
					if e.Type()&os.ModeSymlink != 0 {
						return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
					}
					if e.IsDir() {
						continue
					}
					name := e.Name()
					_, isYear := telemetry.ParseYearFileName(name)
					isState := name == "warm-state.json"
					isHotOTel := (name == "metrics.db" || name == "traces.db") && opts.IncludeHotTelemetry
					if !isYear && !isState && !isHotOTel {
						continue
					}
					src := filepath.Join(orgPath, name)
					dst := filepath.Join(stage, "otel", slug, name)
					if isState {
						if err := copyPrivate(src, dst); err != nil {
							return TelemetrySummary{}, fmt.Errorf("copy otel/%s/%s: %w", slug, name, err)
						}
					} else {
						if err := stageSQLiteShard(ctx, src, dst, isYear); err != nil {
							return TelemetrySummary{}, fmt.Errorf("snapshot otel/%s/%s: %w", slug, name, err)
						}
					}
					if isHotOTel {
						summary.Hot = true
						summary.HotFiles++
					} else {
						summary.Warm = true
						summary.WarmFiles++
					}
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return TelemetrySummary{}, err
		}
	}

	// 4. Optional local cold archive files: archive/orgs/<slug>/...
	// Stage only manifest.json and partitions listed in each org's manifest so orphaned or
	// pending-delete files left after an interrupted purge cannot break backup creation.
	if opts.IncludeColdArchive {
		if err := rejectSymlinkComponents(dataDir, "archive/orgs"); err != nil {
			return TelemetrySummary{}, err
		}
		archDir := filepath.Join(dataDir, "archive", "orgs")
		entries, err := os.ReadDir(archDir)
		if err == nil {
			for _, e := range entries {
				if ctx.Err() != nil {
					return TelemetrySummary{}, ctx.Err()
				}
				if e.Type()&os.ModeSymlink != 0 {
					return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
				}
				if !e.IsDir() {
					continue
				}
				slug := e.Name()
				if telemetry.ValidateOrgSlug(slug) != nil {
					continue
				}
				mfRel := filepath.Join("archive", "orgs", slug, "manifest.json")
				if err := rejectSymlinkComponents(dataDir, filepath.ToSlash(mfRel)); err != nil {
					return TelemetrySummary{}, err
				}
				mfSrc := filepath.Join(dataDir, mfRel)
				if _, lerr := os.Lstat(mfSrc); errors.Is(lerr, os.ErrNotExist) {
					continue
				} else if lerr != nil {
					return TelemetrySummary{}, lerr
				}
				rawMF, rerr := readBoundedFile(mfSrc, maxColdManifestBytes)
				if rerr != nil {
					return TelemetrySummary{}, fmt.Errorf("read cold archive manifest %s: %w", slug, rerr)
				}
				var mf struct {
					Partitions []struct {
						Dataset      string `json:"dataset"`
						DayUTC       string `json:"day_utc"`
						Part         string `json:"part"`
						LocalPresent bool   `json:"local_present"`
					} `json:"partitions"`
				}
				if uerr := json.Unmarshal(rawMF, &mf); uerr != nil {
					return TelemetrySummary{}, fmt.Errorf("parse cold archive manifest %s: %w", slug, uerr)
				}
				if err := copyPrivate(mfSrc, filepath.Join(stage, mfRel)); err != nil {
					return TelemetrySummary{}, err
				}
				summary.Cold = true
				summary.ColdFiles++

				seenParts := make(map[string]bool, len(mf.Partitions))
				for _, p := range mf.Partitions {
					if ctx.Err() != nil {
						return TelemetrySummary{}, ctx.Err()
					}
					partSlash := "archive/orgs/" + slug + "/" + p.Dataset + "/dt=" + p.DayUTC + "/" + p.Part
					if !isColdArchivePath(strings.Split(partSlash, "/")) {
						return TelemetrySummary{}, fmt.Errorf("invalid cold archive partition path %s in manifest %s", partSlash, slug)
					}
					if seenParts[partSlash] {
						continue
					}
					seenParts[partSlash] = true
					partRel := filepath.FromSlash(partSlash)
					if err := rejectSymlinkComponents(dataDir, partSlash); err != nil {
						return TelemetrySummary{}, err
					}
					partSrc := filepath.Join(dataDir, partRel)
					st, serr := os.Lstat(partSrc)
					if errors.Is(serr, os.ErrNotExist) {
						if p.LocalPresent {
							return TelemetrySummary{}, fmt.Errorf("cold archive partition %s marked local_present but missing", partSlash)
						}
						continue
					}
					if serr != nil {
						return TelemetrySummary{}, serr
					}
					if st.Mode()&os.ModeSymlink != 0 {
						return TelemetrySummary{}, errors.New("symlinks are not allowed in recovery material")
					}
					if !st.Mode().IsRegular() {
						continue
					}
					if err := copyPrivate(partSrc, filepath.Join(stage, partRel)); err != nil {
						return TelemetrySummary{}, err
					}
					summary.ColdFiles++
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return TelemetrySummary{}, err
		}
	}
	return summary, nil
}

// validateTelemetryTree checks SQLite integrity (PRAGMA quick_check), tenant metadata ownership,
// and cold archive manifest/SHA-256 consistency on every telemetry/otel/archive file in dir.
// When orgIDBySlug is non-nil (control-plane restore), every org shard's org_id must match berth.db.
func validateTelemetryTree(ctx context.Context, dir string, orgIDBySlug map[string]string) error {
	coldManifests := map[string]string{}
	coldFilesByOrg := map[string]map[string]string{}
	for _, root := range []string{"telemetry", "otel", "archive"} {
		base := filepath.Join(dir, root)
		if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		err := filepath.WalkDir(base, func(path string, e fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if e.Type()&os.ModeSymlink != 0 {
				return errors.New("symlinks are not allowed in telemetry material")
			}
			if e.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			slash := filepath.ToSlash(rel)
			if !isTelemetryOrArchivePath(slash) {
				return fmt.Errorf("unexpected telemetry recovery file %s", slash)
			}
			parts := strings.Split(slash, "/")
			switch parts[0] {
			case "archive":
				slug := parts[2]
				if len(parts) == 4 && parts[3] == "manifest.json" {
					coldManifests[slug] = path
				} else if len(parts) == 6 {
					if coldFilesByOrg[slug] == nil {
						coldFilesByOrg[slug] = map[string]string{}
					}
					coldFilesByOrg[slug][parts[3]+"/"+parts[4]+"/"+parts[5]] = path
				}
				return nil
			case "otel":
				if parts[2] == "warm-state.json" {
					if orgIDBySlug != nil {
						if _, ok := orgIDBySlug[parts[1]]; !ok {
							return fmt.Errorf("otel warm state %s belongs to unknown organization", slash)
						}
					}
					if err := validateOTelWarmState(path); err != nil {
						return fmt.Errorf("invalid otel warm state %s: %w", slash, err)
					}
					return nil
				}
				if err := quickCheckSQLite(ctx, path); err != nil {
					return fmt.Errorf("corrupt shard %s: %w", slash, err)
				}
				if parts[2] == "metrics.db" || parts[2] == "traces.db" {
					return verifyOTelDBOwnership(ctx, path, parts[1], parts[2], orgIDBySlug)
				}
				if year, ok := telemetry.ParseYearFileName(parts[2]); ok {
					return verifyShardOwnership(ctx, path, telemetry.ScopeOrg, parts[1], telemetry.ShardKindOTelStatsYear, year, orgIDBySlug)
				}
				return nil
			case "telemetry":
				if err := quickCheckSQLite(ctx, path); err != nil {
					return fmt.Errorf("corrupt shard %s: %w", slash, err)
				}
				if parts[1] == "system" {
					if parts[2] == "hot.db" {
						return verifyShardOwnership(ctx, path, telemetry.ScopeSystem, "", telemetry.ShardKindHot, 0, nil)
					}
					year, _ := telemetry.ParseYearFileName(parts[2])
					return verifyShardOwnership(ctx, path, telemetry.ScopeSystem, "", telemetry.ShardKindStatsYear, year, nil)
				}
				slug := parts[2]
				if parts[3] == "hot.db" {
					return verifyShardOwnership(ctx, path, telemetry.ScopeOrg, slug, telemetry.ShardKindHot, 0, orgIDBySlug)
				}
				year, _ := telemetry.ParseYearFileName(parts[3])
				return verifyShardOwnership(ctx, path, telemetry.ScopeOrg, slug, telemetry.ShardKindStatsYear, year, orgIDBySlug)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// Verify cold archive manifests and cross-check every staged cold Parquet partition SHA-256.
	coldSlugsMap := map[string]struct{}{}
	for slug := range coldManifests {
		coldSlugsMap[slug] = struct{}{}
	}
	for slug := range coldFilesByOrg {
		coldSlugsMap[slug] = struct{}{}
	}
	coldSlugs := make([]string, 0, len(coldSlugsMap))
	for slug := range coldSlugsMap {
		coldSlugs = append(coldSlugs, slug)
	}
	sort.Strings(coldSlugs)
	for _, slug := range coldSlugs {
		mPath, ok := coldManifests[slug]
		if !ok {
			return fmt.Errorf("cold archive for org %s is missing manifest.json", slug)
		}
		if err := validateColdArchiveOrg(mPath, slug, coldFilesByOrg[slug], orgIDBySlug); err != nil {
			return fmt.Errorf("invalid cold archive for org %s: %w", slug, err)
		}
	}
	return nil
}

func quickCheckSQLite(ctx context.Context, path string) error {
	db, err := openReadOnlyDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("integrity check failed")
	}
	return nil
}

func verifyShardOwnership(ctx context.Context, path, scope, slug, kind string, year int, orgIDBySlug map[string]string) error {
	meta, err := telemetry.ReadShardMeta(ctx, path)
	if err != nil {
		return fmt.Errorf("missing shard metadata: %w", err)
	}
	if meta.Scope != scope || meta.ShardKind != kind || meta.ShardYear != year {
		return errors.New("telemetry shard metadata mismatch")
	}
	if scope == telemetry.ScopeSystem {
		if meta.OrgID != "" {
			return errors.New("system telemetry shard must not carry an org_id")
		}
		return nil
	}
	if meta.OrgID == "" {
		return errors.New("org telemetry shard missing org_id")
	}
	if orgIDBySlug != nil {
		expectedID, ok := orgIDBySlug[slug]
		if !ok || meta.OrgID != expectedID {
			return errors.New("telemetry shard org_id does not match berth.db organization")
		}
	}
	return nil
}

func verifyOTelDBOwnership(ctx context.Context, path, slug, dbName string, orgIDBySlug map[string]string) error {
	db, err := openReadOnlyDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var gotOrgID string
	if err := db.QueryRowContext(ctx, `SELECT org_id FROM otel_meta LIMIT 1`).Scan(&gotOrgID); err != nil || gotOrgID == "" {
		return fmt.Errorf("otel %s shard missing otel_meta org_id", dbName)
	}
	if orgIDBySlug != nil {
		expectedID, ok := orgIDBySlug[slug]
		if !ok || gotOrgID != expectedID {
			return fmt.Errorf("otel %s shard org_id does not match berth.db organization", dbName)
		}
	}
	return nil
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d byte limit", maxBytes)
	}
	return b, nil
}

func validateOTelWarmState(path string) error {
	b, err := readBoundedFile(path, maxWarmStateBytes)
	if err != nil {
		return err
	}
	var st struct {
		REDWatermark         int64   `json:"red_watermark"`
		ErrorWatermark       int64   `json:"error_watermark"`
		REDHotPrunedBefore   int64   `json:"red_hot_pruned_before"`
		ErrorHotPrunedBefore int64   `json:"error_hot_pruned_before"`
		REDDirtyDays         []int64 `json:"red_dirty_days"`
		ErrorDirtyDays       []int64 `json:"error_dirty_days"`
	}
	return json.Unmarshal(b, &st)
}

func validateColdArchiveOrg(path, slug string, diskFiles map[string]string, orgIDBySlug map[string]string) error {
	b, err := readBoundedFile(path, maxColdManifestBytes)
	if err != nil {
		return err
	}
	var mf struct {
		OrgID      string `json:"org_id"`
		OrgSlug    string `json:"org_slug"`
		Partitions []struct {
			OrgID        string `json:"org_id"`
			OrgSlug      string `json:"org_slug"`
			Dataset      string `json:"dataset"`
			DayUTC       string `json:"day_utc"`
			Part         string `json:"part"`
			Encrypted    bool   `json:"encrypted"`
			SizeBytes    int64  `json:"size_bytes"`
			SHA256       string `json:"sha256"`
			LocalPresent bool   `json:"local_present"`
			RemoteKey    string `json:"remote_key"`
			RemoteSynced bool   `json:"remote_synced"`
		} `json:"partitions"`
		PendingPurges []struct {
			ServiceID string `json:"service_id"`
			ProjectID string `json:"project_id"`
		} `json:"pending_purges"`
		PendingDeletes []struct {
			Dataset   string `json:"dataset"`
			DayUTC    string `json:"day_utc"`
			Part      string `json:"part"`
			RemoteKey string `json:"remote_key"`
		} `json:"pending_deletes"`
	}
	if err := json.Unmarshal(b, &mf); err != nil {
		return err
	}
	if mf.OrgID == "" {
		return errors.New("missing org_id")
	}
	if mf.OrgSlug != "" && mf.OrgSlug != slug {
		return errors.New("org_slug mismatch")
	}
	if orgIDBySlug != nil {
		expectedID, ok := orgIDBySlug[slug]
		if !ok || mf.OrgID != expectedID {
			return errors.New("org_id does not match berth.db organization")
		}
	}
	for _, pp := range mf.PendingPurges {
		if strings.TrimSpace(pp.ServiceID) == "" && strings.TrimSpace(pp.ProjectID) == "" {
			return errors.New("invalid pending_purges entry: missing service_id and project_id")
		}
	}
	for _, pd := range mf.PendingDeletes {
		if !slices.Contains(core.ColdArchiveDatasets, pd.Dataset) {
			return errors.New("invalid pending_deletes dataset")
		}
		if !coldDayUTCRegex.MatchString(pd.DayUTC) {
			return errors.New("invalid pending_deletes day_utc")
		}
		if _, err := time.Parse("2006-01-02", pd.DayUTC); err != nil {
			return errors.New("invalid pending_deletes calendar day_utc")
		}
		if !coldPartFileRegex.MatchString(pd.Part) {
			return errors.New("invalid pending_deletes filename")
		}
		if pd.RemoteKey != "" {
			if strings.Contains(pd.RemoteKey, "\\") || strings.Contains(pd.RemoteKey, "..") ||
				strings.HasPrefix(pd.RemoteKey, "/") || !fs.ValidPath(pd.RemoteKey) {
				return errors.New("invalid pending_deletes remote_key")
			}
			wantRel := "orgs/" + slug + "/" + pd.Dataset + "/dt=" + pd.DayUTC + "/" + pd.Part
			if pd.RemoteKey != wantRel && !strings.HasSuffix(pd.RemoteKey, "/"+wantRel) {
				return errors.New("pending_deletes remote_key out of org scope")
			}
		}
	}
	type expectedPart struct {
		sha256    string
		sizeBytes int64
	}
	expected := make(map[string]expectedPart, len(mf.Partitions))
	for _, p := range mf.Partitions {
		if p.OrgID != mf.OrgID {
			return errors.New("partition org_id mismatch")
		}
		if p.OrgSlug != "" && p.OrgSlug != slug {
			return errors.New("partition org_slug mismatch")
		}
		if !slices.Contains(core.ColdArchiveDatasets, p.Dataset) {
			return errors.New("invalid partition dataset")
		}
		if !coldDayUTCRegex.MatchString(p.DayUTC) {
			return errors.New("invalid partition day_utc")
		}
		if _, err := time.Parse("2006-01-02", p.DayUTC); err != nil {
			return errors.New("invalid partition calendar day_utc")
		}
		if !coldPartFileRegex.MatchString(p.Part) {
			return errors.New("invalid partition filename")
		}
		if p.Encrypted != strings.HasSuffix(p.Part, ".parquet.berth") {
			return errors.New("partition encrypted flag does not match filename extension")
		}
		if !sha256HexRegex.MatchString(p.SHA256) {
			return errors.New("invalid partition sha256")
		}
		if p.SizeBytes < 0 {
			return errors.New("invalid partition size_bytes")
		}
		if p.RemoteKey != "" {
			if strings.Contains(p.RemoteKey, "\\") || strings.Contains(p.RemoteKey, "..") ||
				strings.HasPrefix(p.RemoteKey, "/") || !fs.ValidPath(p.RemoteKey) {
				return errors.New("invalid partition remote_key")
			}
			wantRel := "orgs/" + slug + "/" + p.Dataset + "/dt=" + p.DayUTC + "/" + p.Part
			if p.RemoteKey != wantRel && !strings.HasSuffix(p.RemoteKey, "/"+wantRel) {
				return errors.New("partition remote_key out of org scope")
			}
		}
		rel := p.Dataset + "/dt=" + p.DayUTC + "/" + p.Part
		if _, dup := expected[rel]; dup {
			return fmt.Errorf("duplicate partition entry %s", rel)
		}
		expected[rel] = expectedPart{sha256: p.SHA256, sizeBytes: p.SizeBytes}
		if p.LocalPresent {
			if _, ok := diskFiles[rel]; !ok {
				return fmt.Errorf("partition %s marked local_present but file is missing", rel)
			}
		}
	}
	for rel, fullPath := range diskFiles {
		exp, ok := expected[rel]
		if !ok {
			return fmt.Errorf("unexpected cold partition %s not listed in manifest", rel)
		}
		got, err := digestFile(fullPath)
		if err != nil {
			return fmt.Errorf("hash cold partition %s: %w", rel, err)
		}
		if got.SHA256 != exp.sha256 {
			return fmt.Errorf("cold partition %s sha256 mismatch", rel)
		}
		if exp.sizeBytes > 0 && got.Size != exp.sizeBytes {
			return fmt.Errorf("cold partition %s size mismatch", rel)
		}
	}
	return nil
}

// sealRestoredShards sets 0400 permissions on restored warm shards whose telemetry_meta.sealed is 1.
func sealRestoredShards(ctx context.Context, dir string) error {
	for _, root := range []string{"telemetry", "otel"} {
		base := filepath.Join(dir, root)
		if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		err := filepath.WalkDir(base, func(path string, e fs.DirEntry, walkErr error) error {
			if walkErr != nil || e.IsDir() {
				return walkErr
			}
			if _, ok := telemetry.ParseYearFileName(e.Name()); !ok {
				return nil
			}
			meta, err := telemetry.ReadShardMeta(ctx, path)
			if err != nil {
				return fmt.Errorf("read restored shard metadata %s: %w", e.Name(), err)
			}
			if meta.Sealed {
				return os.Chmod(path, 0o400)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// markColdIndexes makes the panel merge a restored cold archive index with the one in the bucket
// before it writes there (coldarchive.OrgManifest.RemoteManifestPending). The bucket's can list
// days that were archived after the backup was made.
func markColdIndexes(dir string) error {
	orgs := filepath.Join(dir, "archive", "orgs")
	entries, err := os.ReadDir(orgs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		path := filepath.Join(orgs, e.Name(), "manifest.json")
		raw, err := readBoundedFile(path, maxColdManifestBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read restored cold archive manifest %s: %w", e.Name(), err)
		}
		var mf map[string]json.RawMessage
		if err := json.Unmarshal(raw, &mf); err != nil {
			return fmt.Errorf("parse restored cold archive manifest %s: %w", e.Name(), err)
		}
		mf["remote_manifest_pending"] = json.RawMessage("true")
		if raw, err = json.Marshal(mf); err != nil {
			return err
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// CreateTelemetryArchive creates an encrypted standalone archive containing only telemetry/,
// otel/ warm shards, and optional hot/cold files. It does not require berth.db and works
// identically on PostgreSQL and SQLite panel deployments.
func CreateTelemetryArchive(ctx context.Context, dataDir, output string, key []byte, version string, opts CreateOptions) (Manifest, error) {
	var m Manifest
	if opts.ExcludeTelemetry && opts.IncludeHotTelemetry {
		return m, errors.New("cannot combine ExcludeTelemetry with IncludeHotTelemetry")
	}
	if opts.ExcludeTelemetry && !opts.IncludeColdArchive {
		return m, errors.New("nothing selected for telemetry backup")
	}
	stage, err := os.MkdirTemp("", "berth-tel-dr-")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)

	stagedTel, err := stageTelemetryTree(ctx, dataDir, stage, opts)
	if err != nil {
		return m, err
	}
	if err := validateTelemetryTree(ctx, stage, nil); err != nil {
		return m, err
	}
	return writeArchiveFromStage(ctx, stage, output, key, Manifest{
		Format:    2,
		Kind:      manifestKindTelemetry,
		Version:   version,
		CreatedAt: time.Now().UTC(),
		Telemetry: &stagedTel,
	}, true)
}

// RestoreTelemetryArchive verifies and restores a standalone telemetry archive created by
// CreateTelemetryArchive into dataDir. It never touches berth.db or control-plane secrets.
// When overwrite is false, existing target telemetry files cause an error.
func RestoreTelemetryArchive(ctx context.Context, archive, dataDir string, key []byte, overwrite bool) (Manifest, error) {
	var m Manifest
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return m, err
	}
	// Refuse restoring telemetry shards while a live panel process holds dataDir's lock.
	releaseLock, err := Lock(dataDir)
	if err != nil {
		return m, fmt.Errorf("cannot restore telemetry while berth-panel is running: %w", err)
	}
	defer releaseLock()

	stage, err := os.MkdirTemp(dataDir, ".berth-tel-restore-")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)

	in, err := os.Open(archive)
	if err != nil {
		return m, err
	}
	defer in.Close()
	er, err := newEncryptedReader(in, key)
	if err != nil {
		return m, err
	}
	tr := tar.NewReader(er)
	h, err := tr.Next()
	if err != nil || h.Name != "manifest.json" || h.Typeflag != tar.TypeReg || h.Size > 4<<20 {
		return m, errors.New("invalid telemetry manifest")
	}
	if err := json.NewDecoder(tr).Decode(&m); err != nil {
		return m, errors.New("invalid telemetry manifest")
	}
	if m.Format != 2 || m.Kind != manifestKindTelemetry || len(m.Files) > maxArchiveFiles {
		return m, errors.New("unsupported telemetry archive manifest")
	}
	entries := make(map[string]File, len(m.Files))
	var total int64
	for _, f := range m.Files {
		if !isTelemetryOrArchivePath(f.Path) || f.Size < 0 || f.Size > maxArchiveBytes || len(f.SHA256) != 64 {
			return m, errors.New("invalid telemetry file manifest")
		}
		if _, dup := entries[f.Path]; dup {
			return m, errors.New("duplicate telemetry path")
		}
		entries[f.Path] = f
		total += f.Size
		if total > maxArchiveBytes {
			return m, errors.New("telemetry archive exceeds 32 GiB")
		}
	}
	seen := make(map[string]bool, len(entries))
	for {
		if ctx.Err() != nil {
			return m, ctx.Err()
		}
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, err
		}
		entry, ok := entries[h.Name]
		if !ok || seen[h.Name] || h.Typeflag != tar.TypeReg || h.Size != entry.Size {
			return m, errors.New("unexpected telemetry archive entry")
		}
		seen[h.Name] = true
		dst := filepath.Join(stage, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return m, err
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return m, err
		}
		hash := sha256.New()
		_, err = io.Copy(io.MultiWriter(out, hash), tr)
		if err == nil {
			err = out.Sync()
		}
		cerr := out.Close()
		if err != nil {
			return m, err
		}
		if cerr != nil {
			return m, cerr
		}
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return m, errors.New("telemetry file checksum mismatch")
		}
	}
	if len(seen) != len(entries) {
		return m, errors.New("telemetry archive is incomplete")
	}
	if n, err := io.Copy(io.Discard, er); err != nil {
		return m, err
	} else if n != 0 {
		return m, errors.New("unexpected archive payload")
	}
	if err := validateTelemetryTree(ctx, stage, nil); err != nil {
		return m, err
	}
	if err := sealRestoredShards(ctx, stage); err != nil {
		return m, err
	}
	if err := markColdIndexes(stage); err != nil {
		return m, err
	}
	if err := syncTree(stage); err != nil {
		return m, err
	}
	for _, f := range m.Files {
		if err := rejectSymlinkComponents(dataDir, f.Path); err != nil {
			return m, err
		}
		if !overwrite {
			target := filepath.Join(dataDir, filepath.FromSlash(f.Path))
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				return m, fmt.Errorf("telemetry target already exists: %s (pass --overwrite to replace)", f.Path)
			}
		}
	}
	// Publish staged files into dataDir atomically per file, placing cold archive partitions
	// BEFORE archive/orgs/<slug>/manifest.json so a crash never exposes a manifest referencing
	// uncopied partition files.
	ordered := make([]File, 0, len(m.Files))
	var coldManifestFiles []File
	restoredColdOrgs := map[string]bool{}
	for _, f := range m.Files {
		if strings.HasPrefix(f.Path, "archive/orgs/") && strings.HasSuffix(f.Path, "/manifest.json") {
			coldManifestFiles = append(coldManifestFiles, f)
			parts := strings.Split(f.Path, "/")
			if len(parts) == 4 {
				restoredColdOrgs[parts[2]] = true
			}
		} else {
			ordered = append(ordered, f)
		}
	}
	ordered = append(ordered, coldManifestFiles...)

	for _, f := range ordered {
		if err := rejectSymlinkComponents(dataDir, f.Path); err != nil {
			return m, err
		}
		src := filepath.Join(stage, filepath.FromSlash(f.Path))
		dst := filepath.Join(dataDir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return m, err
		}
		if strings.HasSuffix(f.Path, ".db") {
			// Always remove any orphaned WAL/SHM sidecars so SQLite never replays old WAL frames
			// over the restored shard (even when overwrite == false and only sidecars remained).
			_ = os.Remove(dst + "-wal")
			_ = os.Remove(dst + "-shm")
		}
		if overwrite {
			// Sealed shards are 0400; POSIX rename(2) replaces them atomically without unlinking.
			_ = os.Chmod(dst, 0o600)
		}
		if err := os.Rename(src, dst); err != nil {
			return m, err
		}
	}
	// On overwrite, remove preexisting cold partition files in restored orgs that are absent
	// from the restored manifest so purged/superseded parts do not linger and break backups.
	if overwrite && len(restoredColdOrgs) > 0 {
		for slug := range restoredColdOrgs {
			orgArchDir := filepath.Join(dataDir, "archive", "orgs", slug)
			_ = filepath.WalkDir(orgArchDir, func(path string, e fs.DirEntry, walkErr error) error {
				if walkErr != nil || e.IsDir() || e.Type()&os.ModeSymlink != 0 {
					return nil
				}
				rel, err := filepath.Rel(dataDir, path)
				if err != nil {
					return nil
				}
				slash := filepath.ToSlash(rel)
				parts := strings.Split(slash, "/")
				if len(parts) == 6 && isColdArchivePath(parts) {
					if _, keep := entries[slash]; !keep {
						_ = os.Remove(path)
						_ = os.Remove(filepath.Dir(path))
					}
				}
				return nil
			})
		}
	}
	// Sync only restored telemetry/otel/archive roots (plus dataDir), avoiding unrelated trees.
	for _, root := range []string{"telemetry", "otel", "archive"} {
		p := filepath.Join(dataDir, root)
		if _, err := os.Lstat(p); err == nil {
			if err := syncTree(p); err != nil {
				return m, err
			}
		}
	}
	if err := syncDir(dataDir); err != nil {
		return m, err
	}
	return m, nil
}

func writeArchiveFromStage(ctx context.Context, stage, output string, key []byte, m Manifest, allowEmpty bool) (Manifest, error) {
	var total int64
	err := filepath.WalkDir(stage, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		f, err := digestFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(stage, path)
		f.Path = filepath.ToSlash(rel)
		total += f.Size
		if total > maxArchiveBytes {
			return errors.New("recovery material exceeds 32 GiB")
		}
		m.Files = append(m.Files, f)
		if len(m.Files) > maxArchiveFiles {
			return errors.New("too many recovery files")
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	if !allowEmpty && len(m.Files) == 0 {
		return m, errors.New("no recovery files staged")
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	f, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return m, err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(output)
		}
	}()
	ew, err := newEncryptedWriter(f, key)
	if err != nil {
		return m, err
	}
	tw := tar.NewWriter(ew)
	b, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	if err = tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(b))}); err != nil {
		return m, err
	}
	if _, err = tw.Write(b); err != nil {
		return m, err
	}
	for _, entry := range m.Files {
		if ctx.Err() != nil {
			return m, ctx.Err()
		}
		if err = tw.WriteHeader(&tar.Header{Name: entry.Path, Mode: 0o600, Size: entry.Size}); err != nil {
			return m, err
		}
		in, err := os.Open(filepath.Join(stage, filepath.FromSlash(entry.Path)))
		if err != nil {
			return m, err
		}
		_, err = io.Copy(tw, in)
		in.Close()
		if err != nil {
			return m, err
		}
	}
	if err = tw.Close(); err != nil {
		return m, err
	}
	if err = ew.Close(); err != nil {
		return m, err
	}
	if err = f.Sync(); err != nil {
		return m, err
	}
	if err = f.Close(); err != nil {
		return m, err
	}
	if err = syncDir(filepath.Dir(output)); err != nil {
		return m, err
	}
	ok = true
	return m, nil
}
