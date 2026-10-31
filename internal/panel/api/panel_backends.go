package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/panel/routing"
)

// PanelBackends is the list of panel HTTP origins ingress nodes send panel traffic to
// (*routing.Refresher): the running panel and standbys added before a planned move.
type PanelBackends interface {
	PanelBackends(ctx context.Context) ([]string, error)
	SetPanelBackends(ctx context.Context, origins []string) ([]string, error)
}

type panelBackendsView struct {
	Origins []string `json:"backends"`
}

func (s *server) getPanelBackends(w http.ResponseWriter, r *http.Request) {
	if s.d.PanelBackends == nil {
		s.writeError(w, r, unavailable("panel backends"))
		return
	}
	origins, err := s.d.PanelBackends.PanelBackends(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, panelBackendsView{Origins: origins})
}

// putPanelBackends stores the list. A push failure after the store still returns the stored
// list with an error, so the change is audited before the error is reported.
func (s *server) putPanelBackends(w http.ResponseWriter, r *http.Request) {
	if s.d.PanelBackends == nil {
		s.writeError(w, r, unavailable("panel backends"))
		return
	}
	var req struct {
		Origins []string `json:"backends"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if _, err := routing.ValidPanelBackends(req.Origins); err != nil {
		s.writeError(w, r, invalid("backends", "each origin must be an http(s) origin such as http://100.64.0.9:7000 (at most 8)"))
		return
	}
	origins, err := s.d.PanelBackends.SetPanelBackends(r.Context(), req.Origins)
	if origins != nil {
		s.auditPlatform(r, "node.panel_backends", map[string]any{"backends": origins})
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, panelBackendsView{Origins: origins})
}
