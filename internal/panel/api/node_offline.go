package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/go-chi/chi/v5"
)

// NodeOfflineManager takes a node out of service and back (deploy.Orchestrator).
type NodeOfflineManager interface {
	TakeNodeOffline(ctx context.Context, nodeID string) error
	BringNodeOnline(ctx context.Context, nodeID string) error
}

type nodeOfflineReporter interface {
	NodeOfflineReport(nodeID string) (deploy.OfflineReport, bool)
}

func (s *server) takeNodeOffline(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "node")
	n, err := s.d.Store.System().Node(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Confirm != n.Name || req.Confirm == "" {
		s.writeError(w, r, invalid("confirm", "enter the exact node name to take it offline"))
		return
	}
	if s.d.NodeOffline == nil {
		s.writeError(w, r, unavailable("node offline"))
		return
	}
	if err := s.d.NodeOffline.TakeNodeOffline(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditNode(r, "node.offline", id, nil)
	s.writeOfflineNode(w, r, id)
}

func (s *server) bringNodeOnline(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "node")
	if _, err := s.d.Store.System().Node(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.NodeOffline == nil {
		s.writeError(w, r, unavailable("node offline"))
		return
	}
	if err := s.d.NodeOffline.BringNodeOnline(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditNode(r, "node.online", id, nil)
	s.writeOfflineNode(w, r, id)
}

func (s *server) writeOfflineNode(w http.ResponseWriter, r *http.Request, id string) {
	n, err := s.d.Store.System().Node(r.Context(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if n.Warnings == nil {
		n.Warnings = []string{}
	}
	out := nodeWithMemory{Node: *n}
	s.addOfflineReport(&out)
	writeJSON(w, http.StatusOK, out)
}

func (s *server) addOfflineReport(n *nodeWithMemory) {
	if reporter, ok := s.d.NodeOffline.(nodeOfflineReporter); ok {
		if rep, ok := reporter.NodeOfflineReport(n.ID); ok {
			n.OfflineReport = &rep
		}
	}
}
