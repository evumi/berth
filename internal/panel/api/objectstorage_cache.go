package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/go-chi/chi/v5"
)

// storageBucketCacheView is a bucket's CDN cache setting (docs/EDGE-CACHE.md "Storage hosts").
// Default is true while the bucket has never saved one.
type storageBucketCacheView struct {
	Settings core.StorageBucketCache `json:"settings"`
	Default  bool                    `json:"default"`
	Public   bool                    `json:"public"`
}

func (s *server) storageBucketCache(ctx context.Context, o, p, e, id string) (*storageBucketCacheView, error) {
	b, err := s.d.ObjectStorage.ResolveBucket(ctx, o, p, e, id)
	if err != nil {
		return nil, err
	}
	c, err := s.d.ObjectStorage.BucketCache(ctx, o, p, e, id)
	if err != nil {
		return nil, err
	}
	return &storageBucketCacheView{Settings: c, Default: b.Cache == nil, Public: b.Public}, nil
}

func (s *server) getStorageBucketCache(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	v, err := s.storageBucketCache(r.Context(), o, p, e, chi.URLParam(r, "bucket"))
	w.Header().Set("Cache-Control", "no-store")
	s.storageResult(w, r, http.StatusOK, v, err)
}

// putStorageBucketCache merges the given fields into the bucket's setting. The setting is part
// of the storage host's generation, so saving it drops what the ingress nodes cached.
func (s *server) putStorageBucketCache(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		Mode        *string `json:"mode"`
		TTLSeconds  *int    `json:"ttl_seconds"`
		SWRSeconds  *int    `json:"swr_seconds"`
		MaxObjectMB *int    `json:"max_object_mb"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "bucket")
	cur, err := s.d.ObjectStorage.BucketCache(r.Context(), o, p, e, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.Mode != nil {
		cur.Mode = *in.Mode
	}
	if in.TTLSeconds != nil {
		cur.TTLSeconds = *in.TTLSeconds
	}
	if in.SWRSeconds != nil {
		cur.SWRSeconds = *in.SWRSeconds
	}
	if in.MaxObjectMB != nil {
		cur.MaxObjectMB = *in.MaxObjectMB
	}
	if err := cur.Validate(); err != nil {
		s.writeError(w, r, invalid("cache", err.Error()))
		return
	}
	if _, err = s.d.ObjectStorage.SetBucketCache(r.Context(), o, p, e, id, cur); err != nil {
		s.storageResult(w, r, http.StatusOK, nil, err)
		return
	}
	s.storageAudit(r, "bucket.cache", map[string]any{"bucket": id, "mode": cur.Mode, "ttl_seconds": cur.TTLSeconds, "swr_seconds": cur.SWRSeconds, "max_object_mb": cur.MaxObjectMB})
	s.routesChanged(r.Context())
	v, err := s.storageBucketCache(r.Context(), o, p, e, id)
	s.storageResult(w, r, http.StatusOK, v, err)
}

// purgeStorageBucketCache drops what every ingress node cached for the bucket's download
// domains, optionally only under a path prefix (a path as the visitor requests it).
func (s *server) purgeStorageBucketCache(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var body struct {
		Prefix string `json:"prefix"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &body, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	id := chi.URLParam(r, "bucket")
	b, err := s.d.ObjectStorage.ResolveBucket(r.Context(), o, p, e, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.EdgeCache == nil {
		s.writeError(w, r, unavailable("edge cache"))
		return
	}
	// The hostnames come from this project's own storage domains, never from the request.
	ds, _, err := s.storageDomains(r, o, p, e)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var hosts []string
	for _, d := range ds {
		if d.StorageBucket == b.Name && !d.StorageEndpoint {
			hosts = append(hosts, strings.ToLower(d.Hostname))
		}
	}
	n, err := s.d.EdgeCache.PurgeHosts(r.Context(), hosts, body.Prefix)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.storageAudit(r, "bucket.cache.purge", map[string]any{"bucket": id, "prefix": body.Prefix, "hosts": n})
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "hosts": n})
}
