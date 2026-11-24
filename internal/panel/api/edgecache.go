package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/edgecache"
	"github.com/go-chi/chi/v5"
)

// EdgeCacheManager is the edge response cache (docs/EDGE-CACHE.md; *edgecache.Manager).
type EdgeCacheManager interface {
	View(context.Context) (*edgecache.View, error)
	Put(context.Context, core.EdgeCachePlatform) error
	Service(ctx context.Context, orgID, serviceID string) (*edgecache.ServiceView, error)
	PutService(ctx context.Context, orgID, serviceID string, v core.ServiceEdgeCache) error
	Purge(ctx context.Context, orgID, serviceID, prefix string) (int, error)
	// PurgeHosts purges storage hosts (a public bucket's domains) the caller resolved itself.
	PurgeHosts(ctx context.Context, hosts []string, prefix string) (int, error)
}

// NodeEdgeCache reports a node's cache status from its last heartbeat (agentsrv.Registry).
type NodeEdgeCache interface {
	EdgeCacheStatus(nodeID string) (agentsrv.EdgeCacheStatus, bool)
}

// edgeCacheAvailable: the service (when the route names one) is loaded through the org
// store first, so another org's id is "not found" even without a manager; then the manager.
func (s *server) edgeCacheAvailable(w http.ResponseWriter, r *http.Request) bool {
	if id := chi.URLParam(r, "service"); id != "" {
		if _, err := s.org(r).Service(r.Context(), id); err != nil {
			s.writeError(w, r, err)
			return false
		}
	}
	if s.d.EdgeCache == nil {
		s.writeError(w, r, unavailable("edge cache"))
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	return true
}

func (s *server) getPlatformEdgeCache(w http.ResponseWriter, r *http.Request) {
	if !s.edgeCacheAvailable(w, r) {
		return
	}
	v, err := s.d.EdgeCache.View(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putPlatformEdgeCache(w http.ResponseWriter, r *http.Request) {
	if !s.edgeCacheAvailable(w, r) {
		return
	}
	v := core.DefaultEdgeCachePlatform()
	if err := decode(w, r, &v, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := v.Validate(); err != nil {
		s.writeError(w, r, invalid("settings", err.Error()))
		return
	}
	if err := s.d.EdgeCache.Put(r.Context(), v); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.edge_cache.update", map[string]any{"enabled": v.Enabled, "memory_mb": v.MemoryMB, "disk_mb": v.DiskMB, "max_object_mb": v.MaxObjectMB})
	s.getPlatformEdgeCache(w, r)
}

func (s *server) getServiceCache(w http.ResponseWriter, r *http.Request) {
	if !s.edgeCacheAvailable(w, r) {
		return
	}
	v, err := s.d.EdgeCache.Service(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putServiceCache(w http.ResponseWriter, r *http.Request) {
	if !s.edgeCacheAvailable(w, r) {
		return
	}
	var v core.ServiceEdgeCache
	if err := decode(w, r, &v, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "service")
	if err := s.d.EdgeCache.PutService(r.Context(), s.org(r).OrgID(), id, v); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "service.cache.update", "service:"+id, map[string]any{"off": v.Off})
	s.getServiceCache(w, r)
}

func (s *server) purgeServiceCache(w http.ResponseWriter, r *http.Request) {
	if !s.edgeCacheAvailable(w, r) {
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
	id := chi.URLParam(r, "service")
	n, err := s.d.EdgeCache.Purge(r.Context(), s.org(r).OrgID(), id, body.Prefix)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "service.cache.purge", "service:"+id, map[string]any{"prefix": body.Prefix, "hosts": n})
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "hosts": n})
}
