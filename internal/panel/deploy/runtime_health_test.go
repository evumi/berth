package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestRuntimeHealthVerifiesRestartBeforeRestoringTraffic(t *testing.T) {
	e := newTestEnv(t, 1)
	_, d, inst := liveOne(t, e, "svc_runtime", func(s *core.Service) {
		s.Health.Path = "/health/ready"
		s.Health.StartTimeoutSecs = 60
	})
	now := time.Now()
	e.o.cfg.Now = func() time.Time { return now }
	healthy, restarts := false, 0
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		rc := m.GetRecoverContainer()
		if rc == nil {
			return nil, nil, false
		}
		if rc.Health == nil || rc.Health.Path != "/health/ready" || rc.Health.ContainerId != inst.ContainerID {
			t.Errorf("missing scoped health check: %v", rc)
		}
		outcome := "unhealthy"
		if healthy {
			outcome = "healthy"
		} else if !rc.InspectOnly {
			restarts++
			outcome = "started"
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: outcome}}}, nil, true
	})
	check := func() { e.o.checkRuntimeHealth(context.Background(), inst); e.o.bg.Wait() }
	check()
	if got := e.instances(d.ID)[0]; got.Weight != inst.Weight || restarts != 0 {
		t.Fatalf("the only replica keeps traffic during its startup grace: %+v restarts=%d", got, restarts)
	}
	now = now.Add(61 * time.Second)
	check()
	if got := e.instances(d.ID)[0]; got.Weight != 0 || restarts != 1 {
		t.Fatalf("a due restart should drain first: %+v restarts=%d", got, restarts)
	} else if !strings.Contains(got.HealthReason, "fails its runtime health check") || got.State != core.InstanceHealthy {
		t.Fatalf("a withdrawn instance must say why (state stays healthy): %+v", got)
	}
	// The start event is NOT readiness; the second process is still broken.
	e.o.OnEvent(inst.NodeID, &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	check()
	if e.instances(d.ID)[0].Weight != 0 || restarts != 1 {
		t.Fatal("start restored traffic or skipped grace")
	}
	now = now.Add(3 * time.Minute)
	check()
	if restarts != 2 {
		t.Fatalf("unhealthy second boot was not recovered: %d", restarts)
	}
	healthy = true
	check()
	if got := e.instances(d.ID)[0]; got.Weight != inst.Weight {
		t.Fatalf("healthy did not restore weight: %+v", got)
	} else if got.HealthReason != "" {
		t.Fatalf("a passing probe must clear the reason: %q", got.HealthReason)
	}
	if !strings.Contains(e.events(d.ID), "passed runtime health checks") {
		t.Fatal("missing recovery event")
	}
}

func TestRuntimeHealthUnknownAndStoppedAreNotRestarted(t *testing.T) {
	e := newTestEnv(t, 1)
	_, d, inst := liveOne(t, e, "svc_unknown", nil)
	calls, restarts := 0, 0
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRecoverContainer() == nil {
			return nil, nil, false
		}
		calls++
		if !m.GetRecoverContainer().GetInspectOnly() {
			restarts++
		}
		return nil, errors.New("agent disconnected"), true
	})
	e.o.checkRuntimeHealth(context.Background(), inst)
	if e.instances(d.ID)[0].Weight != inst.Weight {
		t.Fatal("connection failure was treated as application failure")
	}
	e.o.stoppedOutside(inst.NodeID, inst.ID, inst.ContainerID)
	e.o.checkRuntimeHealth(context.Background(), inst)
	if calls != 2 || restarts != 0 {
		t.Fatalf("explicitly stopped container: %d probes, %d restarts; want one inspect-only probe", calls, restarts)
	}
	e.o.cancelRecovery(inst.NodeID, inst.ID, inst.ContainerID)
	e.o.checkRuntimeHealth(context.Background(), inst)
	if calls != 3 || restarts != 0 {
		t.Fatal("explicit start did not re-enable monitoring")
	}
}

