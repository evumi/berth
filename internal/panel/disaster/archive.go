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
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const maxArchiveBytes int64 = 32 << 30

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// TelemetrySummary reports which telemetry storage tiers were packaged into a .bdr archive.
type TelemetrySummary struct {
	Warm      bool `json:"warm"`
	Hot       bool `json:"hot"`
	Cold      bool `json:"cold"`
	WarmFiles int  `json:"warm_files,omitempty"`
	HotFiles  int  `json:"hot_files,omitempty"`
	ColdFiles int  `json:"cold_files,omitempty"`
}

func (s TelemetrySummary) total() int {
	return s.WarmFiles + s.HotFiles + s.ColdFiles
}

type Manifest struct {
	Format    int               `json:"format"`
	Kind      string            `json:"kind,omitempty"` // "" = control-plane (+ optional telemetry), "telemetry" = standalone telemetry backup
	Version   string            `json:"berth_version"`
	CreatedAt time.Time         `json:"created_at"`
	Files     []File            `json:"files"`
	Telemetry *TelemetrySummary `json:"telemetry,omitempty"`
	// Epoch is the panel epoch a restore gave the restored data (fence.go); not in an archive.
	Epoch uint64 `json:"panel_epoch,omitempty"`
}

// The allowlist avoids copying tokens, logs, update rollback markers, executables, or user
// volumes just because they happened to be placed in the data directory.
var paths = []string{"master.key", "ca/ca.crt", "ca/ca.key", "gate/signing.key", "gate/previous.pub", "acme", "registry/credentials.json", "route-seq", "deploy-journal.json"}
var required = []string{"berth.db", "master.key", "ca/ca.crt", "ca/ca.key"}

func allowed(name string) bool {
	if name == "berth.db" {
		return true
	}
	for _, p := range paths {
		if name == p || (p == "acme" && strings.HasPrefix(name, p+"/")) {
			return true
		}
	}
	return isTelemetryOrArchivePath(name)
}

