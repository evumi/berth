package deploy

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestDockerVolumeNameGen(t *testing.T) {
	base := DockerVolumeName("org_a", "svc_x", "env_a", "data")
	if got := DockerVolumeNameGen("org_a", "svc_x", "env_a", "data", 0); got != base {
		t.Fatalf("gen 0 = %q, want %q", got, base)
	}
	if got := DockerVolumeNameGen("org_a", "svc_x", "env_a", "data", -1); got != base {
		t.Fatalf("gen -1 = %q, want %q", got, base)
	}
	if got := DockerVolumeNameGen("org_a", "svc_x", "env_a", "data", 2); got != base+"-g2" {
		t.Fatalf("gen 2 = %q, want %q", got, base+"-g2")
	}
}

func TestHoldQuiesceStopsAndRestartsService(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", func(s *core.Service) {
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)

	ctx := context.Background()
	resume, err := e.o.HoldQuiesce(ctx, e.org, "svc_app", e.env, "quiesced backup")
	if err != nil {
		t.Fatalf("HoldQuiesce: %v", err)
	}
	// While quiesced, no live instances should remain.
	insts, err := e.st.Org(e.org).ServiceInstances(ctx, "svc_app", e.env)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range insts {
		if liveInstance(i.State) {
			t.Fatalf("instance %s still %s while quiesced", i.ID, i.State)
		}
	}

	if err := resume(ctx); err != nil {
		t.Fatalf("resume: %v", err)
	}
	// Wait for the restart deployment to go live.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ds, err := e.st.Org(e.org).Deployments(ctx, "svc_app", e.env, 10)
		if err == nil && len(ds) >= 2 && ds[0].Status == core.DeployLive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("service did not restart after resume")
}

