package deploy

import (
	"context"
	"strings"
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
	e := newTestEnv(t, 1)
	now := time.Now()
	e.o.cfg.Now = func() time.Time { return now }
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
	now = now.Add(5 * time.Second)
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
	now = now.Add(time.Minute)
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop"})
	if r := instanceReason(t, e, d.ID); !strings.Contains(r, "Stopped outside Berth") {
		t.Fatalf("an operator stop after the restart: %q", r)
	}
}
