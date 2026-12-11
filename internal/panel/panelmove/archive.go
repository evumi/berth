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
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/panel/telemetry"
)

// ArchivePath is where the old panel serves local cold Parquet archive files, read-only,
// to the target during a panel move so cold archives transfer incrementally without bloating .bdr.
const ArchivePath = PathPrefix + "archive"

var (
	archiveDayDirRe  = regexp.MustCompile(`^dt=[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	archivePartFileRe = regexp.MustCompile(`^part-[0-9]{4,8}\.parquet(\.berth)?$`)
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
	if len(parts) == 5 && (parts[2] == "otel-traces" || parts[2] == "waf-events") {
		return archiveDayDirRe.MatchString(parts[3]) && archivePartFileRe.MatchString(parts[4])
	}
	return false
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
		if _, err := os.Lstat(archRoot); err == nil {
			_ = filepath.WalkDir(archRoot, func(p string, e fs.DirEntry, walkErr error) error {
				if walkErr != nil || e.IsDir() || e.Type()&os.ModeSymlink != 0 {
					return nil
				}
				rel, err := filepath.Rel(archRoot, p)
				if err != nil {
					return nil
				}
				slash := filepath.ToSlash(rel)
				if !validColdRelPath(slash) {
					return nil
				}
				f, err := os.Open(p)
				if err != nil {
					return nil
				}
				h := sha256.New()
				sz, err := io.Copy(h, f)
				_ = f.Close()
				if err != nil {
					return nil
				}
				entries = append(entries, ArchiveFileEntry{
					Path:   slash,
					Size:   sz,
					SHA256: hex.EncodeToString(h.Sum(nil)),
				})
				return nil
			})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"files": entries})
		return
	}
	rel, ok := strings.CutPrefix(rest, "/file/")
	if !ok || !validColdRelPath(rel) {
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
// (e.g. "https://old-panel:8080") into destDataDir/archive/, verifying SHA-256 and skipping
// already-present identical files.
func SyncArchivesFromSource(ctx context.Context, client *http.Client, sourceBaseURL, bearer, destDataDir string) (int, error) {
	if client == nil {
		client = http.DefaultClient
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
	var idx struct {
		Files []ArchiveFileEntry `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&idx); err != nil {
		return 0, err
	}
	copied := 0
	for _, entry := range idx.Files {
		if ctx.Err() != nil {
			return copied, ctx.Err()
		}
		if !validColdRelPath(entry.Path) {
			return copied, errors.New("invalid cold archive path from source panel")
		}
		dst := filepath.Join(destDataDir, "archive", filepath.FromSlash(entry.Path))
		if existingSHA, err := sha256File(dst); err == nil && existingSHA == entry.SHA256 {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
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
		_, copyErr := io.Copy(io.MultiWriter(tmp, h), fresp.Body)
		_ = fresp.Body.Close()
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
		copied++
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
