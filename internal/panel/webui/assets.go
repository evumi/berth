package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
)

func inflate(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func inflateBrotli(data []byte) ([]byte, error) {
	return io.ReadAll(brotli.NewReader(bytes.NewReader(data)))
}

func readIdentity(fsys fs.FS, name string) ([]byte, error) {
	data, err := fs.ReadFile(fsys, name)
	if err == nil {
		return data, nil
	}
	data, err = fs.ReadFile(fsys, name+".gz")
	if err == nil {
		return inflate(data)
	}
	data, err = fs.ReadFile(fsys, name+".br")
	if err != nil {
		return nil, err
	}
	return inflateBrotli(data)
}

// Negotiate best acceptable encoding: prefers br > gzip > identity by q-value.
// An absent header uses identity, and an explicit q=0 takes precedence over wildcard.
func contentEncoding(header string, hasBr, hasGz bool) (string, bool) {
	qualities := map[string]float64{}
	for item := range strings.SplitSeq(header, ",") {
		parts := strings.Split(item, ";")
		coding := strings.ToLower(strings.TrimSpace(parts[0]))
		if coding == "" {
			continue
		}
		q := 1.0
		for _, parameter := range parts[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(key, "q") {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || !(parsed >= 0 && parsed <= 1) {
					q = 0
				} else {
					q = parsed
				}
			}
		}
		qualities[coding] = q
	}
	identity, explicitIdentity := qualities["identity"]
	if !explicitIdentity {
		identity = 1
		if wildcard, ok := qualities["*"]; ok && wildcard == 0 {
			identity = 0
		}
	}
	brQ, explicitBr := qualities["br"]
	if !explicitBr {
		brQ = qualities["*"]
	}
	gzQ, explicitGz := qualities["gzip"]
	if !explicitGz {
		gzQ = qualities["*"]
	}
	bestEnc, bestQ := "", -1.0
	if hasBr && brQ > 0 && (!explicitIdentity || brQ >= identity) {
		bestEnc, bestQ = "br", brQ
	}
	if hasGz && gzQ > 0 && (!explicitIdentity || gzQ >= identity) && gzQ > bestQ {
		bestEnc, bestQ = "gzip", gzQ
	}
	if bestEnc != "" {
		return bestEnc, true
	}
	return "", identity > 0
}

type assetRepresentation struct {
	size int64
	etag string
}

type assetMetadata struct {
	once        sync.Once
	hasRaw      bool
	hasGz       bool
	hasBr       bool
	identity    assetRepresentation
	gzip        assetRepresentation
	brotli      assetRepresentation
	contentType string
	snapshotRaw []byte // Only mutable filesystems retain bytes, for this response alone.
	snapshotGz  []byte
	snapshotBr  []byte
	err         error
}

// Packed assets are immutable for this handler's lifetime. Retain only metadata; the large
// identity body is streamed for its first hash and is never kept in the handler cache.
func (h *handler) assetMetadata(name string) (*assetMetadata, bool) {
	if cached, ok := h.assets.Load(name); ok {
		return cached.(*assetMetadata), true
	}
	var hasBr, hasGz, hasRaw bool
	if info, err := fs.Stat(h.fsys, name+".br"); err == nil && !info.IsDir() {
		hasBr = true
	}
	if info, err := fs.Stat(h.fsys, name+".gz"); err == nil && !info.IsDir() {
		hasGz = true
	}
	if info, err := fs.Stat(h.fsys, name); err == nil && !info.IsDir() {
		hasRaw = true
	}
	if !hasBr && !hasGz && !hasRaw {
		return nil, false
	}
	meta := &assetMetadata{hasRaw: hasRaw, hasGz: hasGz, hasBr: hasBr}
	if !h.immutableAssets {
		return meta, true
	}
	cached, _ := h.assets.LoadOrStore(name, meta)
	return cached.(*assetMetadata), true
}

func (h *handler) prepareAsset(name string, meta *assetMetadata) {
	meta.once.Do(func() {
		var rawData, gzData, brData []byte
		var err error
		if meta.hasBr {
			brData, err = fs.ReadFile(h.fsys, name+".br")
			if err != nil {
				meta.err = err
				return
			}
			meta.brotli = assetRepresentation{int64(len(brData)), fmt.Sprintf(`"%x"`, sha256.Sum256(brData))}
			if !h.immutableAssets {
				meta.snapshotBr = brData
			}
		}
		if meta.hasGz {
			gzData, err = fs.ReadFile(h.fsys, name+".gz")
			if err != nil {
				meta.err = err
				return
			}
			meta.gzip = assetRepresentation{int64(len(gzData)), fmt.Sprintf(`"%x"`, sha256.Sum256(gzData))}
			if !h.immutableAssets {
				meta.snapshotGz = gzData
			}
		}
		if meta.hasRaw && !meta.hasGz && !meta.hasBr {
			rawData, err = fs.ReadFile(h.fsys, name)
			if err != nil {
				meta.err = err
				return
			}
			if !h.immutableAssets {
				meta.snapshotRaw = rawData
			}
		}

		var reader io.Reader
		var closer io.Closer
		switch {
		case rawData != nil:
			reader = bytes.NewReader(rawData)
		case gzData != nil:
			gz, err := gzip.NewReader(bytes.NewReader(gzData))
			if err != nil {
				meta.err = err
				return
			}
			reader, closer = gz, gz
		case brData != nil:
			reader = brotli.NewReader(bytes.NewReader(brData))
		}
		if closer != nil {
			defer closer.Close()
		}
		hash := sha256.New()
		reader = io.TeeReader(reader, hash)
		prefix := make([]byte, 512)
		n, err := io.ReadFull(reader, prefix)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			meta.err = err
			return
		}
		rest, err := io.Copy(io.Discard, reader)
		if err != nil {
			meta.err = err
			return
		}
		meta.identity = assetRepresentation{int64(n) + rest, fmt.Sprintf(`"%x"`, hash.Sum(nil))}
		meta.contentType = docsContentTypes[path.Ext(name)]
		if meta.contentType == "" {
			meta.contentType = mime.TypeByExtension(path.Ext(name))
		}
		if meta.contentType == "" {
			meta.contentType = http.DetectContentType(prefix[:n])
		}
	})
}

