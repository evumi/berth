// Package pluginhost provides shared panel-side infrastructure for optional
// signed platform plugins (berth-waf, berth-moe, berth-otel): release signature
// verification, local artifact staging, immutable download serving, and node
// target selection.
package pluginhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/selfupdate"
)

// DefaultMaxBinaryBytes caps the size of a staged plugin binary.
const DefaultMaxBinaryBytes int64 = 64 << 20

var validPluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ArtifactStager fetches, signature-verifies, caches, and serves signed
// release plugin binaries named berth-<Name>-linux-<arch>.
type ArtifactStager struct {
	// Name is the plugin identifier (e.g. "waf", "moe", "otel").
	Name string
	// Label is the human-readable plugin name used in error messages (defaults to Name).
	Label string
	// DataDir is the panel data directory; artifacts live under <DataDir>/plugins/<Name>/<version>/.
	DataDir string
	// BundledDir is the optional local directory of pre-verified binaries shipped with the panel
	// (<BundledDir>/<version>/berth-<Name>-linux-<arch>). Defaults to <DataDir>/plugins/bundled.
	BundledDir string
	// ReleaseURL is the HTTPS release mirror base URL (defaults to updates.DefaultReleaseURL).
	ReleaseURL string
	// PublicKey is the minisign public key used to verify SHA256SUMS (defaults to updates.ReleasePublicKey).
	PublicKey string
	// HTTP is the HTTP client used for release downloads (defaults to updates.NewHTTPClient(30s)).
	HTTP *http.Client
	// MaxBinaryBytes caps binary size during verification and download (defaults to 64 MiB).
	MaxBinaryBytes int64
	// DownloadPrefix overrides the HTTP path prefix stripped by DownloadHandler and built by
	// DownloadURL. Defaults to "/downloads/<Name>/".
	DownloadPrefix string
}

func (s ArtifactStager) label() string {
	if s.Label != "" {
		return s.Label
	}
	return s.Name
}

func (s ArtifactStager) maxBytes() int64 {
	if s.MaxBinaryBytes > 0 {
		return s.MaxBinaryBytes
	}
	return DefaultMaxBinaryBytes
}

func (s ArtifactStager) downloadPrefix() string {
	if s.DownloadPrefix != "" {
		p := s.DownloadPrefix
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		if !strings.HasSuffix(p, "/") {
			p += "/"
		}
		return p
	}
	return "/downloads/" + s.Name + "/"
}

// BinaryName returns the canonical Linux artifact filename for arch.
func (s ArtifactStager) BinaryName(arch string) string {
	return "berth-" + s.Name + "-linux-" + arch
}

// BinaryPath returns the local staged path for version and arch.
func (s ArtifactStager) BinaryPath(version, arch string) string {
	return filepath.Join(s.DataDir, "plugins", s.Name, version, s.BinaryName(arch))
}

// DownloadURL constructs the panel download URL sent to agents for version and arch.
func (s ArtifactStager) DownloadURL(panelURL, version, arch string) string {
	return strings.TrimRight(panelURL, "/") + s.downloadPrefix() + version + "/" + s.BinaryName(arch)
}

func isCanonicalRelease(version string) bool {
	v, ok := selfupdate.Parse(version)
	return ok && v.String() == version
}

