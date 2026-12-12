// Package staticbundle builds, validates, and opens Berth's read-only store-mode .site
// packfiles for zero-container static site hosting.
package staticbundle

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/evumi/berth/internal/core"
)

const (
	ManifestVersion  = 1
	ManifestName     = "_berth_manifest.json"
	BrotliPrefix     = ".__berth_br/"
	GzipPrefix       = ".__berth_gz/"
	RedirectsFile    = "_redirects"
	HeadersFile      = "_headers"
	MaxFileBytes     = 32 << 20  // 32 MiB per file
	MaxFiles         = 20000     // 20,000 files per bundle
	MaxBundleBytes   = 256 << 20 // 256 MiB total .site packfile
	MaxRedirects     = 200
	MaxHeaderGroups  = 100
	MaxRuleFileBytes = 256 << 10 // 256 KiB for _redirects / _headers
)

// Manifest is stored as _berth_manifest.json inside every .site archive.
type Manifest struct {
	RuleSources *RuleSources        `json:"rule_sources,omitempty"`
	Version     int                 `json:"version"`
	Files       map[string]FileMeta `json:"files"`
	Redirects   []RedirectRule      `json:"redirects,omitempty"`
	Headers     []HeaderRule        `json:"headers,omitempty"`
	FileCount   int                 `json:"file_count"`
	RawBytes    int64               `json:"raw_bytes"`
}

// FileMeta describes one static file stored in the packfile.
type FileMeta struct {
	SHA256      string `json:"sha256"`
	ETag        string `json:"etag"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type"`
	Immutable   bool   `json:"immutable,omitempty"`
	BrotliSize  int64  `json:"br_size,omitempty"`
	GzipSize    int64  `json:"gz_size,omitempty"`
}

// PackOptions supplies declarative rules that take precedence over _redirects and _headers files.
type PackOptions struct {
	fileRedirects []RedirectRule
	fileHeaders   []HeaderRule
	Redirects     []core.StaticRedirect
	Headers       []core.StaticHeader
	// Ignore allows callers (e.g. CLI .berthignore) to skip relative paths in PackDir.
	Ignore            func(rel string, isDir bool) bool
	StripSingleRoot   bool
	PromoteSingleHTML bool
}

// PackResult summarizes a generated .site bundle.
type PackResult struct {
	SHA256       string
	SizeBytes    int64
	FileCount    int
	Manifest     *Manifest
	RulesJSON    []byte
	StrippedRoot string // original top-level directory, if removed
	PromotedHTML string // original relative path, if renamed to index.html
}

// CompiledRules is the serialized JSON representation of compiled redirects & headers.
type CompiledRules struct {
	Redirects []RedirectRule `json:"redirects,omitempty"`
	Headers   []HeaderRule   `json:"headers,omitempty"`
}

var compressibleExts = map[string]bool{
	".html": true,
	".htm":  true,
	".js":   true,
	".mjs":  true,
	".cjs":  true,
	".css":  true,
	".svg":  true,
	".json": true,
	".xml":  true,
	".txt":  true,
	".wasm": true,
}

// CleanPath normalizes a file path inside a bundle and rejects traversal or reserved paths.
func CleanPath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty path")
	}
	// A ZIP name (including the longest compression prefix) must fit uint16.
	if len(raw) > (1<<16)-1-len(BrotliPrefix) {
		return "", errors.New("path too long for a static bundle")
	}
	if !utf8.ValidString(raw) || strings.ContainsAny(raw, "\\\x00") {
		return "", fmt.Errorf("invalid path %q: forbidden character", raw)
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("invalid path %q: control character", raw)
		}
	}
	p := strings.TrimPrefix(raw, "./")
	if p == "" {
		return "", errors.New("empty path")
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." || len(seg) >= 2 && seg[1] == ':' && isASCIILetter(seg[0]) {
			return "", fmt.Errorf("invalid path %q: illegal segment %q", raw, seg)
		}
	}
	cleaned := path.Clean(p)
	if cleaned != p || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("invalid path %q", raw)
	}
	if isReservedPath(cleaned) {
		return "", fmt.Errorf("reserved path %q is not allowed in static bundle", cleaned)
	}
	return cleaned, nil
}

