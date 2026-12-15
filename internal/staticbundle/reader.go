package staticbundle

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Bundle is an open, read-only store-mode .site archive with O(1) entry lookup.
// It is safe for concurrent read access until Close is called.
type Bundle struct {
	file      *os.File
	closeFile bool
	manifest  Manifest
	entries   map[string]*entryOffsets
}

type entryOffsets struct {
	meta      FileMeta
	rawOffset int64
	brOffset  int64 // -1 if absent
	gzOffset  int64 // -1 if absent
}

// Entry describes one file ready to be served via io.SectionReader.
type Entry struct {
	Path      string
	Meta      FileMeta
	rawOffset int64
	brOffset  int64
	gzOffset  int64
	file      *os.File
}

// ReadManifest reads and validates the manifest and ZIP headers without
// materializing any asset body or keeping the bundle open.
func ReadManifest(bundlePath string) (*Manifest, error) {
	b, err := Open(bundlePath)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	m := b.Manifest()
	return &m, nil
}

// ReadManifestFile reads and validates the manifest and ZIP headers directly from an
// already-opened *os.File via ReaderAt without re-opening by path or closing f.
func ReadManifestFile(f *os.File) (*Manifest, error) {
	b, err := OpenFile(f)
	if err != nil {
		return nil, err
	}
	m := b.Manifest()
	return &m, nil
}

// Open opens a .site bundle on disk, validates its manifest and store-mode ZIP layout,
// and builds an O(1) in-memory offset index.
func Open(bundlePath string) (*Bundle, error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return nil, err
	}
	b, err := openFile(f, true)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return b, nil
}

// OpenFile validates a .site bundle from an already-opened *os.File (reading via ReaderAt)
// and builds an O(1) in-memory offset index without re-opening by path. The caller retains
// ownership of f: Bundle.Close does not close f, and f must remain open while Bundle or any
// Entry reader returned by Lookup is in use.
func OpenFile(f *os.File) (*Bundle, error) {
	if f == nil {
		return nil, errors.New("staticbundle: nil file")
	}
	return openFile(f, false)
}

func openFile(f *os.File, closeFile bool) (*Bundle, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("staticbundle: bundle is not a regular file")
	}
	if fi.Size() > MaxBundleBytes {
		return nil, fmt.Errorf("staticbundle: file exceeds maximum bundle size (%d bytes)", fi.Size())
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return nil, fmt.Errorf("staticbundle: invalid zip: %w", err)
	}
	zipFiles := make(map[string]*zip.File, len(zr.File))
	for _, zf := range zr.File {
		if zf.Method != zip.Store {
			return nil, fmt.Errorf("staticbundle: entry %q is not store-mode", zf.Name)
		}
		if _, duplicate := zipFiles[zf.Name]; duplicate || !zf.Mode().IsRegular() || zf.CompressedSize64 != zf.UncompressedSize64 {
			return nil, fmt.Errorf("staticbundle: invalid store entry %q", zf.Name)
		}
		zipFiles[zf.Name] = zf
	}
	mf, ok := zipFiles[ManifestName]
	if !ok {
		return nil, errors.New("staticbundle: missing manifest")
	}
	if mf.UncompressedSize64 > 32<<20 {
		return nil, errors.New("staticbundle: manifest too large")
	}
	rc, err := mf.Open()
	if err != nil {
		return nil, fmt.Errorf("staticbundle: open manifest: %w", err)
	}
	mbytes, err := io.ReadAll(io.LimitReader(rc, (32<<20)+1))
	rc.Close()
	if err != nil {
		return nil, fmt.Errorf("staticbundle: read manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(mbytes, &manifest); err != nil {
		return nil, fmt.Errorf("staticbundle: decode manifest: %w", err)
	}
	if manifest.Version != ManifestVersion {
		return nil, fmt.Errorf("staticbundle: unsupported manifest version %d", manifest.Version)
	}
	if len(manifest.Files) > MaxFiles {
		return nil, fmt.Errorf("staticbundle: manifest file count exceeds limit")
	}
	if len(manifest.Redirects) > MaxRedirects {
		return nil, fmt.Errorf("staticbundle: manifest redirect count exceeds limit")
	}
	if len(manifest.Headers) > MaxHeaderGroups {
		return nil, fmt.Errorf("staticbundle: manifest header group count exceeds limit")
	}

	fileSize := fi.Size()
	entries := make(map[string]*entryOffsets, len(manifest.Files))
	for name, meta := range manifest.Files {
		clean, err := CleanPath(name)
		if err != nil || clean != name {
			return nil, fmt.Errorf("staticbundle: invalid manifest path %q", name)
		}
		if meta.Size < 0 || meta.Size > MaxFileBytes {
			return nil, fmt.Errorf("staticbundle: invalid size %d for %q", meta.Size, name)
		}
		zf, ok := zipFiles[name]
		if !ok {
			return nil, fmt.Errorf("staticbundle: manifest references missing entry %q", name)
		}
		off, err := zf.DataOffset()
		if err != nil {
			return nil, fmt.Errorf("staticbundle: data offset %q: %w", name, err)
		}
		if int64(zf.UncompressedSize64) != meta.Size {
			return nil, fmt.Errorf("staticbundle: size mismatch for %q", name)
		}
		if off < 0 || off > fileSize || meta.Size > fileSize-off {
			return nil, fmt.Errorf("staticbundle: entry %q bounds exceed bundle size", name)
		}
		eo := &entryOffsets{meta: meta, rawOffset: off, brOffset: -1, gzOffset: -1}
		if meta.BrotliSize < 0 || meta.BrotliSize > MaxFileBytes {
			return nil, fmt.Errorf("staticbundle: invalid brotli size %d for %q", meta.BrotliSize, name)
		}
		if meta.BrotliSize > 0 {
			bf, ok := zipFiles[BrotliPrefix+name]
			if !ok || int64(bf.UncompressedSize64) != meta.BrotliSize {
				return nil, fmt.Errorf("staticbundle: brotli entry mismatch for %q", name)
			}
			boff, err := bf.DataOffset()
			if err != nil || boff < 0 || boff > fileSize || meta.BrotliSize > fileSize-boff {
				return nil, fmt.Errorf("staticbundle: brotli entry %q bounds exceed bundle size", name)
			}
			eo.brOffset = boff
		}
		if meta.GzipSize < 0 || meta.GzipSize > MaxFileBytes {
			return nil, fmt.Errorf("staticbundle: invalid gzip size %d for %q", meta.GzipSize, name)
		}
		if meta.GzipSize > 0 {
			gf, ok := zipFiles[GzipPrefix+name]
			if !ok || int64(gf.UncompressedSize64) != meta.GzipSize {
				return nil, fmt.Errorf("staticbundle: gzip entry mismatch for %q", name)
			}
			goff, err := gf.DataOffset()
			if err != nil || goff < 0 || goff > fileSize || meta.GzipSize > fileSize-goff {
				return nil, fmt.Errorf("staticbundle: gzip entry %q bounds exceed bundle size", name)
			}
			eo.gzOffset = goff
		}
		entries[name] = eo
	}

	return &Bundle{
		file:      f,
		closeFile: closeFile,
		manifest:  manifest,
		entries:   entries,
	}, nil
}