// The docs pages ship Markdown twins, llms.txt and JSON data as plain files. A host's mime table
// may lack .md (the sniffed type would be text/plain), so these are fixed rather than looked up.
var docsContentTypes = map[string]string{
	".md":   "text/markdown; charset=utf-8",
	".txt":  "text/plain; charset=utf-8",
	".json": "application/json",
}

type assetBody struct {
	fsys      fs.FS
	name      string
	inflateGz bool
	inflateBr bool
	once      sync.Once
	data      []byte
	err       error
}

func (b *assetBody) ReadAt(p []byte, offset int64) (int, error) {
	b.once.Do(func() {
		b.data, b.err = fs.ReadFile(b.fsys, b.name)
		if b.err == nil && b.inflateGz {
			b.data, b.err = inflate(b.data)
		} else if b.err == nil && b.inflateBr {
			b.data, b.err = inflateBrotli(b.data)
		}
	})
	if b.err != nil {
		return 0, b.err
	}
	return bytes.NewReader(b.data).ReadAt(p, offset)
}

// lazyOpenReader opens an immutable fs.File on first Read/Seek when it supports io.ReadSeeker
// (such as embed.FS, which reads directly from read-only binary memory with 0 heap copies).
type lazyOpenReader struct {
	fsys   fs.FS
	name   string
	size   int64
	f      fs.File
	rs     io.ReadSeeker
	opened bool
	err    error
}