func isASCIILetter(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func isReservedPath(p string) bool {
	// Check every component before stripping a wrapper directory.
	for seg := range strings.SplitSeq(p, "/") {
		switch seg {
		case "_berth", ManifestName, ".__berth_br", ".__berth_gz", "._berth_br", "._berth_gz", ".git":
			return true
		}
	}
	return false
}

// PackDir walks dir without following symlinks and writes a validated store-mode .site bundle to destPath.
func PackDir(dir, destPath string, opts PackOptions) (*PackResult, error) {
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("staticbundle: stat source dir: %w", err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("staticbundle: %q is not a directory", dir)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("staticbundle: open source dir: %w", err)
	}
	defer root.Close()
	var inputs packInputs
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		relOS, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if opts.Ignore != nil && opts.Ignore(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("staticbundle: symlink %q is not allowed", rel)
		}
		if d.IsDir() {
			_, err := CleanPath(rel)
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("staticbundle: special file %q (mode %v) is not allowed", rel, d.Type())
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if err := checkHardlink(info, rel); err != nil {
			return err
		}
		return inputs.add(rel, info.Size(), func() (io.ReadCloser, error) {
			f, err := root.Open(relOS)
			if err != nil {
				return nil, err
			}
			fi, err := f.Stat()
			if err != nil || !fi.Mode().IsRegular() || !os.SameFile(info, fi) {
				f.Close()
				return nil, fmt.Errorf("staticbundle: source file %q changed during packing", rel)
			}
			if err := checkHardlink(fi, rel); err != nil {
				f.Close()
				return nil, err
			}
			return f, nil
		})
	})
	if err != nil {
		return nil, err
	}
	return inputs.pack(destPath, opts)
}

// MaxTarStreamBytes bounds the decompressed tar stream accepted by PackTar (2x MaxBundleBytes).
const MaxTarStreamBytes = MaxBundleBytes * 2

// MaxTarEntries caps total tar headers (including directories and PAX/GNU headers) in PackTar.
const MaxTarEntries = MaxFiles * 2

type boundedReader struct {
	r   io.Reader
	rem int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.rem <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("staticbundle: tar stream exceeds %d MiB decompressed limit", MaxTarStreamBytes>>20)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.rem {
		p = p[:b.rem]
	}
	n, err := b.r.Read(p)
	b.rem -= int64(n)
	return n, err
}

// PackTar reads a tar stream (e.g. from BuildKit ExporterTar or CLI upload) and writes a validated
// store-mode .site bundle to destPath.
func PackTar(r io.Reader, destPath string, opts PackOptions) (*PackResult, error) {
	stream := &boundedReader{r: r, rem: MaxTarStreamBytes}
	tr := tar.NewReader(stream)

	// Keep BuildKit's default path streaming. Renames require seeing all paths first,
	// so spool only regular file bytes to one private file, never to uploaded paths.
	var inputs packInputs
	var spool *os.File
	var pw *packWriter
	var err error
	if opts.StripSingleRoot || opts.PromoteSingleHTML {
		spool, err = os.CreateTemp("", "berth-tar-*")
		if err != nil {
			return nil, fmt.Errorf("staticbundle: create spool: %w", err)
		}
		defer os.Remove(spool.Name())
		defer spool.Close()
	} else {
		pw, err = newPackWriter(destPath, opts)
		if err != nil {
			return nil, err
		}
		defer pw.cleanupOnErr()
	}

	for n := 0; ; n++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("staticbundle: read tar: %w", err)
		}
		if n >= MaxTarEntries {
			return nil, fmt.Errorf("staticbundle: tar exceeds %d entry limit", MaxTarEntries)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := checkDirectory(hdr.Name); err != nil {
				return nil, err
			}
		case tar.TypeReg, tar.TypeRegA:
			name, err := CleanPath(hdr.Name)
			if err != nil {
				return nil, fmt.Errorf("staticbundle: %w", err)
			}
			if hdr.Size > MaxFileBytes {
				return nil, fmt.Errorf("staticbundle: file %q exceeds %d MiB", name, MaxFileBytes>>20)
			}
			if ignoreArchiveFile(name, opts) {
				continue
			}
			if pw != nil {
				if err := pw.addFile(name, tr, hdr.Size); err != nil {
					return nil, err
				}
				continue
			}
			offset, size := inputs.total, hdr.Size
			if err := inputs.add(name, size, func() (io.ReadCloser, error) {
				return io.NopCloser(io.NewSectionReader(spool, offset, size)), nil
			}); err != nil {
				return nil, err
			}
			if _, err := io.CopyN(spool, tr, size); err != nil {
				return nil, fmt.Errorf("staticbundle: spool tar: %w", err)
			}
		case tar.TypeSymlink:
			return nil, fmt.Errorf("staticbundle: symlink %q is not allowed", hdr.Name)
		case tar.TypeLink:
			return nil, fmt.Errorf("staticbundle: hardlink %q is not allowed", hdr.Name)
		case tar.TypeXGlobalHeader:
			continue
		default:
			return nil, fmt.Errorf("staticbundle: unsupported tar entry %q (type %q)", hdr.Name, hdr.Typeflag)
		}
	}
	// Consume padding and verify a gzip trailer through the same decompression cap.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return nil, fmt.Errorf("staticbundle: tar trailer: %w", err)
	}
	if pw != nil {
		return pw.finish()
	}
	return inputs.pack(destPath, opts)
}

