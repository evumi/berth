package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

type EdgeLogSource interface {
	NodeEdgeLogHistory(context.Context, string, store.EdgeLogFilter) (core.EdgeLogPage, error)
}

func (s *server) nodeEdgeLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	n, err := s.d.Store.System().Node(ctx, chi.URLParam(r, "node"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !n.Ingress {
		s.writeError(w, r, invalid("node", "Edge logs require an ingress node"))
		return
	}
	if s.d.EdgeLogs == nil {
		s.writeError(w, r, unavailable("Edge logs"))
		return
	}
	before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if r.URL.Query().Get("before") == "" {
		before = 0
		err = nil
	}
	level := r.URL.Query().Get("level")
	if err != nil || before < 0 || !store.ValidEdgeLogLevel(level) {
		s.writeError(w, r, invalid("query", "invalid log cursor or level"))
		return
	}
	v, err := s.d.EdgeLogs.NodeEdgeLogHistory(ctx, n.ID, store.EdgeLogFilter{Before: before, Level: level, Limit: core.EdgeLogLimit})
	if err != nil {
		s.writeError(w, r, unavailable("Edge logs"))
		return
	}
	writeJSON(w, http.StatusOK, v)
}
