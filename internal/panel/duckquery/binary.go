// Package duckquery implements Berth's optional, on-demand isolated read-only DuckDB
// analytical query plugin for cold Parquet archives (edge-events, waf-events, otel-traces).
//
// Security & memory invariants:
//   - berth-panel remains 100% pure Go (CGO_ENABLED=0); DuckDB runs as a short-lived
//     subprocess spawned strictly on demand (0 B RAM resident when idle).
//   - No raw user SQL is accepted: all queries are compiled from strictly typed, allowlisted
//     structured descriptors with mandatory org_id predicate enforcement.
//   - Each query runs in a private 0700 per-query directory containing only verified, decrypted,
//     purge-scrubbed Parquet partitions for that single organization, with DuckDB locked down
//     via allowed_directories, enable_external_access=false, autoinstall/autoload disabled,
//     memory_limit, threads, and lock_configuration=true.
//   - Binary installation verifies official pinned release SHA-256 digests and extracts via
//     pure-Go archive/tar + compress/gzip (no shell commands).
package duckquery

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	// DuckDBVersion is the pinned official DuckDB CLI release installed on demand.
	DuckDBVersion = "v2.0.1"

	defaultReleaseBaseURL = "https://github.com/duckdb/duckdb/releases/download/" + DuckDBVersion
	maxArchiveDownloadLen = 256 << 20 // 256 MiB
	maxBinaryExtractLen   = 256 << 20 // 256 MiB
)

type releaseAsset struct {
	Filename string
	SHA256   string
}

// pinnedAssets maps platform keys to verified official DuckDB v2.0.1 CLI release tarballs.
// Linux hosts default to glibc (Debian/Ubuntu/RHEL/Fedora); Alpine/musl hosts automatically
// select the -musl variant based on dynamic linker detection.
var pinnedAssets = map[string]releaseAsset{
	"linux/amd64": {
		Filename: "duckdb-cli-linux-amd64.tar.gz",
		SHA256:   "b676268be4d39e4e41a904442c9796c9914e645cc085c7505f048f2c992b5eca",
	},
	"linux/arm64": {
		Filename: "duckdb-cli-linux-arm64.tar.gz",
		SHA256:   "84e37891fcc45c887e30220f51a4914995cd8174139e87f8efd311ac83c956a7",
	},
	"linux/amd64-musl": {
		Filename: "duckdb-cli-linux-amd64-musl.tar.gz",
		SHA256:   "a4b71ca703c143b1ee198a1d2d4c49778fc6660157098782acb94973a3ebcea1",
	},
	"linux/arm64-musl": {
		Filename: "duckdb-cli-linux-arm64-musl.tar.gz",
		SHA256:   "70b9c629688ba8a76e15021b4b9e2ee5687e048d835d2d2f14367ea698bcca913",
	},
	"darwin/amd64": {
		Filename: "duckdb-cli-osx-universal.tar.gz",
		SHA256:   "9d6ea079e8c3b5698f559fc64e7e5e43dd21a51e8a618b29b18de4716299ca40",
	},
	"darwin/arm64": {
		Filename: "duckdb-cli-osx-universal.tar.gz",
		SHA256:   "9d6ea079e8c3b5698f559fc64e7e5e43dd21a51e8a618b29b18de4716299ca40",
	},
}

// BinaryStatus describes the installation state of the optional berth-duckdb plugin binary.
type BinaryStatus struct {
	Installed         bool   `json:"installed"`
	Version           string `json:"version"`
	Source            string `json:"source,omitempty"` // override | managed | system
	Path              string `json:"path,omitempty"`
	Platform          string `json:"platform"`
	SupportedPlatform bool   `json:"supported_platform"`
	ExpectedSHA256    string `json:"expected_sha256,omitempty"`
	DownloadURL       string `json:"download_url,omitempty"`
}

func platformKey(goos, goarch string, musl bool) string {
	if goos == "linux" && musl {
		return goos + "/" + goarch + "-musl"
	}
	return goos + "/" + goarch
}