func (l *lazyOpenReader) open() error {
	if l.opened {
		return l.err
	}
	l.opened = true
	f, err := l.fsys.Open(l.name)
	if err != nil {
		l.err = err
		return err
	}
	if rs, ok := f.(io.ReadSeeker); ok {
		l.f, l.rs = f, rs
		return nil
	}
	_ = f.Close()
	data, err := fs.ReadFile(l.fsys, l.name)
	if err != nil {
		l.err = err
		return err
	}
	l.rs = bytes.NewReader(data)
	return nil
}

func (l *lazyOpenReader) Read(p []byte) (int, error) {
	if err := l.open(); err != nil {
		return 0, err
	}
	return l.rs.Read(p)
}

func (l *lazyOpenReader) Seek(offset int64, whence int) (int64, error) {
	if !l.opened {
		switch whence {
		case io.SeekEnd:
			if offset == 0 {
				return l.size, nil
			}
		case io.SeekStart:
			if offset == 0 {
				return 0, nil
			}
		}
	}
	if err := l.open(); err != nil {
		return 0, err
	}
	return l.rs.Seek(offset, whence)
}

func (l *lazyOpenReader) Close() {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

func (h *handler) serveAsset(w http.ResponseWriter, r *http.Request, name string) bool {
	meta, exists := h.assetMetadata(name)
	if !exists {
		return false
	}
	h.setSecurityHeaders(w, r, "")
	w.Header().Add("Vary", "Accept-Encoding")
	encoding, acceptable := contentEncoding(strings.Join(r.Header.Values("Accept-Encoding"), ","), meta.hasBr, meta.hasGz)
	if !acceptable {
		http.Error(w, "no acceptable content encoding", http.StatusNotAcceptable)
		return true
	}
	h.prepareAsset(name, meta)
	if meta.err != nil {
		http.Error(w, "invalid web asset", http.StatusInternalServerError)
		return true
	}

	var stored string
	var inflateGz, inflateBr bool
	representation := meta.identity
	switch encoding {
	case "br":
		stored = name + ".br"
		w.Header().Set("Content-Encoding", "br")
		representation = meta.brotli
	case "gzip":
		stored = name + ".gz"
		w.Header().Set("Content-Encoding", "gzip")
		representation = meta.gzip
	default:
		switch {
		case meta.hasRaw && !meta.hasGz && !meta.hasBr:
			stored = name
		case meta.hasGz:
			stored = name + ".gz"
			inflateGz = true
		case meta.hasBr:
			stored = name + ".br"
			inflateBr = true
		default:
			stored = name
		}
	}

	var content io.ReadSeeker
	var closeLazy func()
	if !h.immutableAssets {
		// Metadata and body must describe the same snapshot even if a rebuild replaces the file.
		var data []byte
		var err error
		switch {
		case encoding == "br":
			data = meta.snapshotBr
		case encoding == "gzip":
			data = meta.snapshotGz
		case inflateGz:
			data, err = inflate(meta.snapshotGz)
		case inflateBr:
			data, err = inflateBrotli(meta.snapshotBr)
		default:
			data = meta.snapshotRaw
		}
		if err != nil {
			http.Error(w, "invalid web asset", http.StatusInternalServerError)
			return true
		}
		content = bytes.NewReader(data)
	} else if !inflateGz && !inflateBr {
		// Zero-copy streaming from embed.FS RODATA; HEAD/304 never open or read the file.
		lr := &lazyOpenReader{fsys: h.fsys, name: stored, size: representation.size}
		closeLazy = lr.Close
		content = lr
	} else {
		body := &assetBody{fsys: h.fsys, name: stored, inflateGz: inflateGz, inflateBr: inflateBr}
		content = io.NewSectionReader(body, 0, representation.size)
	}
	if closeLazy != nil {
		defer closeLazy()
	}

	w.Header().Set("Content-Type", meta.contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(representation.size, 10))
	w.Header().Set("ETag", representation.etag)
	switch {
	case strings.HasPrefix(name, "assets/"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case strings.HasPrefix(name, "fonts/") || name == "og-image.png":
		w.Header().Set("Cache-Control", "public, max-age=86400")
	default:
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, name, time.Time{}, content)
	return true
}
