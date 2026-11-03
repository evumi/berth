package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/panel/ingress"
	"github.com/go-chi/chi/v5"
)

type IngressUpgrade interface {
	Start(context.Context, string) error
	View(context.Context, string) (*ingress.View, error)
	CheckDNS(context.Context, string, ingress.Resolver) (*ingress.View, error)
	Recheck(context.Context, string) (*ingress.View, error)
}

func (s *server) nodeIngress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.IngressUpgrade == nil {
		s.writeError(w, r, unavailable("ingress upgrade"))
		return
	}
	v, err := s.d.IngressUpgrade.View(r.Context(), chi.URLParam(r, "node"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
func (s *server) upgradeIngress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.IngressUpgrade == nil {
		s.writeError(w, r, unavailable("ingress upgrade"))
		return
	}
	id := chi.URLParam(r, "node")
	if err := s.d.IngressUpgrade.Start(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.node.ingress_upgrade", map[string]any{"node_id": id})
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "preparing"})
}
func (s *server) checkIngressDNS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.IngressUpgrade == nil {
		s.writeError(w, r, unavailable("ingress upgrade"))
		return
	}
	v, err := s.d.IngressUpgrade.CheckDNS(r.Context(), chi.URLParam(r, "node"), s.resolver())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// recheckIngress re-verifies every hostname's backends from the node (POST
// /nodes/{node}/ingress/recheck) and returns the updated view. 409 while the node is not a ready
// ingress or a check is already running.
func (s *server) recheckIngress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.IngressUpgrade == nil {
		s.writeError(w, r, unavailable("ingress upgrade"))
		return
	}
	v, err := s.d.IngressUpgrade.Recheck(r.Context(), chi.URLParam(r, "node"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
