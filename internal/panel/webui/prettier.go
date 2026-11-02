package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Only this small integrity manifest is embedded, never the formatter or its parsers.
//
//go:embed prettier.json
var prettierManifest []byte

type formatterFile struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type formatterEntry struct {
	file    formatterFile
	mu      sync.Mutex
	data    []byte
	loading chan struct{}
	retryAt time.Time
}

type formatterAssets struct {
	prefix string
	origin string
	client *http.Client
	files  map[string]*formatterEntry
	slots  chan struct{}
}

func newFormatterAssets() *formatterAssets {
	var manifest struct {
		Version string                   `json:"version"`
		Files   map[string]formatterFile `json:"files"`
	}
	if err := json.Unmarshal(prettierManifest, &manifest); err != nil {
		panic(err)
	}
	files := make(map[string]*formatterEntry, len(manifest.Files))
	for name, file := range manifest.Files {
		files[name] = &formatterEntry{file: file}
	}
	return &formatterAssets{
		prefix: "/assets/vendor/prettier-" + manifest.Version + "/",
		origin: "https://cdn.jsdelivr.net/npm/prettier@" + manifest.Version + "/",
		client: &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		files: files,
		slots: make(chan struct{}, 2),
	}
}

// A finite allowlist bounds memory, and concurrent callers share each verified download.
// Failed fetches have a cooldown so an unavailable CDN cannot cause a request storm.
func (a *formatterAssets) load(ctx context.Context, name string, entry *formatterEntry) ([]byte, error) {
	entry.mu.Lock()
	if entry.data != nil {
		data := entry.data
		entry.mu.Unlock()
		return data, nil
	}
	if time.Now().Before(entry.retryAt) {
		entry.mu.Unlock()
		return nil, fmt.Errorf("formatter resource unavailable")
	}
	if entry.loading == nil {
		entry.loading = make(chan struct{})
		go a.download(name, entry)
	}
	loading := entry.loading
	entry.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-loading:
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if entry.data == nil {
			return nil, fmt.Errorf("formatter resource unavailable")
		}
		return entry.data, nil
	}
}

func (a *formatterAssets) download(name string, entry *formatterEntry) {
	// A caller closing their editor must not cancel a download another editor awaits.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var data []byte
	defer func() {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		entry.data = data
		if data == nil {
			entry.retryAt = time.Now().Add(30 * time.Second)
		}
		close(entry.loading)
		entry.loading = nil
	}()
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	case <-ctx.Done():
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.origin+name, nil)
	if err != nil {
		return
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, entry.file.Size+1))
	if err != nil || int64(len(body)) != entry.file.Size {
		return
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != entry.file.SHA256 {
		return
	}
	data = body
}

func (h *handler) serveFormatter(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/assets/vendor/prettier-") {
		return false
	}
	a := h.formatter
	name, matches := strings.CutPrefix(r.URL.Path, a.prefix)
	entry, known := a.files[name]
	if !matches || !known || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return true
	}
	h.setSecurityHeaders(w, r, "")
	data, err := a.load(r.Context(), name, entry)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "30")
		http.Error(w, "formatter resource unavailable", http.StatusServiceUnavailable)
		return true
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", `"`+entry.file.SHA256+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	return true
}