type packWriter struct {
	destPath string
	tmpPath  string
	file     *os.File
	cw       *countingHashWriter
	zw       *zip.Writer
	opts     PackOptions
	manifest *Manifest
	seen     map[string]bool

	redirectsRaw []byte
	headersRaw   []byte
	done         bool
}

type countingHashWriter struct {
	w io.Writer
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
	n int64
}

func (c *countingHashWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > MaxBundleBytes {
		return 0, fmt.Errorf("staticbundle: bundle exceeds maximum size of %d MiB", MaxBundleBytes>>20)
	}
	n, err := c.w.Write(p)
	if n > 0 {
		_, _ = c.h.Write(p[:n])
		c.n += int64(n)
	}
	return n, err
}

func newPackWriter(destPath string, opts PackOptions) (*packWriter, error) {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return nil, fmt.Errorf("staticbundle: mkdir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".site-pack-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("staticbundle: create temp: %w", err)
	}
	cw := &countingHashWriter{w: tmp, h: sha256.New()}
	return &packWriter{
		destPath: destPath,
		tmpPath:  tmp.Name(),
		file:     tmp,
		cw:       cw,
		zw:       zip.NewWriter(cw),
		opts:     opts,
		manifest: &Manifest{
			Version: ManifestVersion,
			Files:   map[string]FileMeta{},
		},
		seen: map[string]bool{},
	}, nil
}

func (pw *packWriter) cleanupOnErr() {
	if !pw.done {
		_ = pw.zw.Close()
		_ = pw.file.Close()
		_ = os.Remove(pw.tmpPath)
	}
}

func (pw *packWriter) addFile(rawPath string, r io.Reader, declaredSize int64) error {
	clean, err := CleanPath(rawPath)
	if err != nil {
		return fmt.Errorf("staticbundle: %w", err)
	}
	if pw.seen[clean] {
		return fmt.Errorf("staticbundle: duplicate path %q", clean)
	}
	pw.seen[clean] = true

	if len(pw.seen) > MaxFiles {
		return fmt.Errorf("staticbundle: exceeds maximum file count of %d", MaxFiles)
	}
	if declaredSize < 0 || declaredSize > MaxFileBytes {
		return fmt.Errorf("staticbundle: file %q exceeds maximum file size of %d MiB", clean, MaxFileBytes>>20)
	}

	// Capture top-level _redirects and _headers for compilation; do not serve them publicly.
	if clean == RedirectsFile || clean == HeadersFile {
		data, err := readBounded(r, MaxRuleFileBytes, clean)
		if err != nil {
			return err
		}
		if clean == RedirectsFile {
			pw.redirectsRaw = data
		} else {
			pw.headersRaw = data
		}
		return nil
	}

	data, err := readBounded(r, MaxFileBytes, clean)
	if err != nil {
		return err
	}

	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])
	ct := detectContentType(clean, data)

	meta := FileMeta{
		SHA256:      hexSum,
		ETag:        `"` + hexSum[:32] + `"`,
		Size:        int64(len(data)),
		ContentType: ct,
		Immutable:   isFingerprinted(clean),
	}

	if err := pw.writeStoreEntry(clean, data); err != nil {
		return err
	}

	if shouldCompress(clean, len(data)) {
		if br, ok := compressBrotli(data); ok {
			if err := pw.writeStoreEntry(BrotliPrefix+clean, br); err != nil {
				return err
			}
			meta.BrotliSize = int64(len(br))
		}
		if gz, ok := compressGzip(data); ok {
			if err := pw.writeStoreEntry(GzipPrefix+clean, gz); err != nil {
				return err
			}
			meta.GzipSize = int64(len(gz))
		}
	}

	pw.manifest.Files[clean] = meta
	pw.manifest.FileCount++
	pw.manifest.RawBytes += meta.Size
	return nil
}

