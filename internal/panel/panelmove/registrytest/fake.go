// Package registrytest is an in-memory image registry (the part of the Distribution API a
// panel move's copy uses) for tests of the copy and of the move-in.
package registrytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Registry is the fake. The zero value is not usable; call New.
type Registry struct {
	mu sync.Mutex
	// blobs by digest; manifests by repo then reference (tag or digest); kinds by digest.
	blobs     map[string][]byte
	manifests map[string]map[string]string
	bodies    map[string][]byte
	kinds     map[string]string
	uploads   int
	// User and Password, when set, are required as basic auth.
	User, Password string
	// FailBlobPuts makes that many blob uploads fail after reading half the body.
	FailBlobPuts int
	// Requests counts requests by "METHOD kind" (kind: catalog, tags, manifest, blob, upload).
	Requests map[string]int
	// BlobBytes is how many bytes of blobs were uploaded.
	BlobBytes int64
}

func New() *Registry {
	return &Registry{blobs: map[string][]byte{}, manifests: map[string]map[string]string{}, bodies: map[string][]byte{}, kinds: map[string]string{}, Requests: map[string]int{}}
}

// Digest is the sha256 digest of b as registries write it.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// AddBlob stores a blob and returns its digest.
func (r *Registry) AddBlob(b []byte) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := Digest(b)
	r.blobs[d] = b
	return d
}

// AddImage stores an image of the given layers under repo:tag and returns its manifest digest.
func (r *Registry) AddImage(repo, tag string, config []byte, layers ...[]byte) string {
	type desc struct {
		MediaType string `json:"mediaType"`
		Size      int    `json:"size"`
		Digest    string `json:"digest"`
	}
	m := struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Config        desc   `json:"config"`
		Layers        []desc `json:"layers"`
	}{SchemaVersion: 2, MediaType: "application/vnd.oci.image.manifest.v1+json",
		Config: desc{"application/vnd.oci.image.config.v1+json", len(config), r.AddBlob(config)}}
	for _, l := range layers {
		m.Layers = append(m.Layers, desc{"application/vnd.oci.image.layer.v1.tar+gzip", len(l), r.AddBlob(l)})
	}
	body, _ := json.Marshal(m)
	return r.AddManifest(repo, tag, m.MediaType, body)
}

// AddIndex stores an image index naming the child manifests (already in repo) under repo:tag.
func (r *Registry) AddIndex(repo, tag string, children ...string) string {
	type desc struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	}
	m := struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Manifests     []desc `json:"manifests"`
	}{SchemaVersion: 2, MediaType: "application/vnd.oci.image.index.v1+json"}
	for _, c := range children {
		m.Manifests = append(m.Manifests, desc{"application/vnd.oci.image.manifest.v1+json", c})
	}
	body, _ := json.Marshal(m)
	return r.AddManifest(repo, tag, m.MediaType, body)
}

// AddManifest stores a manifest under a reference ("" for digest only) and its digest.
func (r *Registry) AddManifest(repo, ref, kind string, body []byte) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := Digest(body)
	if r.manifests[repo] == nil {
		r.manifests[repo] = map[string]string{}
	}
	r.manifests[repo][d] = d
	if ref != "" {
		r.manifests[repo][ref] = d
	}
	r.bodies[d], r.kinds[d] = body, kind
	return d
}

// Manifest is the digest a reference of repo names ("" if none).
func (r *Registry) Manifest(repo, ref string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.manifests[repo][ref]
}

// HasBlob reports whether the registry holds the blob.
func (r *Registry) HasBlob(digest string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.blobs[digest]
	return ok
}

// Count is how many requests of a kind were served ("PUT upload", "GET blob", ...).
func (r *Registry) Count(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Requests[key]
}

func (r *Registry) count(key string) {
	r.mu.Lock()
	r.Requests[key]++
	r.mu.Unlock()
}

