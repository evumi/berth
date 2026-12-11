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
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	maxArchiveFiles       = 16384
	manifestKindTelemetry = "telemetry"
)

var (
	coldDayDirRegex   = regexp.MustCompile(`^dt=[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	coldPartFileRegex = regexp.MustCompile(`^part-[0-9]{4,8}\.parquet(\.berth)?$`)
)

// CreateOptions controls optional telemetry and cold archive data included in a .bdr backup.
// The zero value includes 3-year warm shards (telemetry/**/stats-<YYYY>.db and
// otel/<slug>/stats-<YYYY>.db) while skipping high-churn hot working databases and cold archives.
type CreateOptions struct {
	ExcludeTelemetry    bool // skip all telemetry/ and otel/ warm & hot shards
	IncludeHotTelemetry bool // also snapshot active hot.db and otel/<slug>/metrics.db
	IncludeColdArchive  bool // also include local archive/orgs/<slug>/... Parquet files
}

// isTelemetryOrArchivePath strictly allows canonical telemetry, OTel warm/metrics, and cold
// archive relative slash paths. WAL/SHM/journal files, traces.db, tmp files, and traversal
// segments are rejected.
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
			if parts[2] == "metrics.db" || parts[2] == "warm-state.json" {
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
	if len(parts) == 6 && (parts[3] == "otel-traces" || parts[3] == "waf-events") {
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
		if meta, err := telemetry.ReadShardMeta(ctx, src); err == nil && meta.Sealed {
			return copyPrivate(src, dst)
		}
	}
	if err := snapshotDB(ctx, src, dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
}

// stageTelemetryTree stages warm telemetry/OTel shards (and optional hot/cold data) from dataDir
// into stage. It returns the count of staged telemetry/archive files.
func stageTelemetryTree(ctx context.Context, dataDir, stage string, opts CreateOptions) (int, error) {
	staged := 0
	if !opts.ExcludeTelemetry {
		// 1. telemetry/system/{stats-YYYY.db, optional hot.db}
		if err := rejectSymlinkComponents(dataDir, "telemetry/system"); err != nil {
			return 0, err
		}
		sysDir := filepath.Join(dataDir, "telemetry", "system")
		if entries, err := os.ReadDir(sysDir); err == nil {
			for _, e := range entries {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if e.Type()&os.ModeSymlink != 0 {
					return 0, errors.New("symlinks are not allowed in recovery material")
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
					return 0, fmt.Errorf("snapshot telemetry/system/%s: %w", name, err)
				}
				staged++
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}

		// 2. telemetry/orgs/<slug>/{stats-YYYY.db, optional hot.db}
		if err := rejectSymlinkComponents(dataDir, "telemetry/orgs"); err != nil {
			return 0, err
		}
		orgsDir := filepath.Join(dataDir, "telemetry", "orgs")
		if orgEntries, err := os.ReadDir(orgsDir); err == nil {
			for _, oe := range orgEntries {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if oe.Type()&os.ModeSymlink != 0 {
					return 0, errors.New("symlinks are not allowed in recovery material")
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
					return 0, err
				}
				for _, e := range entries {
					if e.Type()&os.ModeSymlink != 0 {
						return 0, errors.New("symlinks are not allowed in recovery material")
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
						return 0, fmt.Errorf("snapshot telemetry/orgs/%s/%s: %w", slug, name, err)
					}
					staged++
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}

		// 3. otel/<slug>/{stats-YYYY.db, warm-state.json, optional metrics.db}
		if err := rejectSymlinkComponents(dataDir, "otel"); err != nil {
			return 0, err
		}
		otelDir := filepath.Join(dataDir, "otel")
		if orgEntries, err := os.ReadDir(otelDir); err == nil {
			for _, oe := range orgEntries {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if oe.Type()&os.ModeSymlink != 0 {
					return 0, errors.New("symlinks are not allowed in recovery material")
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
					return 0, err
				}
				for _, e := range entries {
					if e.Type()&os.ModeSymlink != 0 {
						return 0, errors.New("symlinks are not allowed in recovery material")
					}
					if e.IsDir() {
						continue
					}
					name := e.Name()
					_, isYear := telemetry.ParseYearFileName(name)
					isState := name == "warm-state.json"
					isHotMetrics := name == "metrics.db" && opts.IncludeHotTelemetry
					if !isYear && !isState && !isHotMetrics {
						continue
					}
					src := filepath.Join(orgPath, name)
					dst := filepath.Join(stage, "otel", slug, name)
					if isState {
						if err := copyPrivate(src, dst); err != nil {
							return 0, fmt.Errorf("copy otel/%s/%s: %w", slug, name, err)
						}
					} else {
						if err := stageSQLiteShard(ctx, src, dst, isYear); err != nil {
							return 0, fmt.Errorf("snapshot otel/%s/%s: %w", slug, name, err)
						}
					}
					staged++
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}

	// 4. Optional local cold archive files: archive/orgs/<slug>/...
	if opts.IncludeColdArchive {
		if err := rejectSymlinkComponents(dataDir, "archive/orgs"); err != nil {
			return 0, err
		}
		archDir := filepath.Join(dataDir, "archive", "orgs")
		if _, err := os.Lstat(archDir); err == nil {
			err = filepath.WalkDir(archDir, func(path string, e fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if e.Type()&os.ModeSymlink != 0 {
					return errors.New("symlinks are not allowed in recovery material")
				}
				if e.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(dataDir, path)
				if err != nil {
					return err
				}
				slash := filepath.ToSlash(rel)
				if !isColdArchivePath(strings.Split(slash, "/")) {
					return nil
				}
				if err := copyPrivate(path, filepath.Join(stage, rel)); err != nil {
					return err
				}
				staged++
				return nil
			})
			if err != nil {
				return 0, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	return staged, nil
}

// validateTelemetryTree checks SQLite integrity (PRAGMA quick_check) and tenant metadata ownership
// on every telemetry/otel shard present in dir. When orgIDBySlug is non-nil (control-plane
// restore), every org shard's telemetry_meta.org_id must match the org slug in berth.db.
func validateTelemetryTree(ctx context.Context, dir string, orgIDBySlug map[string]string) error {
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
				if len(parts) == 4 && parts[3] == "manifest.json" {
					b, err := os.ReadFile(path)
					if err != nil || !json.Valid(b) {
						return fmt.Errorf("invalid cold archive manifest %s", slash)
					}
				}
				return nil
			case "otel":
				if parts[2] == "warm-state.json" {
					b, err := os.ReadFile(path)
					if err != nil || !json.Valid(b) {
						return fmt.Errorf("invalid otel warm state %s", slash)
					}
					return nil
				}
				if err := quickCheckSQLite(ctx, path); err != nil {
					return fmt.Errorf("corrupt shard %s: %w", slash, err)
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
		if expectedID, ok := orgIDBySlug[slug]; ok && meta.OrgID != expectedID {
			return errors.New("telemetry shard org_id does not match berth.db organization")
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
			if err == nil && meta.Sealed {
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

// CreateTelemetryArchive creates an encrypted standalone archive containing only telemetry/,
// otel/ warm shards, and optional hot/cold files. It does not require berth.db and works
// identically on PostgreSQL and SQLite panel deployments.
func CreateTelemetryArchive(ctx context.Context, dataDir, output string, key []byte, version string, opts CreateOptions) (Manifest, error) {
	var m Manifest
	if opts.ExcludeTelemetry && !opts.IncludeColdArchive {
		return m, errors.New("nothing selected for telemetry backup")
	}
	stage, err := os.MkdirTemp("", "berth-tel-dr-")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)

	if _, err := stageTelemetryTree(ctx, dataDir, stage, opts); err != nil {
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
	if err := syncTree(stage); err != nil {
		return m, err
	}
	if !overwrite {
		for _, f := range m.Files {
			target := filepath.Join(dataDir, filepath.FromSlash(f.Path))
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				return m, fmt.Errorf("telemetry target already exists: %s (pass --overwrite to replace)", f.Path)
			}
		}
	}
	// Publish staged files into dataDir atomically per file.
	for _, f := range m.Files {
		src := filepath.Join(stage, filepath.FromSlash(f.Path))
		dst := filepath.Join(dataDir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return m, err
		}
		if overwrite {
			// Sealed shards are 0400; make writable only if removing prior file on platforms that care.
			_ = os.Chmod(dst, 0o600)
			_ = os.Remove(dst)
		}
		if err := os.Rename(src, dst); err != nil {
			return m, err
		}
	}
	if err := syncTree(dataDir); err != nil {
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
