package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/go-chi/chi/v5"
)

type wafHealthReporter interface {
	Health(ctx context.Context, orgID string, services []string) ([]waf.ServiceHealth, []string, error)
}

// getWAFHealth tells what the project's inspections took in the last hour and why some had none.
func (s *server) getWAFHealth(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	rep, ok := s.d.WAF.(wafHealthReporter)
	if !ok {
		s.writeError(w, r, unavailable("WAF timings"))
		return
	}
	os, project := s.org(r), chi.URLParam(r, "project")
	if _, err := os.Project(r.Context(), project); err != nil {
		s.writeError(w, r, err)
		return
	}
	svcs, err := os.Services(r.Context(), project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ids := make([]string, 0, len(svcs))
	for _, v := range svcs {
		ids = append(ids, v.ID)
	}
	rows, silent, err := rep.Health(r.Context(), os.OrgID(), ids)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if silent == nil {
		silent = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows, "window_minutes": core.WAFHealthSlots * core.WAFHealthSlotMinutes, "outcomes": core.WAFOutcomes(), "nodes_without_timings": silent})
}