func detectLinuxMusl(goarch string) bool {
	var glibcLoader, muslLoader string
	switch goarch {
	case "amd64":
		glibcLoader = "/lib64/ld-linux-x86-64.so.2"
		muslLoader = "/lib/ld-musl-x86_64.so.1"
	case "arm64":
		glibcLoader = "/lib/ld-linux-aarch64.so.1"
		muslLoader = "/lib/ld-musl-aarch64.so.1"
	default:
		return false
	}
	if _, err := os.Stat(glibcLoader); err == nil {
		return false
	}
	if _, err := os.Stat(muslLoader); err == nil {
		return true
	}
	return false
}

func (m *Manager) managedBinaryPath(plat string) string {
	slug := strings.ReplaceAll(plat, "/", "-")
	return filepath.Join(m.cfg.DataDir, "plugins", "duckdb", DuckDBVersion, slug, "duckdb")
}

func (m *Manager) resolveAsset() (releaseAsset, string, bool) {
	goos := m.cfg.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := m.cfg.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	musl := false
	if goos == "linux" {
		if m.cfg.LinuxMusl != nil {
			musl = *m.cfg.LinuxMusl
		} else if m.cfg.GOOS == "" {
			musl = detectLinuxMusl(goarch)
		}
	}
	key := platformKey(goos, goarch, musl)
	if len(m.cfg.AssetsOverride) > 0 {
		a, ok := m.cfg.AssetsOverride[key]
		return a, key, ok
	}
	a, ok := pinnedAssets[key]
	return a, key, ok
}

func (m *Manager) downloadURL(asset releaseAsset) (string, error) {
	base := strings.TrimSpace(m.cfg.MirrorBaseURL)
	if base == "" {
		base = defaultReleaseBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid duckdb mirror URL: %w", core.ErrInvalid)
	}
	if u.Scheme != "https" && !(m.cfg.AllowHTTPMirror && u.Scheme == "http") {
		return "", fmt.Errorf("duckdb download URL must use https: %w", core.ErrInvalid)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + asset.Filename
	return u.String(), nil
}

// Status reports whether a usable DuckDB CLI binary is available (operator override, managed
// SHA-256-verified installation, or system PATH).
func (m *Manager) Status() BinaryStatus {
	asset, plat, supported := m.resolveAsset()
	st := BinaryStatus{
		Version:           DuckDBVersion,
		Platform:          plat,
		SupportedPlatform: supported,
		ExpectedSHA256:    asset.SHA256,
	}
	if supported {
		if dl, err := m.downloadURL(asset); err == nil {
			st.DownloadURL = dl
		}
	}

	if p := strings.TrimSpace(m.cfg.BinaryPath); p != "" {
		if isExecutableRegularFile(p) {
			st.Installed = true
			st.Source = "override"
			st.Path = p
			return st
		}
	}

	managed := m.managedBinaryPath(plat)
	if isExecutableRegularFile(managed) {
		st.Installed = true
		st.Source = "managed"
		st.Path = managed
		return st
	}

	if !m.cfg.DisableSystemLookup {
		if p, err := exec.LookPath("duckdb"); err == nil && isExecutableRegularFile(p) {
			st.Installed = true
			st.Source = "system"
			st.Path = p
			return st
		}
	}
	return st
}

// Install downloads the official pinned DuckDB CLI release tarball for this platform,
// verifies its SHA-256 digest in constant time, extracts only the duckdb binary via pure-Go
// gzip/tar, and installs it atomically into <DataDir>/plugins/duckdb/<version>/duckdb.
func (m *Manager) Install(ctx context.Context) (BinaryStatus, error) {
	m.installMu.Lock()
	defer m.installMu.Unlock()

	st := m.Status()
	if st.Installed && (st.Source == "override" || st.Source == "managed") {
		return st, nil
	}
	asset, plat, supported := m.resolveAsset()
	if !supported {
		return st, fmt.Errorf("automatic DuckDB plugin install is unsupported on %s; install duckdb manually and pass --duckdb-bin: %w", plat, core.ErrInvalid)
	}
	dlURL, err := m.downloadURL(asset)
	if err != nil {
		return st, err
	}

	client := m.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return st, err
	}
	req.Header.Set("User-Agent", "berth-panel/duckquery")

	resp, err := client.Do(req)
	if err != nil {
		return st, fmt.Errorf("download duckdb release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("download duckdb release: unexpected HTTP %d", resp.StatusCode)
	}

	dstPath := m.managedBinaryPath(plat)
	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return st, err
	}

	archiveTmp, err := os.CreateTemp(dstDir, ".duckdb-dl-*.tar.gz")
	if err != nil {
		return st, err
	}
	archiveTmpPath := archiveTmp.Name()
	defer os.Remove(archiveTmpPath)

	h := sha256.New()
	limited := io.LimitReader(resp.Body, maxArchiveDownloadLen+1)
	n, err := io.Copy(io.MultiWriter(archiveTmp, h), limited)
	closeErr := archiveTmp.Close()
	if err != nil {
		return st, fmt.Errorf("read duckdb archive: %w", err)
	}
	if closeErr != nil {
		return st, closeErr
	}
	if n > maxArchiveDownloadLen {
		return st, fmt.Errorf("duckdb release archive exceeds %d byte limit", maxArchiveDownloadLen)
	}

	gotHex := hex.EncodeToString(h.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(gotHex)), []byte(strings.ToLower(asset.SHA256))) != 1 {
		return st, fmt.Errorf("duckdb archive SHA-256 mismatch: got %s, expected %s", gotHex, asset.SHA256)
	}

	if err := extractDuckDBBinary(ctx, archiveTmpPath, dstPath); err != nil {
		return st, err
	}
	return m.Status(), nil
}

