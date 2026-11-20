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
)

func inflate(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func readIdentity(fsys fs.FS, name string) ([]byte, error) {
	data, err := fs.ReadFile(fsys, name)
	if err == nil {
		return data, nil
	}
	data, err = fs.ReadFile(fsys, name+".gz")
	if err != nil {
		return nil, err
	}
	return inflate(data)
}

// Prefer gzip when permitted, unless the caller explicitly prefers identity. An absent header
// uses identity, and an explicit gzip;q=0 takes precedence over a wildcard.
func contentEncoding(header string, compressed bool) (string, bool) {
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
	gz, explicitGzip := qualities["gzip"]
	if !explicitGzip {
		gz = qualities["*"]
	}
	if compressed && gz > 0 && (!explicitIdentity || gz >= identity) {
		return "gzip", true
	}
	return "", identity > 0
}

type assetRepresentation struct {
	size int64
	etag string
}

type assetMetadata struct {
	once        sync.Once
	compressed  bool
	identity    assetRepresentation
	gzip        assetRepresentation
	contentType string
	snapshot    []byte // Only mutable filesystems retain bytes, for this response alone.
	err         error
}

// Packed assets are immutable for this handler's lifetime. Retain only metadata; the large
// identity body is streamed for its first hash and is never kept in the handler cache.
func (h *handler) assetMetadata(name string) (*assetMetadata, bool) {
	if cached, ok := h.assets.Load(name); ok {
		return cached.(*assetMetadata), true
	}
	info, err := fs.Stat(h.fsys, name+".gz")
	compressed := err == nil && !info.IsDir()
	if !compressed {
		if info, err = fs.Stat(h.fsys, name); err != nil || info.IsDir() {
			return nil, false
		}
	}
	meta := &assetMetadata{compressed: compressed}
	if !h.immutableAssets {
		return meta, true
	}
	cached, _ := h.assets.LoadOrStore(name, meta)
	return cached.(*assetMetadata), true
}

func (h *handler) prepareAsset(name string, meta *assetMetadata) {
	meta.once.Do(func() {
		stored := name
		if meta.compressed {
			stored += ".gz"
		}
		data, err := fs.ReadFile(h.fsys, stored)
		if err != nil {
			meta.err = err
			return
		}
		if !h.immutableAssets {
			meta.snapshot = data
		}
		var reader io.Reader = bytes.NewReader(data)
		if meta.compressed {
			meta.gzip = assetRepresentation{int64(len(data)), fmt.Sprintf(`"%x"`, sha256.Sum256(data))}
			gz, err := gzip.NewReader(reader)
			if err != nil {
				meta.err = err
				return
			}
			defer gz.Close()
			reader = gz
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
	fsys    fs.FS
	name    string
	inflate bool
	once    sync.Once
	data    []byte
	err     error
}

func (b *assetBody) ReadAt(p []byte, offset int64) (int, error) {
	b.once.Do(func() {
		b.data, b.err = fs.ReadFile(b.fsys, b.name)
		if b.err == nil && b.inflate {
			b.data, b.err = inflate(b.data)
		}
	})
	if b.err != nil {
		return 0, b.err
	}
	return bytes.NewReader(b.data).ReadAt(p, offset)
}

func (h *handler) serveAsset(w http.ResponseWriter, r *http.Request, name string) bool {
	meta, exists := h.assetMetadata(name)
	if !exists {
		return false
	}
	h.setSecurityHeaders(w, r, "")
	w.Header().Add("Vary", "Accept-Encoding")
	encoding, acceptable := contentEncoding(strings.Join(r.Header.Values("Accept-Encoding"), ","), meta.compressed)
	if !acceptable {
		http.Error(w, "no acceptable content encoding", http.StatusNotAcceptable)
		return true
	}
	h.prepareAsset(name, meta)
	if meta.err != nil {
		http.Error(w, "invalid web asset", http.StatusInternalServerError)
		return true
	}
	stored := name
	if meta.compressed {
		stored += ".gz"
	}
	body := &assetBody{fsys: h.fsys, name: stored, inflate: meta.compressed && encoding == ""}
	var content io.ReadSeeker
	if !h.immutableAssets {
		// Metadata and body must describe the same snapshot even if a rebuild replaces the file.
		data := meta.snapshot
		if body.inflate {
			var err error
			data, err = inflate(data)
			if err != nil {
				http.Error(w, "invalid web asset", http.StatusInternalServerError)
				return true
			}
		}
		content = bytes.NewReader(data)
	}
	representation := meta.identity
	if encoding != "" {
		w.Header().Set("Content-Encoding", encoding)
		representation = meta.gzip
	}
	w.Header().Set("Content-Type", meta.contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(representation.size, 10))
	w.Header().Set("ETag", representation.etag)
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if content == nil {
		// Immutable HEAD/304 responses only seek metadata; GET bodies load on the first read.
		content = io.NewSectionReader(body, 0, representation.size)
	}
	http.ServeContent(w, r, name, time.Time{}, content)
	return true
}