// Stage verifies the signed release manifest for version, checks whether the
// cached binary for arch already matches the signed SHA-256 digest, and
// downloads/verifies it atomically if not. Returns the verified hex SHA-256.
func (s ArtifactStager) Stage(ctx context.Context, version, arch string) (string, error) {
	if !validPluginName.MatchString(s.Name) {
		return "", errors.New("invalid plugin name")
	}
	if !isCanonicalRelease(version) {
		return "", fmt.Errorf("%s requires a released version", s.label())
	}
	if arch != "amd64" && arch != "arm64" {
		return "", fmt.Errorf("unsupported %s architecture", s.label())
	}

	httpClient := s.HTTP
	if httpClient == nil {
		httpClient = updates.NewHTTPClient(30 * time.Second)
	}
	releaseURL := s.ReleaseURL
	if releaseURL == "" {
		releaseURL = updates.DefaultReleaseURL
	}
	pubKey := s.PublicKey
	if pubKey == "" {
		pubKey = updates.ReleasePublicKey
	}

	label := s.label()
	name := s.BinaryName(arch)
	dir := filepath.Join(s.DataDir, "plugins", s.Name, version)
	path := filepath.Join(dir, name)
	maxBytes := s.maxBytes()

	// A plugin shipped beside this panel build comes first: it was verified at install time
	// alongside the panel binary and works on air-gapped or pre-release hosts without network.
	if sum, ok, err := s.stageBundled(version, name, dir, path, maxBytes); ok || err != nil {
		return sum, err
	}

	client := &updates.Client{ReleaseURL: releaseURL, HTTP: httpClient}
	rel, err := client.Release(ctx, version)
	if err != nil {
		return "", fmt.Errorf("%s release metadata unavailable", label)
	}
	readAsset := func(assetName string) ([]byte, error) {
		a, ok := rel.Assets[assetName]
		if !ok {
			return nil, fmt.Errorf("%s signed artifact missing from release", label)
		}
		var b bytes.Buffer
		if err := client.Download(ctx, a, &b, 1<<20); err != nil {
			return nil, fmt.Errorf("%s release verification files unavailable", label)
		}
		return b.Bytes(), nil
	}
	sums, err := readAsset(updates.SumsAsset)
	if err != nil {
		return "", err
	}
	sig, err := readAsset(updates.SigAsset)
	if err != nil {
		return "", err
	}
	if updates.VerifyReleaseSignature(pubKey, rel.Tag, sums, sig) != nil {
		return "", fmt.Errorf("%s release signature invalid", label)
	}
	hashes, err := updates.ParseSums(sums)
	if err != nil || len(hashes[name]) != 64 {
		return "", fmt.Errorf("%s checksum absent from signed manifest", label)
	}
	sum := hashes[name]

	if f, e := os.Open(path); e == nil {
		h := sha256.New()
		_, e = io.Copy(h, io.LimitReader(f, maxBytes+1))
		_ = f.Close()
		if e == nil && hex.EncodeToString(h.Sum(nil)) == sum {
			return sum, nil
		}
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	asset, ok := rel.Assets[name]
	if !ok {
		return "", fmt.Errorf("this release has no %s plugin", label)
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()

	if err := client.Download(ctx, asset, f, maxBytes); err != nil {
		return "", fmt.Errorf("%s download failed", label)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	tmp, err := selfupdate.WriteFileSync(dir, ".verified-*", f, 0o600, maxBytes, sum)
	if err != nil {
		return "", fmt.Errorf("%s artifact checksum failed", label)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return sum, nil
}

func (s ArtifactStager) bundledDir() string {
	if s.BundledDir != "" {
		return s.BundledDir
	}
	if s.DataDir != "" {
		return filepath.Join(s.DataDir, "plugins", "bundled")
	}
	return ""
}

func openVerifiedRegular(path string, maxBytes int64) (*os.File, string) {
	li, err := os.Lstat(path)
	if err != nil || !li.Mode().IsRegular() {
		return nil, ""
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ""
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(li, st) || st.Size() > maxBytes {
		_ = f.Close()
		return nil, ""
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil || n > maxBytes {
		_ = f.Close()
		return nil, ""
	}
	return f, hex.EncodeToString(h.Sum(nil))
}

func fileSHA256(path string, maxBytes int64) string {
	f, sum := openVerifiedRegular(path, maxBytes)
	if f != nil {
		_ = f.Close()
	}
	return sum
}

func (s ArtifactStager) stageBundled(version, name, dir, path string, maxBytes int64) (sum string, ok bool, err error) {
	bdir := s.bundledDir()
	if bdir == "" {
		return "", false, nil
	}
	src := filepath.Join(bdir, version, name)
	// Open, verify non-symlink regular file + size cap, and hash on a single fd to avoid TOCTOU.
	f, sum := openVerifiedRegular(src, maxBytes)
	if f == nil || sum == "" {
		return "", false, nil
	}
	defer f.Close()
	if fileSHA256(path, maxBytes) == sum {
		return sum, true, nil
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return "", true, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", true, err
	}
	tmp, err := selfupdate.WriteFileSync(dir, ".verified-*", f, 0o600, maxBytes, sum)
	if err != nil {
		return "", true, fmt.Errorf("bundled %s plugin changed while staging", s.label())
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", true, err
	}
	return sum, true, nil
}

// DownloadHandler serves staged plugin artifacts at
// <DownloadPrefix><version>/berth-<Name>-linux-<arch> with immutable cache headers.
func (s ArtifactStager) DownloadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !validPluginName.MatchString(s.Name) {
		http.NotFound(w, r)
		return
	}
	prefix := s.downloadPrefix()
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, prefix), "/")
	if len(parts) != 2 || !isCanonicalRelease(parts[0]) ||
		(parts[1] != s.BinaryName("amd64") && parts[1] != s.BinaryName("arm64")) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(s.DataDir, "plugins", s.Name, parts[0], parts[1]))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, parts[1], st.ModTime(), f)
}

// ServeHTTP implements http.Handler by delegating to DownloadHandler.
func (s ArtifactStager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.DownloadHandler(w, r)
}