func extractDuckDBBinary(ctx context.Context, archivePath, dstPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open duckdb gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	dstDir := filepath.Dir(dstPath)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read duckdb tar archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if clean != "duckdb" && path.Base(clean) != "duckdb" {
			continue
		}
		if strings.Contains(clean, "..") || strings.HasPrefix(clean, "/") {
			continue
		}
		tmpBin, err := os.CreateTemp(dstDir, ".duckdb-bin-*.tmp")
		if err != nil {
			return err
		}
		tmpBinPath := tmpBin.Name()
		ok := false
		defer func() {
			if !ok {
				_ = tmpBin.Close()
				_ = os.Remove(tmpBinPath)
			}
		}()

		written, copyErr := io.Copy(tmpBin, io.LimitReader(tr, maxBinaryExtractLen+1))
		if copyErr != nil {
			return fmt.Errorf("extract duckdb binary: %w", copyErr)
		}
		if written <= 0 || written > maxBinaryExtractLen {
			return fmt.Errorf("extracted duckdb binary has invalid size %d", written)
		}
		if err := tmpBin.Chmod(0o755); err != nil {
			return err
		}
		if err := tmpBin.Sync(); err != nil {
			return err
		}
		if err := tmpBin.Close(); err != nil {
			return err
		}
		// Self-verify the extracted executable runs on this host's ABI/libc before committing it.
		vctx, vcancel := context.WithTimeout(ctx, 10*time.Second)
		vcmd := exec.CommandContext(vctx, tmpBinPath, "--version")
		vcmd.Env = []string{"LC_ALL=C", "LANG=C", "PATH=/usr/bin:/bin"}
		out, verr := vcmd.CombinedOutput()
		vcancel()
		if verr != nil {
			msg := strings.TrimSpace(string(out))
			if len(msg) > 200 {
				msg = msg[:200]
			}
			return fmt.Errorf("duckdb binary self-check failed (%v: %s)", verr, msg)
		}
		if err := os.Rename(tmpBinPath, dstPath); err != nil {
			return err
		}
		ok = true
		return nil
	}
	return errors.New("duckdb binary not found inside release archive")
}

func isExecutableRegularFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return info.Mode()&0o111 != 0
}