func (pw *packWriter) writeStoreEntry(name string, data []byte) error {
	fh := &zip.FileHeader{
		Name:   name,
		Method: zip.Store,
	}
	w, err := pw.zw.CreateHeader(fh)
	if err != nil {
		return fmt.Errorf("staticbundle: zip header %q: %w", name, err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("staticbundle: write %q: %w", name, err)
	}
	return nil
}

func (pw *packWriter) finish() (*PackResult, error) {
	if pw.manifest.FileCount == 0 {
		return nil, errors.New("staticbundle: no files to publish")
	}
	// Compile redirects: declarative (berth.json / service config) first, then _redirects file.
	fileRedirects := pw.opts.fileRedirects
	if len(pw.redirectsRaw) > 0 {
		var err error
		fileRedirects, err = ParseRedirects(pw.redirectsRaw)
		if err != nil {
			return nil, fmt.Errorf("staticbundle: %s: %w", RedirectsFile, err)
		}
	}
	declRedirects, err := CompileRedirects(pw.opts.Redirects)
	if err != nil {
		return nil, fmt.Errorf("staticbundle: redirects config: %w", err)
	}
	allRedirects := make([]RedirectRule, 0, len(declRedirects)+len(fileRedirects))
	allRedirects = append(allRedirects, declRedirects...)
	allRedirects = append(allRedirects, fileRedirects...)
	if len(allRedirects) > MaxRedirects {
		return nil, fmt.Errorf("staticbundle: total redirect rules (%d) exceed limit of %d", len(allRedirects), MaxRedirects)
	}
	if err := DetectRedirectCycles(allRedirects); err != nil {
		return nil, fmt.Errorf("staticbundle: %w", err)
	}
	pw.manifest.Redirects = allRedirects

	// Compile headers: _headers file first, then declarative (berth.json / service config) so declarative
	// overrides / takes precedence when headers are applied in order.
	fileHeaders := pw.opts.fileHeaders
	if len(pw.headersRaw) > 0 {
		fileHeaders, err = ParseHeaders(pw.headersRaw)
		if err != nil {
			return nil, fmt.Errorf("staticbundle: %s: %w", HeadersFile, err)
		}
	}
	declHeaders, err := CompileHeaders(pw.opts.Headers)
	if err != nil {
		return nil, fmt.Errorf("staticbundle: headers config: %w", err)
	}
	allHeaders := make([]HeaderRule, 0, len(fileHeaders)+len(declHeaders))
	allHeaders = append(allHeaders, fileHeaders...)
	allHeaders = append(allHeaders, declHeaders...)
	if len(allHeaders) > MaxHeaderGroups {
		return nil, fmt.Errorf("staticbundle: total header rule groups (%d) exceed limit of %d", len(allHeaders), MaxHeaderGroups)
	}
	pw.manifest.Headers = allHeaders
	if len(allHeaders)+len(allRedirects) > 0 {
		pw.manifest.RuleSources = &RuleSources{Redirects: len(fileRedirects), Headers: len(fileHeaders)}
	}

	manifestJSON, err := json.Marshal(pw.manifest)
	if err != nil {
		return nil, fmt.Errorf("staticbundle: marshal manifest: %w", err)
	}
	if len(manifestJSON) > MaxFileBytes {
		return nil, errors.New("staticbundle: manifest too large")
	}
	if err := pw.writeStoreEntry(ManifestName, manifestJSON); err != nil {
		return nil, err
	}
	if err := pw.zw.Close(); err != nil {
		return nil, fmt.Errorf("staticbundle: close zip: %w", err)
	}
	if err := pw.file.Sync(); err != nil {
		return nil, fmt.Errorf("staticbundle: sync: %w", err)
	}
	if err := pw.file.Close(); err != nil {
		return nil, fmt.Errorf("staticbundle: close: %w", err)
	}
	if err := os.Chmod(pw.tmpPath, 0o600); err != nil {
		return nil, fmt.Errorf("staticbundle: chmod: %w", err)
	}
	if err := os.Rename(pw.tmpPath, pw.destPath); err != nil {
		return nil, fmt.Errorf("staticbundle: rename: %w", err)
	}
	pw.done = true

	rulesJSON, err := json.Marshal(CompiledRules{
		Redirects: pw.manifest.Redirects,
		Headers:   pw.manifest.Headers,
	})
	if err != nil {
		return nil, err
	}
	return &PackResult{
		SHA256:    hex.EncodeToString(pw.cw.h.Sum(nil)),
		SizeBytes: pw.cw.n,
		FileCount: pw.manifest.FileCount,
		Manifest:  pw.manifest,
		RulesJSON: rulesJSON,
	}, nil
}

func readBounded(r io.Reader, limit int64, name string) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("staticbundle: read %q: %w", name, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("staticbundle: file %q exceeds limit of %d bytes", name, limit)
	}
	return b, nil
}

