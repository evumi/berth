package panelmove

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/disaster"
)

type memSettings map[string][]byte

func (m memSettings) SystemSetting(_ context.Context, k string) ([]byte, error) {
	v, ok := m[k]
	if !ok {
		return nil, core.ErrNotFound
	}
	return v, nil
}
func (m memSettings) PutSystemSetting(_ context.Context, k string, v []byte) error {
	m[k] = v
	return nil
}
func (m memSettings) DeleteSystemSetting(_ context.Context, k string) error { delete(m, k); return nil }

type memList struct{ list []string }

func (l *memList) AgentEndpoints(context.Context) ([]string, error) { return slices.Clone(l.list), nil }
func (l *memList) SetAgentEndpoints(_ context.Context, a []string) ([]string, error) {
	l.list = slices.Clone(a)
	return a, nil
}
func (l *memList) AgentEndpointStatus() []agentsrv.EndpointStatus  { return nil }
func (l *memList) PanelBackends(context.Context) ([]string, error) { return slices.Clone(l.list), nil }
func (l *memList) SetPanelBackends(_ context.Context, a []string) ([]string, error) {
	l.list = slices.Clone(a)
	return a, nil
}

// A switch that did not retire this panel, or whose retirement was undone because the new panel
// never started, must not leave a move nobody can cancel, switch or replace.
func TestCancelAfterASwitchThatDidNotRetire(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	eps, backs := &memList{list: []string{"old.example.com:7001", "100.64.0.9:7001"}}, &memList{list: []string{"http://100.64.0.9:7000"}}
	m := New(Config{DataDir: dir, Epoch: 1, Settings: memSettings{}, Endpoints: eps, Backends: backs,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000",
		Phase: PhaseSwitching, SourceEpoch: 1, SwitchedAt: time.Now(), PreviousEndpoints: []string{"old.example.com:7001"}}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := m.writeSidecar(s); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFile), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Retired: the switch happened. The move belongs to the destination now.
	if err := disaster.Retire(dir, disaster.Retirement{At: time.Now(), Reason: "moved"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cancel on a retired panel: %v", err)
	}
	if !slices.Contains(eps.list, "100.64.0.9:7001") {
		t.Fatal("a refused cancel changed the endpoint list")
	}

	// The retirement was undone (the new panel never started): this panel serves again and
	// gives the move up; nothing of it is left to fetch.
	if err := disaster.Unretire(dir); err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(eps.list, []string{"old.example.com:7001"}) || len(backs.list) != 0 {
		t.Fatalf("lists after the cancel: %v %v", eps.list, backs.list)
	}
	if st, _ := m.Status(ctx); st.Move != nil {
		t.Fatal("the move is still stored")
	}
	for _, f := range []string{keyFile, sidecarFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind: its snapshots stay fetchable", f)
		}
	}
	// The destination never cancels the move it came from.
	dest := New(Config{DataDir: t.TempDir(), Epoch: 2, Settings: memSettings{}, Endpoints: eps, Backends: backs,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
	_ = dest.save(ctx, s)
	if err := dest.Cancel(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cancel on the destination: %v", err)
	}
}

type statusAgent struct{ json string }

func (a *statusAgent) Send(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if cmd.GetPanelMoveStatus() != nil {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: []byte(a.json)}}, nil
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

// The standby keeps answering after the unit that waits for the final snapshot is gone (the
// node restarted). Switching then would retire this panel with nothing to follow it.
func TestSwitchWaitsForARunningMoveIn(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"waiting","running":true}`}
	lists := &memList{}
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: lists, Backends: lists, Agents: agent,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }})
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(ctx)
	if err != nil || len(st.Blockers) != 0 || st.TargetStep != "waiting" {
		t.Fatalf("%+v %v", st, err)
	}
	agent.json = `{"step":"waiting","running":false}`
	st, _ = m.Status(ctx)
	if len(st.Blockers) != 1 || st.TargetStep != "failed" || st.Standby != "standby" {
		t.Fatalf("a node that no longer waits is ready to switch: %+v", st)
	}
	if _, err := m.Switch(ctx, false); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("switch: %v", err)
	}
	if r, _ := disaster.Retired(m.cfg.DataDir); r != nil {
		t.Fatal("the refused switch retired the panel")
	}
	// An agent from before this field says nothing about it: not a blocker by itself.
	agent.json = `{"step":"waiting"}`
	if st, _ = m.Status(ctx); len(st.Blockers) != 0 {
		t.Fatalf("%+v", st)
	}
	// A target that says the panel already moved to it refuses the cancel, and nothing is undone.
	refuse := &refusingAgent{}
	m2 := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{list: []string{"100.64.0.9:7001"}}, Backends: &memList{}, Agents: refuse,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true }})
	_ = m2.save(ctx, s)
	if err := m2.Cancel(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cancel against a refusing target: %v", err)
	}
	if got, _ := m2.cfg.Endpoints.AgentEndpoints(ctx); len(got) != 1 {
		t.Fatalf("a refused cancel changed the endpoint list: %v", got)
	}
	if st, _ := m2.Status(ctx); st.Move == nil {
		t.Fatal("a refused cancel removed the move")
	}
}

type refusingAgent struct{}

func (refusingAgent) Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return &agentpb.CommandResult{Error: "the panel already moved to this node"}, nil
}

// A panel whose state cannot move (PostgreSQL) says so in its status, before any Start.
func TestStatusListsUnsupported(t *testing.T) {
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Unsupported: "this panel stores its state in PostgreSQL"})
	st, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Blockers) != 1 || st.Blockers[0] != "this panel stores its state in PostgreSQL" {
		t.Fatalf("blockers %q", st.Blockers)
	}
}
