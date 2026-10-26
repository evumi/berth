package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

func (s *server) listNodes(w http.ResponseWriter, r *http.Request) {
	ns, err := s.d.Store.System().ListNodes(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for i := range ns {
		if ns[i].Warnings == nil {
			ns[i].Warnings = []string{} // documented as always an array
		}
	}
	writeJSON(w, http.StatusOK, items(ns))
}

func (s *server) createJoinToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ingress bool `json:"ingress"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Nodes == nil {
		s.writeError(w, r, unavailable("node enrollment"))
		return
	}
	tok, cmd, exp, err := s.d.Nodes.CreateJoinToken(r.Context(), req.Ingress, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "command": cmd, "expires_at": exp.UTC()})
}

func (s *server) deleteNode(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "node")
	if _, err := s.d.Store.System().Node(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Nodes == nil {
		s.writeError(w, r, unavailable("node management"))
		return
	}
	if err := s.d.Nodes.RemoveNode(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}
