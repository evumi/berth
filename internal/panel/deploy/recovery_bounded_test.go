package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// recoverAgent answers RecoverContainer with outcome (or err) and counts the commands.
type recoverAgent struct {
	mu      sync.Mutex
	outcome string
	err     error
	fail    string // ok=false with this error
	sent    []*agentpb.RecoverContainer
	nodes   []string
}

func (r *recoverAgent) hook(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	rc := m.GetRecoverContainer()
	if rc == nil {
		return nil, nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, rc)
	r.nodes = append(r.nodes, node)
	if r.err != nil {
		return nil, r.err, true
	}
	if r.fail != "" {
		return &agentpb.CommandResult{RequestId: m.RequestId, Error: r.fail}, nil, true
	}
	return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_RecoverContainer{
		RecoverContainer: &agentpb.RecoverContainerResult{Outcome: r.outcome, State: "exited", ExitCode: 134},
	}}, nil, true
}

func (r *recoverAgent) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

// liveOne deploys one healthy instance of a fresh service and wires the recover hook.
func liveOne(t *testing.T, e *tenv, svcID string, mut func(*core.Service)) (*recoverAgent, *core.Deployment, core.Instance) {
	t.Helper()
	e.service(svcID, mut)
	d := e.queue(svcID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	ra := &recoverAgent{outcome: "started"}
	e.agents.setHook(ra.hook)
	return ra, d, e.instances(d.ID)[0]
}

func die(e *tenv, node string, inst core.Instance, code int32) {
	e.o.OnEvent(node, &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "die", ExitCode: code})
}

// waitRecovers waits for n RecoverContainer commands, then for the attempt to finish.
func waitRecovers(t *testing.T, e *tenv, ra *recoverAgent, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for ra.count() < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	e.o.bg.Wait()
	if got := ra.count(); got != n {
		t.Fatalf("%d recover commands, want %d", got, n)
	}
}

// Incident 2026-11-01: a diagnostic `docker kill --signal=USR1` cancelled Docker's restart
// manager, the process later aborted (134) and the single replica stayed down. The panel now
// starts the same container again on its own node and says so on the timeline.
func TestRecoveryStartsExitedLiveInstance(t *testing.T) {
	for _, action := range []string{"die", "oom"} {
		t.Run(action, func(t *testing.T) {
			e := newTestEnv(t, 1)
			ra, d, inst := liveOne(t, e, "svc_rec_"+action, nil)
			e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: action, ExitCode: 134})
			waitRecovers(t, e, ra, 1)
			if ra.nodes[0] != "node1" || ra.sent[0].GetInstanceId() != inst.ID || ra.sent[0].GetContainerId() != inst.ContainerID {
				t.Fatalf("sent %v to %s", ra.sent[0], ra.nodes[0])
			}
			if ev := e.events(d.ID); !strings.Contains(ev, "Berth started it again (attempt 1 of 3)") {
				t.Fatalf("timeline:\n%s", ev)
			}
			if got := e.instances(d.ID)[0]; got.State != core.InstanceHealthy || got.Weight != inst.Weight {
				t.Fatalf("instance changed: %+v", got)
			}
		})
	}
}

// What Docker still handles (a pending restart, a restart in progress) and what the agent
// cannot act on uses up no attempt and writes nothing.
func TestRecoveryLeavesDockerRestartsAlone(t *testing.T) {
	for _, outcome := range []string{"running", "restarting", "not_found", "mismatch"} {
		t.Run(outcome, func(t *testing.T) {
			e := newTestEnv(t, 1)
			ra, d, inst := liveOne(t, e, "svc_rd_"+strings.ReplaceAll(outcome, "_", ""), nil)
			ra.outcome = outcome
			for i := 1; i <= 4; i++ {
				die(e, "node1", inst, 1)
				waitRecovers(t, e, ra, i)
			}
			if ev := e.events(d.ID); strings.Contains(ev, "Berth") {
				t.Fatalf("timeline mentions recovery:\n%s", ev)
			}
		})
	}
}

// Docker's own start within the grace cancels the attempt.
func TestRecoveryCancelledByDockerStart(t *testing.T) {
	release := make(chan struct{})
	const grace = 7*time.Hour + 13*time.Second // no other wait uses it
	e := newTestEnv(t, 1, func(c *Config) {
		c.RecoverGrace = grace
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			if d == grace {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return ctx.Err()
		}
	})
	ra, _, inst := liveOne(t, e, "svc_rc", nil)
	die(e, "node1", inst, 1)
	// A start from another node, or of another container, cancels nothing.
	e.o.OnEvent("node9", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: "ctr-other", Action: "start"})
	e.o.recoverMu.Lock()
	pending := e.o.recoveries[inst.ID] != nil && e.o.recoveries[inst.ID].cancel != nil
	e.o.recoverMu.Unlock()
	if !pending {
		t.Fatal("a foreign start cancelled the attempt")
	}
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	close(release)
	waitRecovers(t, e, ra, 0)
}

