package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/staticbundle"
)

type staticFileInfo struct {
	Path string `json:"path"`
	staticbundle.FileMeta
}

type staticSnapshot struct {
	DeploymentID string                      `json:"deployment_id"`
	SHA256       string                      `json:"sha256"`
	SizeBytes    int64                       `json:"size_bytes"`
	FileCount    int                         `json:"file_count"`
	RawBytes     int64                       `json:"raw_bytes"`
	Backend      core.StaticStorageBackend   `json:"backend"`
	Files        []staticFileInfo            `json:"files"`
	Redirects    []staticbundle.RedirectRule `json:"redirects"`
	Headers      []staticbundle.HeaderRule   `json:"headers"`
}

type verifiedLocalBundle struct {
	path    string
	sha256  string
	size    int64
	modNano int64
}

// Keep immutable metadata only, with most recently used entries at the end.
// Always reauthorize against the retained bundle before consulting the cache.
type staticManifestCache struct {
	mu       sync.Mutex
	entries  []*staticSnapshot
	verified []verifiedLocalBundle
}

func (c *staticManifestCache) isVerifiedLocal(v verifiedLocalBundle) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.verified {
		if e == v {
			copy(c.verified[i:], c.verified[i+1:])
			c.verified[len(c.verified)-1] = e
			return true
		}
	}
	return false
}

func (c *staticManifestCache) markVerifiedLocal(v verifiedLocalBundle) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.verified {
		if e == v {
			copy(c.verified[i:], c.verified[i+1:])
			c.verified[len(c.verified)-1] = e
			return
		}
	}
	if len(c.verified) >= 64 {
		c.verified = slices.Delete(c.verified, 0, 1)
	}
	c.verified = append(c.verified, v)
}

func (c *staticManifestCache) get(id, sha string) *staticSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.entries {
		if e.DeploymentID == id && e.SHA256 == sha {
			copy(c.entries[i:], c.entries[i+1:])
			c.entries[len(c.entries)-1] = e
			return e
		}
	}
	return nil
}

func (c *staticManifestCache) put(e *staticSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 16 {
		c.entries = slices.Delete(c.entries, 0, 1)
	}
	c.entries = append(c.entries, e)
}

func (s *server) retainedStatic(w http.ResponseWriter, r *http.Request) (*core.StaticBundle, error) {
	scoped := s.org(r)
	d, err := scoped.Deployment(r.Context(), chi.URLParam(r, "deployment"))
	if err != nil {
		return nil, err
	}
	b, err := s.snapshotFor(r, d)
	if err != nil {
		return nil, err
	}
	if ok, wait := s.staticReads.allowAll(s.now(), "org:"+b.OrgID, "user:"+s.user(r).ID); !ok {
		return nil, rateLimited(w, wait, "too many static file requests")
	}
	return b, nil
}

// Remote stores yield a stream. Verify the immutable object before interpreting
// any offsets or serving bytes, and never use a requested path on the filesystem.
func (s *server) inspectStatic(ctx context.Context, w http.ResponseWriter, b *core.StaticBundle, inspect func(string) error) error {
	select {
	case s.staticReadSlots <- struct{}{}:
		defer func() { <-s.staticReadSlots }()
	default:
		return rateLimited(w, time.Second, "too many concurrent static bundle reads")
	}
	src, err := s.d.StaticStore.Open(ctx, b)
	if err != nil {
		return err
	}
	defer src.Close()
	// Local bundles live as immutable packfiles on disk: inspect directly via ReaderAt without
	// copying hundreds of MiB to a temp file, and cache the verified digest keyed by file identity.
	if lf, ok := src.(*os.File); ok && (b.Backend == core.StaticStorageLocal || b.Backend == "") {
		st, err := lf.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() > staticbundle.MaxBundleBytes || st.Size() != b.SizeBytes {
			return unavailable("verified static bundle")
		}
		vk := verifiedLocalBundle{
			path:    lf.Name(),
			sha256:  b.SHA256,
			size:    st.Size(),
			modNano: st.ModTime().UnixNano(),
		}
		if !s.staticManifests.isVerifiedLocal(vk) {
			h := sha256.New()
			n, err := io.Copy(h, io.LimitReader(lf, staticbundle.MaxBundleBytes+1))
			if err != nil {
				return err
			}
			if n > staticbundle.MaxBundleBytes || n != b.SizeBytes || hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
				return unavailable("verified static bundle")
			}
			s.staticManifests.markVerifiedLocal(vk)
		}
		return inspect(lf.Name())
	}
	f, err := os.CreateTemp("", "berth-read-*.site")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, staticbundle.MaxBundleBytes+1))
	if err != nil {
		return err
	}
	if n > staticbundle.MaxBundleBytes || n != b.SizeBytes || hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
		return unavailable("verified static bundle")
	}
	return inspect(f.Name())
}

func (s *server) staticManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	b, err := s.retainedStatic(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "deployment")
	snap, err := s.manifestFor(w, r, b, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "deployment.static_manifest", "deployment:"+id, map[string]any{"service_id": b.ServiceID})
	writeJSON(w, http.StatusOK, snap)
}

func (s *server) staticFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	b, err := s.retainedStatic(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	raw := chi.URLParam(r, "*")
	// chi matches RawPath when present. Decode exactly once, including literal %.
	if r.URL.RawPath != "" {
		raw, err = url.PathUnescape(raw)
	}
	clean, pathErr := staticbundle.CleanPath(raw)
	if err != nil || pathErr != nil || clean != raw {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	err = s.inspectStatic(r.Context(), w, b, func(name string) error {
		pack, err := staticbundle.Open(name)
		if err != nil {
			return err
		}
		defer pack.Close()
		entry, ok := pack.Lookup(clean)
		if !ok {
			return core.ErrNotFound
		}
		if entry.Meta.Size > 4<<20 {
			return &http.MaxBytesError{Limit: 4 << 20}
		}
		s.audit(r, s.org(r), "deployment.static_file_read", "deployment:"+chi.URLParam(r, "deployment"), map[string]any{"service_id": b.ServiceID, "size_bytes": entry.Meta.Size})
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(clean)}))
		w.Header().Set("Content-Length", fmt.Sprint(entry.Meta.Size))
		_, _ = io.Copy(w, entry.RawReader())
		return nil
	})
	if err != nil {
		s.writeError(w, r, err)
	}
}

func (s *server) manifestFor(w http.ResponseWriter, r *http.Request, b *core.StaticBundle, id string) (*staticSnapshot, error) {
	snap := s.staticManifests.get(id, b.SHA256)
	if snap == nil {
		err := s.inspectStatic(r.Context(), w, b, func(name string) error {
			m, err := staticbundle.ReadManifest(name)
			if err != nil {
				return err
			}
			snap = &staticSnapshot{DeploymentID: id, SHA256: b.SHA256, SizeBytes: b.SizeBytes, FileCount: m.FileCount, RawBytes: m.RawBytes, Backend: b.Backend, Redirects: append([]staticbundle.RedirectRule{}, m.Redirects...), Headers: append([]staticbundle.HeaderRule{}, m.Headers...), Files: make([]staticFileInfo, 0, len(m.Files))}
			for p, f := range m.Files {
				snap.Files = append(snap.Files, staticFileInfo{Path: p, FileMeta: f})
			}
			slices.SortFunc(snap.Files, func(a, b staticFileInfo) int { return strings.Compare(a.Path, b.Path) })
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.staticManifests.put(snap)
	}
	return snap, nil
}
