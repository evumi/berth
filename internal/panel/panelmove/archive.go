package panelmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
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

// ArchivePath is where the old panel serves local cold Parquet archive files, read-only,
// to the target during a panel move so cold archives transfer incrementally without bloating .bdr.
const (
	ArchivePath          = PathPrefix + "archive"
	maxArchiveIndexFiles = 16384
	maxArchiveIndexBytes = 16 << 20
	maxArchiveFileBytes  = 4 << 30
	maxArchiveTotalBytes = 32 << 30
)

var (
	archiveDayDirRe   = regexp.MustCompile(`^dt=[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	archivePartFileRe = regexp.MustCompile(`^part-[0-9]{4,8}\.parquet(\.berth)?$`)
	archiveSHA256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errArchiveSymlink = errors.New("symlinks are not allowed in cold archive path")
)

// ArchiveFileEntry describes one canonical local cold archive file available for pre-copy.
type ArchiveFileEntry struct {
	Path   string `json:"path"` // slash path relative to <DataDir>/archive/, e.g. orgs/<slug>/...
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func validColdRelPath(rel string) bool {
	if !fs.ValidPath(rel) || strings.Contains(rel, "\\") {
		return false
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || parts[0] != "orgs" {
		return false
	}
	if telemetry.ValidateOrgSlug(parts[1]) != nil {
		return false
	}
	if len(parts) == 3 && parts[2] == "manifest.json" {
		return true
	}
	if len(parts) == 5 && slices.Contains(core.ColdArchiveDatasets, parts[2]) {
		return archiveDayDirRe.MatchString(parts[3]) && archivePartFileRe.MatchString(parts[4])
	}
	return false
}

func rejectArchiveSymlinks(root, rel string) error {
	cleanRoot := filepath.Clean(root)
	if st, err := os.Lstat(cleanRoot); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return errArchiveSymlink
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cur := cleanRoot
	for part := range strings.SplitSeq(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return errArchiveSymlink
		}
	}
	return nil
}

// loadOrgManifestIndex reads an org's manifest.json to avoid re-hashing gigabytes of sealed
// Parquet partitions on every /index request. Returns (map[relPath]ArchiveFileEntry, ok), where
// ok is false if an existing manifest could not be safely read or parsed.
func loadOrgManifestIndex(archRoot, slug string) (map[string]ArchiveFileEntry, bool) {
	out := map[string]ArchiveFileEntry{}
	rel := fmt.Sprintf("orgs/%s/manifest.json", slug)
	if err := rejectArchiveSymlinks(archRoot, rel); err != nil {
		return out, false
	}
	f, err := os.Open(filepath.Join(archRoot, filepath.FromSlash(rel)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return out, true
		}
		return out, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxArchiveIndexBytes+1))
	if err != nil || int64(len(raw)) > maxArchiveIndexBytes {
		return out, false
	}
	var mf struct {
		Partitions []struct {
			Dataset   string `json:"dataset"`
			DayUTC    string `json:"day_utc"`
			Part      string `json:"part"`
			SizeBytes int64  `json:"size_bytes"`
			SHA256    string `json:"sha256"`
		} `json:"partitions"`
	}
	if json.Unmarshal(raw, &mf) != nil {
		return out, false
	}
	for _, p := range mf.Partitions {
		pRel := fmt.Sprintf("orgs/%s/%s/dt=%s/%s", slug, p.Dataset, p.DayUTC, p.Part)
		if validColdRelPath(pRel) && p.SizeBytes >= 0 && archiveSHA256Re.MatchString(p.SHA256) {
			out[pRel] = ArchiveFileEntry{Path: pRel, Size: p.SizeBytes, SHA256: p.SHA256}
		}
	}
	return out, true
}

// serveArchive answers read-only cold archive listing/streaming requests for the move target.
// Caller has already verified bearerOK(r, sc).
func serveArchive(w http.ResponseWriter, r *http.Request, dataDir, rest string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	archRoot := filepath.Join(dataDir, "archive")
	if rest == "/index" {
		entries := []ArchiveFileEntry{}
		truncated := false
		st, err := os.Lstat(archRoot)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				http.Error(w, "cold archive unavailable", http.StatusInternalServerError)
				return
			}
		} else if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			http.Error(w, "cold archive root invalid", http.StatusInternalServerError)
			return
		} else {
			manifestCache := map[string]map[string]ArchiveFileEntry{}
			errStop := errors.New("limit reached")
			errRootRead := errors.New("archive root unreadable")
			walkErr := filepath.WalkDir(archRoot, func(p string, e fs.DirEntry, werr error) error {
				if r.Context().Err() != nil {
					return r.Context().Err()
				}
				if werr != nil {
					if p == archRoot && !errors.Is(werr, fs.ErrNotExist) {
						return errRootRead
					}
					// What cannot be read still exists: the target must not take it for deleted.
					truncated = truncated || !errors.Is(werr, fs.ErrNotExist)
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
				rel, err := filepath.Rel(archRoot, p)
				if err != nil {
					truncated = true
					return nil
				}
				slash := filepath.ToSlash(rel)
				if !validColdRelPath(slash) {
					return nil
				}
				if err := rejectArchiveSymlinks(archRoot, slash); err != nil {
					if !errors.Is(err, errArchiveSymlink) {
						truncated = true
					}
					return nil
				}
				info, err := os.Lstat(p)
				if err != nil {
					truncated = truncated || !errors.Is(err, fs.ErrNotExist)
					return nil
				}
				if !info.Mode().IsRegular() {
					return nil
				}
				if info.Size() > maxArchiveFileBytes {
					truncated = true
					return nil
				}
				parts := strings.Split(slash, "/")
				slug := parts[1]
				if len(parts) == 5 {
					idx, ok := manifestCache[slug]
					if !ok {
						var loadedOK bool
						idx, loadedOK = loadOrgManifestIndex(archRoot, slug)
						if !loadedOK {
							truncated = true
						}
						manifestCache[slug] = idx
					}
					// Only serve partitions referenced by manifest.json so superseded or orphaned
					// files left on disk are never copied to the move target.
					known, listed := idx[slash]
					if !listed {
						return nil
					}
					if len(entries) >= maxArchiveIndexFiles {
						truncated = true
						return errStop
					}
					if known.Size == info.Size() {
						entries = append(entries, known)
						return nil
					}
				} else if len(entries) >= maxArchiveIndexFiles {
					truncated = true
					return errStop
				}
				f, err := os.Open(p)
				if err != nil {
					truncated = truncated || !errors.Is(err, fs.ErrNotExist)
					return nil
				}
				h := sha256.New()
				sz, err := io.Copy(h, io.LimitReader(f, maxArchiveFileBytes+1))
				_ = f.Close()
				if err != nil {
					truncated = true
					return nil
				}
				if sz > maxArchiveFileBytes {
					truncated = true
					return nil
				}
				entries = append(entries, ArchiveFileEntry{
					Path:   slash,
					Size:   sz,
					SHA256: hex.EncodeToString(h.Sum(nil)),
				})
				return nil
			})
			if errors.Is(walkErr, errRootRead) {
				http.Error(w, "cold archive root unreadable", http.StatusInternalServerError)
				return
			}
			if walkErr != nil && !errors.Is(walkErr, errStop) && r.Context().Err() == nil {
				truncated = true
			}
		}
		if r.Context().Err() != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"files": entries, "truncated": truncated})
		return
	}
	rel, ok := strings.CutPrefix(rest, "/file/")
	if !ok || !validColdRelPath(rel) || rejectArchiveSymlinks(archRoot, rel) != nil {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(archRoot, filepath.FromSlash(rel))
	st, err := os.Lstat(full)
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, full)
}

// SyncArchivesFromSource incrementally copies local cold archive files from sourceBaseURL
// (e.g. "https://old-panel:8080") into destDataDir/archive/, verifying exact size and SHA-256
// and skipping already-present identical files.
func SyncArchivesFromSource(ctx context.Context, client *http.Client, sourceBaseURL, bearer, destDataDir string) (int, error) {
	if client == nil {
		tr := &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: time.Minute,
		}
		defer tr.CloseIdleConnections()
		client = &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	base := strings.TrimRight(sourceBaseURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+ArchivePath+"/index", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("archive index status %d", resp.StatusCode)
	}
	rawIdx, err := io.ReadAll(io.LimitReader(resp.Body, maxArchiveIndexBytes+1))
	if err != nil {
		return 0, err
	}
	if int64(len(rawIdx)) > maxArchiveIndexBytes {
		return 0, errors.New("cold archive index exceeds maximum size")
	}
	var idx struct {
		Files     []ArchiveFileEntry `json:"files"`
		Truncated bool               `json:"truncated"`
	}
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		return 0, err
	}
	if len(idx.Files) > maxArchiveIndexFiles {
		return 0, errors.New("cold archive index exceeds maximum file count")
	}

	destRoot := filepath.Join(destDataDir, "archive")
	var totalBytes int64
	for _, entry := range idx.Files {
		if !validColdRelPath(entry.Path) {
			return 0, errors.New("invalid cold archive path from source panel")
		}
		if entry.Size < 0 || entry.Size > maxArchiveFileBytes || !archiveSHA256Re.MatchString(entry.SHA256) {
			return 0, errors.New("invalid cold archive entry metadata from source panel")
		}
		totalBytes += entry.Size
		if totalBytes > maxArchiveTotalBytes {
			return 0, errors.New("cold archive transfer exceeds 32 GiB limit")
		}
	}

	// Transfer partition data files before manifest.json files so an interrupted pre-copy
	// never leaves a manifest claiming LocalPresent for partitions not yet copied.
	// When idx.Truncated is true, never copy/install any manifest.json and fail before
	// target deletion reconciliation so a partial index can never overwrite a valid manifest.
	ordered := make([]ArchiveFileEntry, 0, len(idx.Files))
	var manifests []ArchiveFileEntry
	for _, entry := range idx.Files {
		if strings.HasSuffix(entry.Path, "/manifest.json") {
			manifests = append(manifests, entry)
		} else {
			ordered = append(ordered, entry)
		}
	}
	if !idx.Truncated {
		ordered = append(ordered, manifests...)
	}

	copied := 0
	for _, entry := range ordered {
		if ctx.Err() != nil {
			return copied, ctx.Err()
		}
		if err := rejectArchiveSymlinks(destRoot, entry.Path); err != nil {
			return copied, err
		}
		dst := filepath.Join(destRoot, filepath.FromSlash(entry.Path))
		if existingSHA, err := sha256File(dst); err == nil && existingSHA == entry.SHA256 {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return copied, err
		}
		if err := rejectArchiveSymlinks(destRoot, entry.Path); err != nil {
			return copied, err
		}
		freq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+ArchivePath+"/file/"+entry.Path, nil)
		if err != nil {
			return copied, err
		}
		freq.Header.Set("Authorization", "Bearer "+bearer)
		fresp, err := client.Do(freq)
		if err != nil {
			return copied, err
		}
		if fresp.StatusCode != http.StatusOK {
			_ = fresp.Body.Close()
			return copied, fmt.Errorf("fetch archive %s: status %d", entry.Path, fresp.StatusCode)
		}
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".arch-move-*.tmp")
		if err != nil {
			_ = fresp.Body.Close()
			return copied, err
		}
		tmpPath := tmp.Name()
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(fresp.Body, entry.Size+1))
		_ = fresp.Body.Close()
		if copyErr == nil && n != entry.Size {
			copyErr = fmt.Errorf("cold archive size mismatch for %s: got %d want %d", entry.Path, n, entry.Size)
		}
		if copyErr == nil {
			copyErr = tmp.Sync()
		}
		cerr := tmp.Close()
		if copyErr != nil || cerr != nil {
			_ = os.Remove(tmpPath)
			if copyErr != nil {
				return copied, copyErr
			}
			return copied, cerr
		}
		if hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
			_ = os.Remove(tmpPath)
			return copied, fmt.Errorf("cold archive checksum mismatch for %s", entry.Path)
		}
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			_ = os.Remove(tmpPath)
			return copied, err
		}
		if err := os.Rename(tmpPath, dst); err != nil {
			_ = os.Remove(tmpPath)
			return copied, err
		}
		if df, derr := os.Open(filepath.Dir(dst)); derr == nil {
			_ = df.Sync()
			_ = df.Close()
		}
		copied++
	}

	if idx.Truncated {
		// The list is partial: what it omits still exists on the source.
		return copied, fmt.Errorf("the source could list only %d of its cold archive files; copy <data-dir>/archive from the old panel", len(idx.Files))
	}

	// Reconcile destination archive tree against source /index: remove stale/purged/rewritten
	// canonical cold archive files carried over from prep standby that no longer exist on source.
	keep := make(map[string]bool, len(idx.Files))
	for _, entry := range idx.Files {
		keep[entry.Path] = true
	}
	orgsRoot := filepath.Join(destRoot, "orgs")
	if st, err := os.Lstat(orgsRoot); err == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
		var dirs []string
		_ = filepath.WalkDir(orgsRoot, func(p string, e fs.DirEntry, walkErr error) error {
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
				if p != orgsRoot {
					dirs = append(dirs, p)
				}
				return nil
			}
			rel, err := filepath.Rel(destRoot, p)
			if err != nil {
				return nil
			}
			slash := filepath.ToSlash(rel)
			if validColdRelPath(slash) && !keep[slash] {
				_ = os.Remove(p)
			}
			return nil
		})
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Remove(dirs[i]) // succeeds only if empty
		}
	}
	return copied, nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