func shouldCompress(cleanPath string, size int) bool {
	if size == 0 {
		return false
	}
	ext := strings.ToLower(path.Ext(cleanPath))
	return compressibleExts[ext]
}

func compressBrotli(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, 5)
	if _, err := w.Write(raw); err != nil {
		return nil, false
	}
	if err := w.Close(); err != nil {
		return nil, false
	}
	b := buf.Bytes()
	if int64(len(b))*10 >= int64(len(raw))*9 {
		return nil, false
	}
	return b, true
}

func compressGzip(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, false
	}
	if _, err := w.Write(raw); err != nil {
		return nil, false
	}
	if err := w.Close(); err != nil {
		return nil, false
	}
	b := buf.Bytes()
	if int64(len(b))*10 >= int64(len(raw))*9 {
		return nil, false
	}
	return b, true
}

func detectContentType(cleanPath string, data []byte) string {
	ext := strings.ToLower(path.Ext(cleanPath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs", ".cjs":
		return "application/javascript; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".wasm":
		return "application/wasm"
	case ".xml":
		return "application/xml; charset=utf-8"
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".ico":
		return "image/x-icon"
	case ".webp":
		return "image/webp"
	case ".avif":
		return "image/avif"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".webmanifest":
		return "application/manifest+json; charset=utf-8"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	if len(data) == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(data)
}

var fingerprintRe = regexp.MustCompile(`[.-]([0-9a-fA-F]{8,}|[A-Za-z0-9_-]{8,})\.[A-Za-z0-9]+$`)

func isFingerprinted(cleanPath string) bool {
	ext := strings.ToLower(path.Ext(cleanPath))
	if ext == ".html" || ext == ".htm" || ext == ".xml" || ext == ".txt" || ext == ".webmanifest" {
		return false
	}
	base := strings.ToLower(path.Base(cleanPath))
	if base == "sw.js" || base == "service-worker.js" || base == "manifest.json" || base == "favicon.ico" {
		return false
	}
	if strings.HasPrefix(cleanPath, "_next/static/") || strings.HasPrefix(cleanPath, "_astro/") {
		return true
	}
	m := fingerprintRe.FindStringSubmatch(path.Base(cleanPath))
	if len(m) < 2 {
		return false
	}
	token := m[1]
	hasDigit := false
	hasLetter := false
	for _, r := range token {
		if r >= '0' && r <= '9' {
			hasDigit = true
		} else if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLetter = true
		}
	}
	return hasDigit && hasLetter
}