// Close closes the underlying file handle when owned by Bundle (opened via Open).
func (b *Bundle) Close() error {
	if b == nil || b.file == nil || !b.closeFile {
		return nil
	}
	return b.file.Close()
}

// Manifest returns the parsed bundle manifest.
func (b *Bundle) Manifest() Manifest { return b.manifest }

// Lookup finds a normalized path (without leading "/") in O(1).
func (b *Bundle) Lookup(cleanPath string) (*Entry, bool) {
	eo, ok := b.entries[cleanPath]
	if !ok {
		return nil, false
	}
	return &Entry{
		Path:      cleanPath,
		Meta:      eo.meta,
		rawOffset: eo.rawOffset,
		brOffset:  eo.brOffset,
		gzOffset:  eo.gzOffset,
		file:      b.file,
	}, true
}

// HasBrotli reports whether a pre-compressed Brotli representation is stored.
func (e *Entry) HasBrotli() bool { return e.brOffset >= 0 && e.Meta.BrotliSize > 0 }

// HasGzip reports whether a pre-compressed Gzip representation is stored.
func (e *Entry) HasGzip() bool { return e.gzOffset >= 0 && e.Meta.GzipSize > 0 }

// RawReader returns a zero-copy SectionReader for the uncompressed file bytes.
func (e *Entry) RawReader() *io.SectionReader {
	return io.NewSectionReader(e.file, e.rawOffset, e.Meta.Size)
}

// BrotliReader returns a zero-copy SectionReader for the pre-compressed Brotli bytes.
func (e *Entry) BrotliReader() *io.SectionReader {
	if !e.HasBrotli() {
		return nil
	}
	return io.NewSectionReader(e.file, e.brOffset, e.Meta.BrotliSize)
}

// GzipReader returns a zero-copy SectionReader for the pre-compressed Gzip bytes.
func (e *Entry) GzipReader() *io.SectionReader {
	if !e.HasGzip() {
		return nil
	}
	return io.NewSectionReader(e.file, e.gzOffset, e.Meta.GzipSize)
}

// VerifyFileSHA256 computes the SHA-256 hex digest of the file at p and checks it against expected (if non-empty).
func VerifyFileSHA256(p, expected string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if expected != "" && got != expected {
		return got, n, fmt.Errorf("sha256 mismatch: got %s, want %s", got, expected)
	}
	return got, n, nil
}