func TestSwapVolumeGenerationAndRollback(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_vol", func(s *core.Service) {
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	d := e.queue("svc_vol", nil)
	e.wait(d.ID, core.DeployLive)

	ctx := context.Background()
	// Successful swap from gen 0 -> gen 1.
	if err := e.o.SwapVolumeGeneration(ctx, e.org, "svc_vol", e.env, 1, "node1", "u1"); err != nil {
		t.Fatalf("SwapVolumeGeneration(1): %v", err)
	}
	gen, err := e.st.Org(e.org).VolumeGeneration(ctx, "svc_vol", e.env)
	if err != nil || gen != 1 {
		t.Fatalf("gen = %d, err = %v", gen, err)
	}
	runs := e.agents.cmds("run")
	lastRun := runs[len(runs)-1].msg.GetRun()
	wantVol := DockerVolumeNameGen(e.org, "svc_vol", e.env, "data", 1)
	if len(lastRun.Volumes) != 1 || lastRun.Volumes[0].Name != wantVol {
		t.Fatalf("mounted volume = %v, want %s", lastRun.Volumes, wantVol)
	}

	// Failed swap to gen 2 must automatically roll back to gen 1 and restart on gen 1!
	var failGen2 atomic.Bool
	failGen2.Store(true)
	e.agents.setHook(func(node string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if rc := msg.GetRun(); rc != nil && len(rc.Volumes) > 0 && strings.HasSuffix(rc.Volumes[0].Name, "-g2") && failGen2.Load() {
			return &agentpb.CommandResult{Ok: false, Error: "corrupt restored volume"}, nil, true
		}
		return nil, nil, false
	})
	err = e.o.SwapVolumeGeneration(ctx, e.org, "svc_vol", e.env, 2, "node1", "u1")
	if err == nil || !strings.Contains(err.Error(), "rolled back to generation 1") {
		t.Fatalf("expected rollback error, got: %v", err)
	}
	gen, err = e.st.Org(e.org).VolumeGeneration(ctx, "svc_vol", e.env)
	if err != nil || gen != 1 {
		t.Fatalf("gen after rollback = %d, err = %v", gen, err)
	}
	// Rollback deployment should become live using gen 1.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs = e.agents.cmds("run")
		if len(runs) > 0 {
			lr := runs[len(runs)-1].msg.GetRun()
			if len(lr.Volumes) == 1 && lr.Volumes[0].Name == wantVol {
				ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_vol", e.env, 5)
				if len(ds) > 0 && ds[0].Status == core.DeployLive {
					return
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("rollback deployment to generation 1 did not become live")
}

func TestSwapVolumeGenerationCrossNodeDisasterRecovery(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_dr", func(s *core.Service) {
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	// Pin to node1 and deploy.
	ctx := context.Background()
	if err := e.st.Org(e.org).SetVolumeNode(ctx, "svc_dr", e.env, "node1"); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_dr", nil)
	e.wait(d.ID, core.DeployLive)

	// Simulate node1 dying / disconnecting.
	e.agents.mu.Lock()
	e.agents.offline["node1"] = true
	e.agents.mu.Unlock()

	// Cross-node disaster recovery swap to node2 generation 1 must succeed!
	if err := e.o.SwapVolumeGeneration(ctx, e.org, "svc_dr", e.env, 1, "node2", "u1"); err != nil {
		t.Fatalf("cross-node SwapVolumeGeneration: %v", err)
	}
	gen, _ := e.st.Org(e.org).VolumeGeneration(ctx, "svc_dr", e.env)
	pin, _ := e.st.Org(e.org).VolumeNode(ctx, "svc_dr", e.env)
	if gen != 1 || pin != "node2" {
		t.Fatalf("gen=%d pin=%q, want gen=1 pin=node2", gen, pin)
	}
	runs := e.agents.cmds("run")
	last := runs[len(runs)-1]
	wantVol := DockerVolumeNameGen(e.org, "svc_dr", e.env, "data", 1)
	if last.node != "node2" || last.msg.GetRun().Volumes[0].Name != wantVol {
		t.Fatalf("last run = node %s vol %v, want node2 %s", last.node, last.msg.GetRun().Volumes, wantVol)
	}
}


func TestSwapVolumeGenerationRollbackCleansFailedVolumeAndRetriesOnG2(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_retry", func(s *core.Service) {
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	d := e.queue("svc_retry", nil)
	e.wait(d.ID, core.DeployLive)

	ctx := context.Background()
	os := e.st.Org(e.org)

	// Allocate g1, fail container startup on g1 -> rollback must remove g1 volume!
	cur, g1, err := os.AllocateVolumeGeneration(ctx, "svc_retry", e.env)
	if err != nil || cur != 0 || g1 != 1 {
		t.Fatalf("first allocate = (%d, %d, %v), want (0, 1, nil)", cur, g1, err)
	}
	var removed []string
	e.agents.setHook(func(node string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if rc := msg.GetRun(); rc != nil && len(rc.Volumes) > 0 && strings.HasSuffix(rc.Volumes[0].Name, "-g1") {
			return &agentpb.CommandResult{Ok: false, Error: "corrupt g1"}, nil, true
		}
		if rm := msg.GetRemoveOrphanVolume(); rm != nil {
			removed = append(removed, rm.GetName())
		}
		return nil, nil, false
	})
	err = e.o.SwapVolumeGeneration(ctx, e.org, "svc_retry", e.env, g1, "node1", "u1")
	if err == nil || !strings.Contains(err.Error(), "rolled back to generation 0") {
		t.Fatalf("expected rollback to gen 0, got: %v", err)
	}
	wantG1 := DockerVolumeNameGen(e.org, "svc_retry", e.env, "data", 1)
	foundRemoved := false
	for _, n := range removed {
		if n == wantG1 {
			foundRemoved = true
		}
	}
	if !foundRemoved {
		t.Fatalf("rollback did not remove failed g1 volume %s; removed=%v", wantG1, removed)
	}

	// Wait for rollback deployment to stabilize on gen 0.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ds, _ := os.Deployments(ctx, "svc_retry", e.env, 5)
		if len(ds) >= 3 && ds[0].Status == core.DeployLive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Subsequent retry allocates monotonic g2 (never collides with g1!) and succeeds!
	cur2, g2, err := os.AllocateVolumeGeneration(ctx, "svc_retry", e.env)
	if err != nil || cur2 != 0 || g2 != 2 {
		t.Fatalf("retry allocate = (%d, %d, %v), want (0, 2, nil)", cur2, g2, err)
	}
	if err := e.o.SwapVolumeGeneration(ctx, e.org, "svc_retry", e.env, g2, "node1", "u1"); err != nil {
		t.Fatalf("retry SwapVolumeGeneration(g2): %v", err)
	}
	gen, _ := os.VolumeGeneration(ctx, "svc_retry", e.env)
	if gen != 2 {
		t.Fatalf("gen after retry = %d, want 2", gen)
	}
}

func TestSwapVolumeGenerationPreChecksRegionAndClearsEmptyPinOnRollback(t *testing.T) {
	e := newTestEnv(t, 2)
	// Give node1 a region; leave node2 without a region.
	ctx := context.Background()
	if err := e.st.System().SetNodeRegion(ctx, "node1", "us-west"); err != nil {
		t.Fatal(err)
	}

	e.service("svc_reg", func(s *core.Service) {
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.DeploymentRegions = []string{"us-west"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	d := e.queue("svc_reg", nil)
	e.wait(d.ID, core.DeployLive)
	e.agents.reset()

	// P2-16: target node2 (no region) must fail BEFORE stopping live containers on node1.
	err := e.o.SwapVolumeGeneration(ctx, e.org, "svc_reg", e.env, 1, "node2", "u1")
	if err == nil || !strings.Contains(err.Error(), "has no region") {
		t.Fatalf("expected region error, got %v", err)
	}
	if stops := e.agents.cmds("stop"); len(stops) != 0 {
		t.Fatalf("expected 0 stop commands on region pre-check failure, got %d", len(stops))
	}

	// P2-19: rollback with prevPin == "" clears the volume pin instead of leaving it on node2.
	e.service("svc_unpinned", func(s *core.Service) {
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	e.agents.setHook(func(node string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if rc := msg.GetRun(); rc != nil && len(rc.Volumes) > 0 && strings.HasSuffix(rc.Volumes[0].Name, "-g1") {
			return &agentpb.CommandResult{Ok: false, Error: "start fail"}, nil, true
		}
		return nil, nil, false
	})
	// Service has no prior pin (prevPin == ""), has a container image so shouldStart=true.
	if err := e.o.SwapVolumeGeneration(ctx, e.org, "svc_unpinned", e.env, 1, "node2", "u1"); err == nil {
		t.Fatal("expected swap error")
	}
	pin, err := e.st.Org(e.org).VolumeNode(ctx, "svc_unpinned", e.env)
	if err != nil || pin != "" {
		t.Fatalf("pin after rollback from empty prevPin = %q (err=%v), want empty", pin, err)
	}
}

func TestClusterBootstrapFailsClosedOnUnavailableVolumePin(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	os := e.st.Org(e.org)
	e.service("svc_redis", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", DatabaseVersion: "7", Image: "redis:7-alpine"}
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Port = 6379
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	// Pin restored Redis data volume to node2, then take node2 offline (unschedulable).
	if err := os.SetVolumeNode(ctx, "svc_redis", e.env, "node2"); err != nil {
		t.Fatal(err)
	}
	e.agents.mu.Lock()
	e.agents.offline["node2"] = true
	e.agents.mu.Unlock()
	if err := e.st.System().SetNodeStatus(ctx, "node2", core.NodeOffline, time.Now()); err != nil {
		t.Fatal(err)
	}

	d := e.wait(e.queue("svc_redis", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "node2") {
		t.Fatalf("expected error referencing pinned node2, got %q", d.Error)
	}
	if runs := sentTo(e, "run", "node1"); len(runs) != 0 {
		t.Fatalf("cluster bootstrap fell back to empty node1 (%d runs) despite explicit volume pin!", len(runs))
	}
}
