package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// PanelMover moves the panel to another node (panelmove.Manager).
type PanelMover interface {
	Start(ctx context.Context, nodeID, by string) (*panelmove.State, string, error)
	Status(ctx context.Context) (*panelmove.Status, error)
	Switch(ctx context.Context, force bool) (*panelmove.State, error)
	Cancel(ctx context.Context) error
	Complete(ctx context.Context) error
}

// panelMoveStarted is the answer to starting a move. The move's token is not in it: the
// target's agent got it over its stream, and nobody needs to copy it anywhere.
type panelMoveStarted struct {
	Move *panelmove.State `json:"move"`
}

// moveError keeps the manager's reason: the caller is a platform admin and it names nodes.
func moveError(err error) error {
	switch {
	case errors.Is(err, core.ErrConflict):
		return conflict(strings.TrimSuffix(err.Error(), ": "+core.ErrConflict.Error()))
	case errors.Is(err, core.ErrNotFound):
		return notFound("node or panel move")
	}
	return err
}

func (s *server) panelMover(w http.ResponseWriter, r *http.Request) PanelMover {
	if s.d.PanelMove == nil {
		s.writeError(w, r, unavailable("panel move"))
		return nil
	}
	return s.d.PanelMove
}

func (s *server) getPanelMove(w http.ResponseWriter, r *http.Request) {
	m := s.panelMover(w, r)
	if m == nil {
		return
	}
	st, err := m.Status(r.Context())
	if err != nil {
		s.writeError(w, r, moveError(err))
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) startPanelMove(w http.ResponseWriter, r *http.Request) {
	m := s.panelMover(w, r)
	if m == nil {
		return
	}
	var req struct {
		NodeID string `json:"node_id"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.NodeID == "" {
		s.writeError(w, r, invalid("node_id", "choose the node the panel moves to"))
		return
	}
	st, _, err := m.Start(r.Context(), req.NodeID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, moveError(err))
		return
	}
	s.auditPlatform(r, "panel.move.start", map[string]any{"move": st.ID, "target_node": st.TargetNodeID})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, panelMoveStarted{Move: st})
}

// switchPanelMove retires this panel in favour of the standby. The request repeats the target
// node's name; force skips the readiness checks.
func (s *server) switchPanelMove(w http.ResponseWriter, r *http.Request) {
	m := s.panelMover(w, r)
	if m == nil {
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
		Force   bool   `json:"force"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	cur, err := m.Status(r.Context())
	if err != nil {
		s.writeError(w, r, moveError(err))
		return
	}
	if cur.Move == nil {
		s.writeError(w, r, notFound("panel move"))
		return
	}
	if req.Confirm == "" || req.Confirm != cur.Move.TargetNodeName {
		s.writeError(w, r, invalid("confirm", "enter the exact name of the node the panel moves to: this panel stops and never serves again"))
		return
	}
	// Audited before the switch: afterwards this panel no longer writes.
	s.auditPlatform(r, "panel.move.switch", map[string]any{"move": cur.Move.ID, "target_node": cur.Move.TargetNodeID, "force": req.Force})
	st, err := m.Switch(r.Context(), req.Force)
	if err != nil {
		s.writeError(w, r, moveError(err))
		return
	}
	writeJSON(w, http.StatusAccepted, st)
}

func (s *server) cancelPanelMove(w http.ResponseWriter, r *http.Request) {
	m := s.panelMover(w, r)
	if m == nil {
		return
	}
	if err := m.Cancel(r.Context()); err != nil {
		s.writeError(w, r, moveError(err))
		return
	}
	s.auditPlatform(r, "panel.move.cancel", nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) completePanelMove(w http.ResponseWriter, r *http.Request) {
	m := s.panelMover(w, r)
	if m == nil {
		return
	}
	if err := m.Complete(r.Context()); err != nil {
		s.writeError(w, r, moveError(err))
		return
	}
	s.auditPlatform(r, "panel.move.complete", nil)
	w.WriteHeader(http.StatusNoContent)
}
