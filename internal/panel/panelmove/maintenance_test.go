package panelmove

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/maintenance"
)

// A switch excludes upgrades, agent rollouts and work on Headscale, and is refused during them.
func TestSwitchHoldsTheMaintenanceLock(t *testing.T) {
	ctx := context.Background()
	lock := &maintenance.Lock{}
	mover := &fakeMover{desc: movableHeadscale()}
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{list: []string{"100.64.0.9:7001"}}, Backends: &memList{},
		Agents: &statusAgent{json: `{"step":"waiting","running":true,"headscale":{"state":"ready"}}`}, Headscale: mover, Maintenance: lock,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }, RecoverEvery: -1})
	mover.dataDir = m.cfg.DataDir
	if err := m.save(ctx, &State{ID: "pmv_1", TargetNodeID: "nod_hk", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1, Headscale: "berth-headscale"}); err != nil {
		t.Fatal(err)
	}
	release, err := lock.Acquire(maintenance.PanelUpgrade)
	if err != nil {
		t.Fatal(err)
	}
	var busy *maintenance.Busy
	if _, err := m.Switch(ctx, false); !errors.Is(err, core.ErrConflict) || !errors.As(err, &busy) {
		t.Fatalf("during an upgrade: %v", err)
	}
	if s, _ := m.load(ctx); s.Phase != PhasePrepared || len(mover.calls) != 0 {
		t.Fatalf("something was done: %+v %v", s, mover.calls)
	}
	release()

	during := ""
	mover.onStop = func() { during = lock.Holder() }
	mover.stopErr = errors.New("docker is not running")
	if _, err := m.Switch(ctx, false); err == nil {
		t.Fatal("no error")
	}
	if during != maintenance.PanelMove || lock.Holder() != "" {
		t.Fatalf("held by %q during it, by %q after it failed", during, lock.Holder())
	}
	mover.stopErr = nil
	if _, err := m.Switch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if lock.Holder() != maintenance.PanelMove {
		t.Fatal("the retired panel can start something else before it stops")
	}
}
