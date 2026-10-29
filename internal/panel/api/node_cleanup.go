package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/go-chi/chi/v5"
)

type NodeCleanup interface {
	Get(context.Context) (*nodecleanup.View, error)
	Put(context.Context, nodecleanup.Settings) error
	RunNow() error
	DeleteVolume(context.Context, string, string, string) error
}

func (s *server) cleanupAvailable(w http.ResponseWriter, r *http.Request) bool {
	if s.d.NodeCleanup == nil {
		s.writeError(w, r, unavailable("node cleanup"))
		return false
	}
	return true
}
func (s *server) getNodeCleanup(w http.ResponseWriter, r *http.Request) {
	if !s.cleanupAvailable(w, r) {
		return
	}
	v, err := s.d.NodeCleanup.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
func (s *server) putNodeCleanup(w http.ResponseWriter, r *http.Request) {
	if !s.cleanupAvailable(w, r) {
		return
	}
	req := nodecleanup.Defaults() // fields an older client does not send keep their defaults
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.NodeCleanup.Put(r.Context(), req); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.node_cleanup.settings", map[string]any{"settings": req})
	s.getNodeCleanup(w, r)
}
func (s *server) runNodeCleanup(w http.ResponseWriter, r *http.Request) {
	if !s.cleanupAvailable(w, r) {
		return
	}
	if err := s.d.NodeCleanup.RunNow(); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.node_cleanup.run", nil)
	writeJSON(w, http.StatusAccepted, map[string]bool{"running": true})
}
func (s *server) deleteNodeCleanupVolume(w http.ResponseWriter, r *http.Request) {
	if !s.cleanupAvailable(w, r) {
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	node, name := chi.URLParam(r, "node"), chi.URLParam(r, "name")
	if err := s.d.NodeCleanup.DeleteVolume(r.Context(), node, name, req.Confirm); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.node_cleanup.volume_delete", map[string]any{"node_id": node, "name": name})
	w.WriteHeader(http.StatusNoContent)
}