func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.User != "" {
		if u, p, ok := req.BasicAuth(); !ok || u != r.User || p != r.Password {
			w.Header().Set("Www-Authenticate", `Basic realm="berth"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	path := req.URL.Path
	switch {
	case path == "/v2/":
		w.WriteHeader(http.StatusOK)
	case path == "/v2/_catalog":
		r.count(req.Method + " catalog")
		r.mu.Lock()
		var repos []string
		for repo := range r.manifests {
			repos = append(repos, repo)
		}
		r.mu.Unlock()
		r.page(w, req, "repositories", repos)
	case strings.HasSuffix(path, "/tags/list"):
		r.count(req.Method + " tags")
		repo := strings.TrimSuffix(strings.TrimPrefix(path, "/v2/"), "/tags/list")
		r.mu.Lock()
		var tags []string
		for ref := range r.manifests[repo] {
			if !strings.HasPrefix(ref, "sha256:") {
				tags = append(tags, ref)
			}
		}
		r.mu.Unlock()
		r.page(w, req, "tags", tags)
	case strings.Contains(path, "/manifests/"):
		r.count(req.Method + " manifest")
		repo, ref, _ := strings.Cut(strings.TrimPrefix(path, "/v2/"), "/manifests/")
		r.manifest(w, req, repo, ref)
	case strings.Contains(path, "/blobs/uploads/"):
		r.count(req.Method + " upload")
		repo, id, _ := strings.Cut(strings.TrimPrefix(path, "/v2/"), "/blobs/uploads/")
		r.upload(w, req, repo, id)
	case strings.Contains(path, "/blobs/"):
		r.count(req.Method + " blob")
		_, digest, _ := strings.Cut(path, "/blobs/")
		r.mu.Lock()
		b, ok := r.blobs[digest]
		r.mu.Unlock()
		if !ok || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("Docker-Content-Digest", digest)
		if req.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	default:
		http.NotFound(w, req)
	}
}

// page answers a listing two entries at a time, as a registry pages a long one.
func (r *Registry) page(w http.ResponseWriter, req *http.Request, field string, all []string) {
	sort.Strings(all)
	if last := req.URL.Query().Get("last"); last != "" {
		i := sort.SearchStrings(all, last)
		if i < len(all) && all[i] == last {
			i++
		}
		all = all[i:]
	}
	if len(all) > 2 {
		all = all[:2]
		w.Header().Set("Link", fmt.Sprintf(`<%s?n=2&last=%s>; rel="next"`, req.URL.Path, all[1]))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{field: all})
}

func (r *Registry) manifest(w http.ResponseWriter, req *http.Request, repo, ref string) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		r.mu.Lock()
		d := r.manifests[repo][ref]
		body, kind := r.bodies[d], r.kinds[d]
		r.mu.Unlock()
		if d == "" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Docker-Content-Digest", d)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if req.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	case http.MethodPut:
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		// As a registry does: a manifest naming something it does not hold is refused.
		var m struct {
			Manifests []struct{ Digest string } `json:"manifests"`
			Config    struct{ Digest string }   `json:"config"`
			Layers    []struct{ Digest string } `json:"layers"`
		}
		_ = json.Unmarshal(body, &m)
		r.mu.Lock()
		missing := ""
		for _, c := range m.Manifests {
			if r.manifests[repo][c.Digest] == "" {
				missing = c.Digest
			}
		}
		for _, l := range append(m.Layers, m.Config) {
			if _, ok := r.blobs[l.Digest]; l.Digest != "" && !ok {
				missing = l.Digest
			}
		}
		r.mu.Unlock()
		if missing != "" {
			http.Error(w, "MANIFEST_BLOB_UNKNOWN "+missing, http.StatusBadRequest)
			return
		}
		d := r.AddManifest(repo, ref, req.Header.Get("Content-Type"), body)
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusCreated)
	default:
		http.NotFound(w, req)
	}
}

func (r *Registry) upload(w http.ResponseWriter, req *http.Request, repo, id string) {
	switch req.Method {
	case http.MethodPost:
		r.mu.Lock()
		r.uploads++
		n := r.uploads
		r.mu.Unlock()
		// Relative, as some registries answer: the client resolves it.
		w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%d?state=x", repo, n))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		r.mu.Lock()
		fail := r.FailBlobPuts > 0
		if fail {
			r.FailBlobPuts--
		}
		r.mu.Unlock()
		if fail {
			_, _ = io.CopyN(io.Discard, req.Body, req.ContentLength/2)
			http.Error(w, "storage failed", http.StatusInternalServerError)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil || int64(len(body)) != req.ContentLength {
			http.Error(w, "short body", http.StatusBadRequest)
			return
		}
		want := req.URL.Query().Get("digest")
		if id == "" || Digest(body) != want {
			http.Error(w, "DIGEST_INVALID", http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.blobs[want] = body
		r.BlobBytes += int64(len(body))
		r.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	default:
		http.NotFound(w, req)
	}
}
