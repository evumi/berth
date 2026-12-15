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

func instanceReason(t *testing.T, e *tenv, depID string) string {
	t.Helper()
	return e.instances(depID)[0].HealthReason
}

// A worker without a port or health command is never probed, so nothing but the start event
// can take "stopped outside Berth" off it again after the operator started it.
func TestStartEventClearsStoppedOutsideReason(t *testing.T) {
	e := newTestEnv(t, 1)
	_, d, inst := liveOne(t, e, "svc_sr", func(s *core.Service) { s.Kind, s.Port, s.Public = core.ServiceBackground, 0, false })
	if err := e.st.Org(e.org).UpdateInstanceAddr(context.Background(), inst.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	ev := func(a string) *agentpb.ContainerEvent {
		return &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: a}
	}
	e.o.OnEvent("node1", ev("stop"))
	if r := instanceReason(t, e, d.ID); !strings.Contains(r, "Stopped outside Berth") {
		t.Fatalf("reason after docker stop: %q", r)
	}
	e.o.OnEvent("node1", ev("start"))
	if r := instanceReason(t, e, d.ID); r != "" {
		t.Fatalf("reason after docker start: %q", r)
	}
	// The budget reason of an unprobed instance goes the same way; a start of another
	// container does not touch it.
	if err := e.st.Org(e.org).SetInstanceHealthReason(context.Background(), inst.ID, "Not running: automatic restarts stopped after 3 attempts within 1h. Redeploy the service to start it again."); err != nil {
		t.Fatal(err)
	}
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: "ctr-other", Action: "start"})
	if instanceReason(t, e, d.ID) == "" {
		t.Fatal("a start of another container cleared the reason")
	}
	e.o.OnEvent("node1", ev("start"))
	if r := instanceReason(t, e, d.ID); r != "" {
		t.Fatalf("budget reason after a manual start: %q", r)
	}
}

// Berth's own runtime restart (the engine emits stop, then start) is not an operator's stop:
// the instance is not marked stopped outside Berth and is still recovered later.
func TestOwnRestartStopEventIsNotAnOperatorStop(t *testing.T) {
	var nowNS atomic.Int64
	nowNS.Store(time.Now().UnixNano())
	e := newTestEnv(t, 1, func(c *Config) {
		c.Now = func() time.Time { return time.Unix(0, nowNS.Load()) }
	})
	_, d, inst := liveOne(t, e, "svc_ors", func(s *core.Service) { s.Health.StartTimeoutSecs = 1 })
	stopSeen := false
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		rc := m.GetRecoverContainer()
		if rc == nil {
			return nil, nil, false
		}
		out := "unhealthy"
		if !rc.InspectOnly {
			// What the engine does inside ContainerRestart.
			e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop"})
			stopSeen = true
			out = "started"
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: out}}}, nil, true
	})
	e.o.checkRuntimeHealth(context.Background(), inst)
	nowNS.Add(int64(5 * time.Second))
	e.o.checkRuntimeHealth(context.Background(), inst)
	e.o.bg.Wait()
	if !stopSeen {
		t.Fatal("no restart was made")
	}
	if r := instanceReason(t, e, d.ID); strings.Contains(r, "Stopped outside Berth") {
		t.Fatalf("Berth's restart was reported as an outside stop: %q", r)
	}
	e.o.recoverMu.Lock()
	stopped := e.o.recoveries[inst.ID] != nil && e.o.recoveries[inst.ID].stopped
	e.o.recoverMu.Unlock()
	if stopped {
		t.Fatal("recovery was disabled by Berth's own restart")
	}
	// Later, an operator's stop still counts.
	nowNS.Add(int64(time.Minute))
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop"})
	if r := instanceReason(t, e, d.ID); !strings.Contains(r, "Stopped outside Berth") {
		t.Fatalf("an operator stop after the restart: %q", r)
	}
}

// A manual start after the restart budget was exhausted clears exhausted/spentReason/attempts
// so the container is recoverable again and does not stay permanently stuck.
func TestManualStartAfterExhaustedBudgetResetsRecoveryState(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	})
	ra, d, inst := liveOne(t, e, "svc_manual_reset", func(s *core.Service) {
		s.Kind, s.Port, s.Public = core.ServiceBackground, 0, false
	})
	if err := e.st.Org(e.org).UpdateInstanceAddr(context.Background(), inst.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= e.o.cfg.RecoverMaxAttempts; n++ {
		die(e, "node1", inst, 1)
		waitRecovers(t, e, ra, n)
	}
	die(e, "node1", inst, 1)
	e.o.bg.Wait()
	if r := instanceReason(t, e, d.ID); !strings.Contains(r, "automatic restarts stopped") {
		t.Fatalf("reason = %q, want automatic restarts stopped", r)
	}
	// Wrong node or wrong container start must not clear state or record an exitLog entry.
	e.o.OnEvent("node2", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: "ctr-wrong", Action: "start"})
	e.o.recoverMu.Lock()
	stillExhausted := e.o.recoveries[inst.ID].exhausted
	e.o.recoverMu.Unlock()
	if !stillExhausted {
		t.Fatal("start from wrong node/container cleared exhausted state")
	}
	// Real manual start clears the exhausted budget and health reason.
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	if r := instanceReason(t, e, d.ID); r != "" {
		t.Fatalf("reason after manual start = %q, want empty", r)
	}
	e.o.recoverMu.Lock()
	r := e.o.recoveries[inst.ID]
	exhausted, spent, attempts, kind := r.exhausted, r.spentReason, len(r.attempts), r.reasonKind
	e.o.recoverMu.Unlock()
	if exhausted || spent != "" || attempts != 0 || kind != reasonNone {
		t.Fatalf("recovery state not reset: exhausted=%t spent=%q attempts=%d kind=%v", exhausted, spent, attempts, kind)
	}
	// Another crash is recovered again.
	die(e, "node1", inst, 1)
	waitRecovers(t, e, ra, e.o.cfg.RecoverMaxAttempts+1)
}

// OnEvent("start") validates the instance before calling noteStart, and pruneStaleRecoveries
// removes stale exitLogs entries alongside recoveries so exitLogs never leaks.
func TestStartValidationAndExitLogPruning(t *testing.T) {
	e := newTestEnv(t, 1)
	_, _, inst := liveOne(t, e, "svc_exit_prune", nil)
	// Bogus start events must not create exitLogs entries.
	e.o.OnEvent("node2", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: "ins_unknown", ContainerId: "ctr-x", Action: "start"})
	e.o.recoverMu.Lock()
	nBefore := len(e.o.exitLogs)
	e.o.recoverMu.Unlock()
	if nBefore != 0 {
		t.Fatalf("invalid start events polluted exitLogs: %d entries", nBefore)
	}
	// Valid start records exitLogs entry, and pruning removes it once the instance is stopped.
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	e.o.recoverMu.Lock()
	_, exists := e.o.exitLogs[inst.ID]
	e.o.recoverMu.Unlock()
	if !exists {
		t.Fatal("valid start did not record exitLog")
	}
	if err := e.st.Org(e.org).UpdateInstanceRouting(context.Background(), inst.ID, core.InstanceHealthy, core.InstanceStopped, 0); err != nil {
		t.Fatal(err)
	}
	e.o.pruneStaleRecoveries(context.Background(), "")
	e.o.recoverMu.Lock()
	_, stillExists := e.o.exitLogs[inst.ID]
	e.o.recoverMu.Unlock()
	if stillExists {
		t.Fatal("pruneStaleRecoveries leaked stopped instance in exitLogs")
	}
}
