package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
)

type fakeMover struct {
	state  *panelmove.State
	forced []bool
	err    error
}

func (f *fakeMover) Start(_ context.Context, nodeID, by string) (*panelmove.State, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	f.state = &panelmove.State{ID: "pmv_1", TargetNodeID: nodeID, TargetNodeName: "hk-1", Phase: panelmove.PhasePrepared, CreatedBy: by}
	return f.state, "the-move-token", nil
}
func (f *fakeMover) Status(context.Context) (*panelmove.Status, error) {
	return &panelmove.Status{Move: f.state, Role: "source", Nodes: []panelmove.NodeStatus{}, Blockers: []string{}}, nil
}
func (f *fakeMover) Switch(_ context.Context, force bool) (*panelmove.State, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.forced = append(f.forced, force)
	f.state.Phase = panelmove.PhaseSwitching
	return f.state, nil
}
func (f *fakeMover) Cancel(context.Context) error   { f.state = nil; return f.err }
func (f *fakeMover) Complete(context.Context) error { f.state = nil; return f.err }

func TestPanelMoveAPI(t *testing.T) {
	mv := &fakeMover{}
	h := newHarness(t, func(d *Deps) { d.PanelMove = mv })
	w := setupWorld(t, h)
	member := h.login("member@example.com", "member password")
	for _, rt := range [][2]string{{"GET", "/nodes/panel-move"}, {"POST", "/nodes/panel-move"}, {"POST", "/nodes/panel-move/switch"}, {"POST", "/nodes/panel-move/cancel"}, {"POST", "/nodes/panel-move/complete"}} {
		member.must(403, rt[0], rt[1], map[string]any{"node_id": "nod_hk1", "confirm": "hk-1"}, nil)
	}
	var st panelmove.Status
	w.owner.must(200, "GET", "/nodes/panel-move", nil, &st)
	if st.Move != nil {
		t.Fatalf("%+v", st)
	}
	w.owner.must(404, "POST", "/nodes/panel-move/switch", map[string]any{"confirm": "hk-1"}, nil)
	w.owner.must(422, "POST", "/nodes/panel-move", map[string]any{}, nil)

	// The token never leaves the panel through the API: the target's agent has it.
	var started panelMoveStarted
	r := w.owner.must(201, "POST", "/nodes/panel-move", map[string]any{"node_id": "nod_hk1"}, &started)
	if strings.Contains(string(r.body), "the-move-token") || started.Move.TargetNodeID != "nod_hk1" || started.Move.CreatedBy == "" || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%+v %v", started, r.header)
	}
	if r := w.owner.must(200, "GET", "/nodes/panel-move", nil, &st); st.Move == nil || strings.Contains(string(r.body), "the-move-token") {
		t.Fatalf("status %s", r.body)
	}

	// The switch stops this panel for good: it repeats the target's name.
	w.owner.must(422, "POST", "/nodes/panel-move/switch", map[string]any{}, nil)
	w.owner.must(422, "POST", "/nodes/panel-move/switch", map[string]any{"confirm": "other"}, nil)
	if len(mv.forced) != 0 {
		t.Fatal("an unconfirmed switch reached the manager")
	}
	// The manager's reason (which node is not ready) reaches the admin.
	mv.err = fmt.Errorf("node us-1 has not saved the new panel's address yet: %w", core.ErrConflict)
	r = w.owner.do("POST", "/nodes/panel-move/switch", map[string]any{"confirm": "hk-1"})
	var e apiError
	r.json(t, &e)
	if r.status != 409 || e.Error.Message != "node us-1 has not saved the new panel's address yet" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	mv.err = nil
	w.owner.must(202, "POST", "/nodes/panel-move/switch", map[string]any{"confirm": "hk-1", "force": true}, nil)
	if len(mv.forced) != 1 || !mv.forced[0] {
		t.Fatalf("forced %v", mv.forced)
	}
	w.owner.must(204, "POST", "/nodes/panel-move/complete", nil, nil)
	w.owner.must(204, "POST", "/nodes/panel-move/cancel", nil, nil)

	// Without the manager the feature is unavailable, not a crash.
	h2 := newHarness(t)
	w2 := setupWorld(t, h2)
	w2.owner.must(503, "GET", "/nodes/panel-move", nil, nil)
}