// An instance stopped outside Berth (docker stop, podman stop) loses its traffic but is never
// started again; once its operator starts it and it is healthy, its traffic comes back.
func TestRuntimeHealthWithdrawsStoppedInstance(t *testing.T) {
	e := newTestEnv(t, 1)
	_, d, inst := liveOne(t, e, "svc_stopped", func(s *core.Service) { s.Replicas = 2 })
	healthy, restarts := false, 0
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		rc := m.GetRecoverContainer()
		if rc == nil {
			return nil, nil, false
		}
		if !rc.InspectOnly {
			restarts++
		}
		outcome := "exited"
		if healthy {
			outcome = "healthy"
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: outcome}}}, nil, true
	})
	weight := func() int {
		for _, x := range e.instances(d.ID) {
			if x.ID == inst.ID {
				return x.Weight
			}
		}
		t.Fatal("instance gone")
		return 0
	}
	e.o.stoppedOutside(inst.NodeID, inst.ID, inst.ContainerID)
	e.o.checkRuntimeHealth(context.Background(), inst)
	e.o.bg.Wait()
	if weight() != 0 || restarts != 0 {
		t.Fatalf("stopped instance: weight %d, restarts %d; want withdrawn, not restarted", weight(), restarts)
	}
	for _, x := range e.instances(d.ID) {
		if x.ID == inst.ID && !strings.Contains(x.HealthReason, "Stopped outside Berth") {
			t.Fatalf("stopped instance shows no reason: %+v", x)
		}
	}
	e.o.cancelRecovery(inst.NodeID, inst.ID, inst.ContainerID) // the operator's start
	healthy = true
	cur := inst
	cur.Weight = 0
	e.o.checkRuntimeHealth(context.Background(), cur)
	e.o.bg.Wait()
	if weight() == 0 || restarts != 0 {
		t.Fatalf("started again: weight %d, restarts %d; want traffic back", weight(), restarts)
	}
	for _, x := range e.instances(d.ID) {
		if x.ID == inst.ID && x.HealthReason != "" {
			t.Fatalf("reason kept after recovery: %+v", x)
		}
	}
}

func TestRuntimeHealthDoesNotRaceServiceStop(t *testing.T) {
	e := newTestEnv(t, 1)
	_, _, inst := liveOne(t, e, "svc_health_stop", nil)
	entered, finished := make(chan struct{}), make(chan struct{})
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRecoverContainer() == nil {
			return nil, nil, false
		}
		close(entered)
		<-finished
		return nil, errors.New("cancelled"), true
	})
	done := make(chan struct{})
	go func() { e.o.checkRuntimeHealth(context.Background(), inst); close(done) }()
	<-entered
	stopped := make(chan struct{})
	go func() {
		release := e.o.stopRuns(context.Background(), inst.ServiceID+"|", errServiceStopped)
		release()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stop did not wait for health recovery")
	case <-time.After(20 * time.Millisecond):
	}
	close(finished)
	<-done
	<-stopped
}

func TestRecoveryAllowsExplicitSameDeploymentVolumeOverlap(t *testing.T) {
	e := newTestEnv(t, 1)
	_, _, inst := liveOne(t, e, "svc_overlap", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.VolumeOverlap = true
		s.Replicas = 2
	})
	if got, why := e.o.recoverable(context.Background(), inst, inst.ContainerID); got == nil {
		t.Fatalf("explicit same-deployment overlap blocked recovery: %s", why)
	}
}