// An explicit `docker stop` of a serving instance is honoured: no recovery, one note.
func TestRecoveryHonoursDockerStop(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_rs", nil)
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop"})
	die(e, "node1", inst, 0)
	waitRecovers(t, e, ra, 0)
	if ev := e.events(d.ID); !strings.Contains(ev, "stopped outside Berth") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// Instances that are not meant to serve any more are never started again.
func TestRecoveryGates(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name string
		svc  func(*core.Service)
		prep func(t *testing.T, e *tenv, d *core.Deployment, inst core.Instance)
	}{
		{"draining", nil, func(t *testing.T, e *tenv, _ *core.Deployment, inst core.Instance) {
			if err := e.st.Org(e.org).UpdateInstanceRouting(ctx, inst.ID, core.InstanceHealthy, core.InstanceDraining, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"service deleting", nil, func(t *testing.T, e *tenv, _ *core.Deployment, inst core.Instance) {
			if err := e.st.Org(e.org).MarkServiceDeleting(ctx, inst.ServiceID); err != nil {
				t.Fatal(err)
			}
		}},
		{"paused", nil, func(t *testing.T, e *tenv, _ *core.Deployment, inst core.Instance) {
			if err := e.st.Org(e.org).SetServicePaused(ctx, inst.ServiceID, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"environment sleeping", nil, func(t *testing.T, e *tenv, _ *core.Deployment, _ core.Instance) {
			if err := e.st.Org(e.org).UpdateEnvironmentStatus(ctx, e.env, core.EnvActive, core.EnvSleeping, "", time.Time{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"deployment superseded", nil, func(t *testing.T, e *tenv, d *core.Deployment, _ core.Instance) {
			if err := e.st.Org(e.org).UpdateDeploymentStatus(ctx, d.ID, core.DeployLive, core.DeploySuperseded, "", time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"newer deployment queued", nil, func(t *testing.T, e *tenv, d *core.Deployment, _ core.Instance) {
			e.o.mu.Lock()
			e.o.held[d.ServiceID+"|"]++ // keeps the queued one from starting
			e.o.mu.Unlock()
			e.queue(d.ServiceID, nil)
		}},
		{"stateful with another instance", func(s *core.Service) {
			s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		}, func(t *testing.T, e *tenv, d *core.Deployment, inst core.Instance) {
			other := inst
			other.ID, other.ContainerID, other.State = "ins_other", "ctr-ins_other", core.InstanceStarting
			if err := e.st.Org(e.org).CreateInstance(ctx, &other); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			ra, d, inst := liveOne(t, e, "svc_g"+strings.ReplaceAll(tt.name[:4], " ", ""), tt.svc)
			tt.prep(t, e, d, inst)
			// The event itself saw a healthy instance: the gate is the re-read at fire time.
			e.o.scheduleRecovery(inst, "node1", inst.ContainerID, 0)
			waitRecovers(t, e, ra, 0)
			if tt.name == "newer deployment queued" {
				return // tried again until that deployment ended: TestEngineRestartDuringADeployment
			}
			// Neither does a restart of the container engine bring it back.
			missed(e, "node1", inst, 137)
			e.o.scheduleRecoveryOf(inst, "node1", inst.ContainerID, 0, causeEngine)
			waitRecovers(t, e, ra, 0)
		})
	}
}

// Events naming another node's instance, or another container, do nothing.
func TestRecoveryOnlyForOwnNodeAndContainer(t *testing.T) {
	e := newTestEnv(t, 2)
	ra, d, inst := liveOne(t, e, "svc_ro", nil)
	other := "node2"
	if inst.NodeID == other {
		other = "node1"
	}
	die(e, other, inst, 1)
	e.o.OnEvent(inst.NodeID, &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: "ctr-stray", Action: "die", ExitCode: 1})
	waitRecovers(t, e, ra, 0)
	if ev := e.events(d.ID); strings.Contains(ev, "exited with code") {
		t.Fatalf("foreign events reached the timeline:\n%s", ev)
	}
}

// A crash loop is bounded: three starts within the window, then one note and no more.
func TestRecoveryBudget(t *testing.T) {
	now := time.Date(2026, 11, 1, 16, 49, 0, 0, time.UTC)
	var clock sync.Mutex
	e := newTestEnv(t, 1, func(c *Config) {
		c.Now = func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
	})
	ra, d, inst := liveOne(t, e, "svc_rb", nil)
	if got := e.o.recoveryDelay(inst.ID); got != 30*time.Second {
		t.Fatalf("first delay %s", got)
	}
	for i := 1; i <= 3; i++ {
		die(e, "node1", inst, 134)
		waitRecovers(t, e, ra, i)
		clock.Lock()
		now = now.Add(time.Minute)
		clock.Unlock()
	}
	// 30 s × 4³ = 32 min would outlast the 30 min window; the wait is capped at a quarter of it.
	if got := e.o.recoveryDelay(inst.ID); got != 30*time.Minute/4 {
		t.Fatalf("delay after 3 attempts %s, want 7m30s", got)
	}
	die(e, "node1", inst, 134)
	die(e, "node1", inst, 134)
	waitRecovers(t, e, ra, 3)
	ev := e.events(d.ID)
	if n := strings.Count(ev, "automatic recovery stopped after 3 attempts"); n != 1 {
		t.Fatalf("%d budget notes:\n%s", n, ev)
	}
	// A spent budget must not leave the instance looking healthy.
	if got := e.instances(d.ID)[0]; got.State != core.InstanceHealthy || !strings.Contains(got.HealthReason, "restarts stopped after 3 attempts") {
		t.Fatalf("exhausted instance shows no reason: %+v", got)
	}
	// The budget stays spent for this instance even after the window passes.
	clock.Lock()
	now = now.Add(time.Hour)
	clock.Unlock()
	die(e, "node1", inst, 134)
	waitRecovers(t, e, ra, 3)
}

// A start the agent could not make counts as an attempt and is retried; a command that never
// reached the agent (older agent, node away) does not count.
func TestRecoveryStartFailureAndUndelivered(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_rf", nil)
	ra.fail = "start container: port is already allocated"
	die(e, "node1", inst, 1)
	waitRecovers(t, e, ra, 3) // the failure re-arms itself until the budget is spent
	ev := e.events(d.ID)
	if strings.Count(ev, "could not start it again") != 3 || !strings.Contains(ev, "automatic recovery stopped") {
		t.Fatalf("timeline:\n%s", ev)
	}

	e2 := newTestEnv(t, 1)
	ra2, d2, inst2 := liveOne(t, e2, "svc_ru", nil)
	ra2.err = errors.New("container recovery refused: upgrade this node agent to support it")
	for i := 1; i <= 5; i++ {
		die(e2, "node1", inst2, 1)
		waitRecovers(t, e2, ra2, i)
	}
	if ev := e2.events(d2.ID); strings.Contains(ev, "Berth") || strings.Contains(ev, "automatic recovery") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// A node that reconnects with an exited container of a serving instance gets it started; an
// exited container of a draining one is left to the leftover sweep.
func TestRecoveryFromHello(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_rh", nil)
	n, _ := e.st.System().Node(t.Context(), "node1")
	hello := &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
		{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "exited", BackendAddr: inst.BackendAddr},
	}}
	e.o.OnHello(t.Context(), *n, hello)
	waitRecovers(t, e, ra, 1)
	if ev := e.events(d.ID); !strings.Contains(ev, "Berth started it again") {
		t.Fatalf("timeline:\n%s", ev)
	}

	if err := e.st.Org(e.org).UpdateInstanceRouting(t.Context(), inst.ID, core.InstanceHealthy, core.InstanceDraining, 0); err != nil {
		t.Fatal(err)
	}
	e.o.OnHello(t.Context(), *n, hello)
	waitRecovers(t, e, ra, 1)
}

// Disabled by a negative grace: nothing is ever sent.
func TestRecoveryDisabled(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.RecoverGrace = -1 })
	ra, _, inst := liveOne(t, e, "svc_rx", nil)
	die(e, "node1", inst, 134)
	waitRecovers(t, e, ra, 0)
}

// A container the panel stopped to close an external port whose allowlist could not be
// written is never started again, even when its stop event was lost and a Hello reports it.
func TestRecoveryKeepsAllowlistClosureStopped(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, _, inst := liveOne(t, e, "svc_ra", nil)
	keepStopped := false
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetExternalAllowlist() != nil {
			return nil, errors.New("iptables: permission denied"), true
		}
		if s := m.GetStop(); s != nil {
			keepStopped = s.GetKeepStopped()
		}
		return ra.hook(node, m)
	})
	if err := e.o.SetExternalAllowlist(t.Context(), e.org, inst.ID, 15432, 5432, []string{"203.0.113.0/24"}, false); err == nil {
		t.Fatal("allowlist failure not reported")
	}
	// The agent keeps it for a restarted panel, which has forgotten.
	if !keepStopped {
		t.Fatal("the agent was not told to keep the container stopped")
	}
	n, _ := e.st.System().Node(t.Context(), "node1")
	e.o.OnHello(t.Context(), *n, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
		{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "exited", BackendAddr: inst.BackendAddr},
	}})
	waitRecovers(t, e, ra, 0)
}