func openDB(path string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	v := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(10000)"}}
	u.RawQuery = v.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func snapshotDB(ctx context.Context, source, dest string) error {
	db, err := openDB(source)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", dest)
	return err
}

func digestFile(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return File{Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, err
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func syncTree(dir string) error {
	var dirs []string
	if err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, dir := range slices.Backward(dirs) {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func copyPrivate(source, dest string) error {
	st, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("recovery source must contain only regular files")
	}
	if st.Size() > maxArchiveBytes {
		return errors.New("recovery file exceeds 32 GiB")
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	after, err := in.Stat()
	if err != nil || !os.SameFile(st, after) {
		return errors.New("recovery source changed while opening")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, io.LimitReader(in, maxArchiveBytes+1))
	if err == nil {
		err = out.Sync()
	}
	cerr := out.Close()
	if err != nil {
		return err
	}
	return cerr
}

// Create snapshots the live SQLite database and 3-year warm telemetry shards without migrating
// them, and encrypts the recovery material. output must not already exist. Key bytes never enter
// it in plaintext; the archive contains master.key, not the independent recovery key.
func Create(ctx context.Context, dataDir, output string, key []byte, version string) (Manifest, error) {
	return CreateWithOptions(ctx, dataDir, output, key, version, CreateOptions{})
}

// CreateWithOptions creates a control-plane .bdr archive with explicit telemetry and cold
// archive inclusion controls.
func CreateWithOptions(ctx context.Context, dataDir, output string, key []byte, version string, opts CreateOptions) (Manifest, error) {
	var m Manifest
	if opts.ExcludeTelemetry && opts.IncludeHotTelemetry {
		return m, errors.New("cannot combine ExcludeTelemetry with IncludeHotTelemetry")
	}
	stage, err := os.MkdirTemp("", "berth-dr-")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)
	for _, p := range paths {
		parent := dataDir
		for part := range strings.SplitSeq(p, "/") {
			parent = filepath.Join(parent, part)
			if st, e := os.Lstat(parent); e == nil && st.Mode()&os.ModeSymlink != 0 {
				return m, errors.New("symlinks are not allowed in recovery material")
			}
		}
		src := filepath.Join(dataDir, filepath.FromSlash(p))
		if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return m, err
		}
		err = filepath.WalkDir(src, func(path string, e fs.DirEntry, walkErr error) error {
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
			return copyPrivate(path, filepath.Join(stage, rel))
		})
		if err != nil {
			return m, err
		}
	}
	if st, err := os.Lstat(filepath.Join(dataDir, "berth.db")); err != nil || !st.Mode().IsRegular() {
		return m, errors.New("source database must be a regular file")
	}
	if err := snapshotDB(ctx, filepath.Join(dataDir, "berth.db"), filepath.Join(stage, "berth.db")); err != nil {
		return m, fmt.Errorf("snapshot control-plane database: %w", err)
	}
	if err := os.Chmod(filepath.Join(stage, "berth.db"), 0600); err != nil {
		return m, err
	}
	stagedTel, err := stageTelemetryTree(ctx, dataDir, stage, opts)
	if err != nil {
		return m, err
	}
	for _, p := range required {
		if _, err := os.Stat(filepath.Join(stage, filepath.FromSlash(p))); err != nil {
			return m, fmt.Errorf("missing recovery material %s", p)
		}
	}
	if err := validateMaterial(ctx, stage); err != nil {
		return m, err
	}
	master, err := os.ReadFile(filepath.Join(stage, "master.key"))
	if err != nil {
		return m, err
	}
	sameKey := string(master) == string(key)
	clear(master)
	if sameKey {
		return m, errors.New("recovery key must be independent of master.key")
	}
	// A mutable journal or signing-key rotation must not straddle the SQLite snapshot.
	for _, p := range []string{"master.key", "ca/ca.crt", "ca/ca.key", "gate/signing.key", "gate/previous.pub", "registry/credentials.json", "route-seq", "deploy-journal.json"} {
		before, err := digestFile(filepath.Join(stage, filepath.FromSlash(p)))
		if errors.Is(err, os.ErrNotExist) {
			if _, e := os.Lstat(filepath.Join(dataDir, filepath.FromSlash(p))); errors.Is(e, os.ErrNotExist) {
				continue
			}
			return m, errors.New("control-plane recovery material changed during backup; retry after the active operation")
		}
		if err != nil {
			return m, err
		}
		after, err := digestFile(filepath.Join(dataDir, filepath.FromSlash(p)))
		if err != nil || before.SHA256 != after.SHA256 {
			return m, errors.New("control-plane recovery material changed during backup; retry after the active operation")
		}
	}
	format := 1
	var telSummary *TelemetrySummary
	if stagedTel.total() > 0 {
		format = 2
		telSummary = &stagedTel
	}
	return writeArchiveFromStage(ctx, stage, output, key, Manifest{
		Format:    format,
		Version:   version,
		CreatedAt: time.Now().UTC(),
		Telemetry: telSummary,
	}, false)
}

// Restore validates authentication, manifest and every checksum before publishing a new
// directory. It never overwrites an existing directory or starts/migrates a restored panel.
func Restore(ctx context.Context, archive, dest string, key []byte) (Manifest, error) {
	var m Manifest
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return m, errors.New("restore destination must not exist")
	}
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".berth-restore-")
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
		return m, errors.New("invalid recovery manifest")
	}
	if err = json.NewDecoder(tr).Decode(&m); err != nil {
		return m, errors.New("invalid recovery manifest")
	}
	if (m.Format != 1 && m.Format != 2) || m.Kind != "" || len(m.Files) == 0 || len(m.Files) > maxArchiveFiles {
		return m, errors.New("unsupported recovery manifest")
	}
	entries := map[string]File{}
	var total int64
	for _, f := range m.Files {
		if !fs.ValidPath(f.Path) || strings.Contains(f.Path, "\\") || !allowed(f.Path) || f.Size < 0 || f.Size > maxArchiveBytes || len(f.SHA256) != 64 {
			return m, errors.New("invalid recovery file manifest")
		}
		if m.Format == 1 && isTelemetryOrArchivePath(f.Path) {
			return m, errors.New("invalid recovery file manifest")
		}
		if _, dup := entries[f.Path]; dup {
			return m, errors.New("duplicate recovery path")
		}
		entries[f.Path] = f
		total += f.Size
		if total > maxArchiveBytes {
			return m, errors.New("recovery archive exceeds 32 GiB")
		}
	}
	for _, p := range required {
		if _, ok := entries[p]; !ok {
			return m, fmt.Errorf("missing recovery material %s", p)
		}
	}
	seen := map[string]bool{}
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
			return m, errors.New("unexpected recovery archive entry")
		}
		seen[h.Name] = true
		path := filepath.Join(stage, filepath.FromSlash(h.Name))
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return m, err
		}
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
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
			return m, errors.New("recovery file checksum mismatch")
		}
	}
	if len(seen) != len(entries) {
		return m, errors.New("recovery archive is incomplete")
	}
	// tar's EOF is earlier than the encryption trailer. Always authenticate the trailer too.
	if n, err := io.Copy(io.Discard, er); err != nil {
		return m, err
	} else if n != 0 {
		return m, errors.New("unexpected archive payload")
	}
	if err = validateMaterial(ctx, stage); err != nil {
		return m, err
	}
	if err = sealRestoredShards(ctx, stage); err != nil {
		return m, err
	}
	if err = markColdIndexes(stage); err != nil {
		return m, err
	}
	// After the checks of what the archive carried: the restored data is a new panel epoch.
	if m.Epoch, err = startRestoredEpoch(ctx, stage); err != nil {
		return m, err
	}
	if err = syncTree(stage); err != nil {
		return m, err
	}
	// Publish the verified tree atomically without replacing even an empty destination.
	if err = renameExclusive(stage, dest); err != nil {
		return m, err
	}
	if err = syncDir(filepath.Dir(dest)); err != nil {
		return m, err
	}
	return m, nil
}