// An unhealthy running container must exhaust its 3-attempt recovery budget inside
// RecoverWindow rather than backing off past the window (32m > 30m) and restarting forever.
func TestRuntimeHealthUnhealthyContainerExhaustsBudgetWithinWindow(t *testing.T) {
	e := newTestEnv(t, 1)
	_, d, inst := liveOne(t, e, "svc_unhealthy_budget", func(s *core.Service) {
		s.Health.Path = "/health"
		s.Health.StartTimeoutSecs = 10
	})
	now := time.Now()
	e.o.cfg.Now = func() time.Time { return now }
	restarts := 0
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		rc := m.GetRecoverContainer()
		if rc == nil {
			return nil, nil, false
		}
		outcome := "unhealthy"
		if !rc.InspectOnly {
			restarts++
			outcome = "started"
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: outcome}}}, nil, true
	})
	check := func() {
		cur := e.instances(d.ID)[0]
		e.o.checkRuntimeHealth(context.Background(), cur)
		e.o.bg.Wait()
	}
	// Initial unhealthy observation starts the startup grace timer.
	check()
	now = now.Add(15 * time.Second)
	firstAttemptAt := now
	for want := 1; want <= e.o.cfg.RecoverMaxAttempts; want++ {
		check()
		if restarts != want {
			t.Fatalf("attempt %d: restarts = %d, want %d", want, restarts, want)
		}
		e.o.recoverMu.Lock()
		next := e.o.recoveries[inst.ID].nextRestart
		e.o.recoverMu.Unlock()
		if delay := next.Sub(now); delay > max(e.o.cfg.RecoverWindow/4, e.o.cfg.RecoverGrace) {
			t.Fatalf("attempt %d: backoff delay %s exceeds RecoverWindow/4 (%s)", want, delay, e.o.cfg.RecoverWindow/4)
		}
		now = next
	}
	if elapsed := now.Sub(firstAttemptAt); elapsed >= e.o.cfg.RecoverWindow {
		t.Fatalf("elapsed %s reached RecoverWindow %s before budget exhaustion", elapsed, e.o.cfg.RecoverWindow)
	}
	// Next due check sees 3 attempts inside RecoverWindow and stops restarting.
	check()
	if restarts != e.o.cfg.RecoverMaxAttempts {
		t.Fatalf("restarts = %d after budget exhaustion, want %d", restarts, e.o.cfg.RecoverMaxAttempts)
	}
	if got := e.instances(d.ID)[0].HealthReason; !strings.Contains(got, "Automatic restarts stopped") {
		t.Fatalf("health reason = %q, want automatic restarts stopped", got)
	}
	// Advancing well past RecoverWindow must not resume restarts while exhausted.
	now = now.Add(2 * e.o.cfg.RecoverWindow)
	check()
	if restarts != e.o.cfg.RecoverMaxAttempts {
		t.Fatalf("exhausted container restarted again: %d", restarts)
	}
}

// A passing runtime health probe resets an exhausted restart budget and stale spent reason so
// a container that recovers is monitored and recoverable again.
func TestRuntimeHealthHealthyProbeClearsExhaustedBudget(t *testing.T) {
	e := newTestEnv(t, 1)
	_, d, inst := liveOne(t, e, "svc_recover_exhausted", func(s *core.Service) {
		s.Health.Path = "/health"
		s.Health.StartTimeoutSecs = 10
	})
	now := time.Now()
	e.o.cfg.Now = func() time.Time { return now }
	healthy := false
	restarts := 0
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		rc := m.GetRecoverContainer()
		if rc == nil {
			return nil, nil, false
		}
		outcome := "unhealthy"
		if healthy {
			outcome = "healthy"
		} else if !rc.InspectOnly {
			restarts++
			outcome = "started"
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: outcome}}}, nil, true
	})
	check := func() {
		cur := e.instances(d.ID)[0]
		e.o.checkRuntimeHealth(context.Background(), cur)
		e.o.bg.Wait()
	}
	check()
	now = now.Add(15 * time.Second)
	for range e.o.cfg.RecoverMaxAttempts + 1 {
		check()
		e.o.recoverMu.Lock()
		next := e.o.recoveries[inst.ID].nextRestart
		e.o.recoverMu.Unlock()
		if next.After(now) {
			now = next
		}
	}
	if got := e.instances(d.ID)[0].HealthReason; !strings.Contains(got, "Automatic restarts stopped") {
		t.Fatalf("expected spent budget reason, got %q", got)
	}
	healthy = true
	check()
	if got := e.instances(d.ID)[0]; got.Weight != inst.Weight || got.HealthReason != "" {
		t.Fatalf("healthy recovery did not restore instance: %+v", got)
	}
	e.o.recoverMu.Lock()
	r := e.o.recoveries[inst.ID]
	exhausted, spent, attempts := r.exhausted, r.spentReason, len(r.attempts)
	e.o.recoverMu.Unlock()
	if exhausted || spent != "" || attempts != 0 {
		t.Fatalf("stale recovery state after healthy probe: exhausted=%t spent=%q attempts=%d", exhausted, spent, attempts)
	}
	// A subsequent failure can be recovered again rather than staying stuck.
	healthy = false
	check()
	now = now.Add(15 * time.Second)
	check()
	if restarts != e.o.cfg.RecoverMaxAttempts+1 {
		t.Fatalf("restarts = %d after recovery reset, want %d", restarts, e.o.cfg.RecoverMaxAttempts+1)
	}
}
