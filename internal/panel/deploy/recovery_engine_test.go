package deploy

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// missed is the agent's report of a container it found exited once its engine was back.
func missed(e *tenv, node string, inst core.Instance, code int32) {
	e.o.OnEvent(node, &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "die", ExitCode: code, Missed: true})
}

func helloWith(t *testing.T, e *tenv, c *agentpb.RunningContainer) {
	t.Helper()
	n, err := e.st.System().Node(t.Context(), "node1")
	if err != nil {
		t.Fatal(err)
	}
	e.o.OnHello(t.Context(), *n, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{c}})
}

func exitedContainer(inst core.Instance, byOperator bool) *agentpb.RunningContainer {
	return &agentpb.RunningContainer{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "exited", BackendAddr: inst.BackendAddr, StoppedOutside: byOperator}
}

func TestEngineRestartStartsInstancesAgain(t *testing.T) {
	for _, tt := range []struct {
		name string
		code int32
		svc  func(*core.Service)
	}{
		{"clean restart", 0, nil},
		{"killed, with a health check", 137, func(s *core.Service) { s.Health.Path = "/healthz" }},
		{"killed, without a port", 137, func(s *core.Service) { s.Kind, s.Port, s.Public = core.ServiceBackground, 0, false }},
		{"with a volume", 137, func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var waited atomic.Int64
			e := newTestEnv(t, 1, func(c *Config) {
				c.RecoverGrace = 7 * time.Hour
				c.Sleep = func(ctx context.Context, d time.Duration) error {
					if d >= cleanExitDelay && d != c.PollInterval {
						waited.Store(max(waited.Load(), int64(d)))
					}
					return ctx.Err()
				}
			})
			ra, d, inst := liveOne(t, e, "svc_en", tt.svc)
			waited.Store(0)
			missed(e, "node1", inst, tt.code)
			waitRecovers(t, e, ra, 1)
			if w := time.Duration(waited.Load()); w != 0 {
				t.Errorf("waited %s first", w)
			}
			if ra.sent[0].GetContainerId() != inst.ContainerID || ra.nodes[0] != "node1" {
				t.Errorf("sent %v to %s", ra.sent[0], ra.nodes[0])
			}
			ev := e.events(d.ID)
			if !strings.Contains(ev, "after the container engine on its node came back") || strings.Contains(ev, "exited with") || strings.Contains(ev, "attempt") {
				t.Errorf("timeline:\n%s", ev)
			}
			if got := e.instances(d.ID)[0]; got.State != core.InstanceHealthy || got.Weight != inst.Weight || got.HealthReason != "" {
				t.Errorf("instance changed: %+v", got)
			}
		})
	}
}

// Restarts of the engine leave the budget for crashes alone, but have a limit of their own.
func TestEngineRestartsDoNotSpendTheCrashBudget(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_eb", nil)
	for i := 1; i <= 3; i++ {
		missed(e, "node1", inst, 137)
		waitRecovers(t, e, ra, i)
	}
	if got, want := e.o.recoveryDelay(inst.ID), e.o.cfg.RecoverGrace; got != want {
		t.Errorf("the next crash waits %s, want %s", got, want)
	}
	for i := 4; i <= 6; i++ { // all three attempts are left
		die(e, "node1", inst, 134)
		waitRecovers(t, e, ra, i)
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "(attempt 3 of 3)") || strings.Contains(ev, "recovery stopped") {
		t.Errorf("timeline:\n%s", ev)
	}

	// A container that brings its engine down each time it starts.
	e = newTestEnv(t, 1)
	ra, d, inst = liveOne(t, e, "svc_el", nil)
	for i := 1; i <= 8; i++ {
		missed(e, "node1", inst, 137)
		waitRecovers(t, e, ra, min(i, 6))
	}
	if ev := e.events(d.ID); strings.Count(ev, "automatic recovery stopped after 3 attempts") != 1 {
		t.Errorf("timeline:\n%s", ev)
	}
}

// The agent reports a container again each time it follows the engine again, and a reconnect of
// the agent names it too. One start is made at a time, and a container that runs is left alone.
func TestEngineRestartReportedTwiceStartsOnce(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_e2", nil)
	inFlight, release := make(chan struct{}, 8), make(chan struct{})
	var now, most atomic.Int32
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRecoverContainer() == nil {
			return nil, nil, false
		}
		most.Store(max(most.Load(), now.Add(1)))
		defer now.Add(-1)
		inFlight <- struct{}{}
		<-release
		res, err, ok := ra.hook(node, m)
		ra.mu.Lock()
		ra.outcome = "running" // what the agent answers from now on
		ra.mu.Unlock()
		return res, err, ok
	})
	missed(e, "node1", inst, 0)
	<-inFlight
	missed(e, "node1", inst, 0)
	helloWith(t, e, exitedContainer(inst, false))
	close(release)
	e.o.bg.Wait()
	if most.Load() != 1 {
		t.Errorf("%d starts at the same time", most.Load())
	}
	if ev := e.events(d.ID); strings.Count(ev, "started it again") != 1 {
		t.Errorf("timeline:\n%s", ev)
	}
}

// An instance an operator stopped stays down across restarts of the engine, the agent and the
// panel, says so once, and is looked after again once somebody starts it.
func TestOperatorStopOutlivesEngineAndPanel(t *testing.T) {
	const note = "was stopped outside Berth"
	// The restart after a clean exit really waits, as in production, so the stop that follows the
	// exit finds it pending and cancels it.
	e := newTestEnv(t, 1, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			if d == cleanExitDelay {
				<-ctx.Done()
			}
			return ctx.Err()
		}
	})
	ra, d, inst := liveOne(t, e, "svc_eo", nil)
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "die"})
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "stop"})
	waitRecovers(t, e, ra, 0)
	// An older agent does not know who stopped it; this panel saw the stop.
	missed(e, "node1", inst, 0)
	helloWith(t, e, exitedContainer(inst, false))
	waitRecovers(t, e, ra, 0)

	e.stop()
	e.start(e.opts...)
	for range 2 {
		helloWith(t, e, exitedContainer(inst, true))
	}
	missed(e, "node1", inst, 0)
	waitRecovers(t, e, ra, 0)
	if ev := e.events(d.ID); strings.Count(ev, note) != 1 {
		t.Errorf("timeline:\n%s", ev)
	}
	if got := e.instances(d.ID)[0]; got.HealthReason != stoppedOutsideReason {
		t.Errorf("health reason %q", got.HealthReason)
	}

	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	if got := e.instances(d.ID)[0]; got.HealthReason != "" {
		t.Errorf("health reason after the start %q", got.HealthReason)
	}
	missed(e, "node1", inst, 137)
	waitRecovers(t, e, ra, 1)
}

// A panel that restarted, or lost the stop event, may still ask: the agent refuses.
func TestAgentRefusesToStartWhatAnOperatorStopped(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_er", nil)
	ra.outcome = "stopped_outside"
	die(e, "node1", inst, 1)
	waitRecovers(t, e, ra, 1)
	die(e, "node1", inst, 1)
	missed(e, "node1", inst, 1)
	waitRecovers(t, e, ra, 1)
	if ev := e.events(d.ID); strings.Count(ev, "was stopped outside Berth") != 1 || strings.Contains(ev, "attempt") {
		t.Errorf("timeline:\n%s", ev)
	}
	if got, want := e.o.recoveryDelay(inst.ID), e.o.cfg.RecoverGrace; got != want {
		t.Errorf("the refusal cost an attempt: next delay %s", got)
	}
}

// A deployment in progress keeps the old instance down. When it fails, the old instance is still
// the one to serve and is started; when it goes live, the old one is not.
func TestEngineRestartDuringADeployment(t *testing.T) {
	for _, tt := range []struct {
		name string
		end  func(t *testing.T, e *tenv, d *core.Deployment, inst core.Instance)
		want int
	}{
		{"deployment fails", func(t *testing.T, e *tenv, d *core.Deployment, _ core.Instance) {
			if err := e.st.Org(e.org).UpdateDeploymentStatus(t.Context(), d.ID, core.DeployQueued, core.DeployFailed, "build failed", time.Now()); err != nil {
				t.Fatal(err)
			}
		}, 1},
		{"deployment retires the instance", func(t *testing.T, e *tenv, _ *core.Deployment, inst core.Instance) {
			if err := e.st.Org(e.org).UpdateInstanceRouting(t.Context(), inst.ID, core.InstanceHealthy, core.InstanceDraining, 0); err != nil {
				t.Fatal(err)
			}
		}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const grace = 7*time.Hour + 13*time.Second // no other wait uses it
			waiting, again := make(chan struct{}), make(chan struct{})
			e := newTestEnv(t, 1, func(c *Config) {
				c.RecoverGrace = grace
				c.Sleep = func(ctx context.Context, d time.Duration) error {
					if d != grace {
						return ctx.Err()
					}
					select {
					case waiting <- struct{}{}:
					case <-ctx.Done():
						return ctx.Err()
					}
					select {
					case <-again:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			})
			ra, _, inst := liveOne(t, e, "svc_ed", nil)
			hold := func(n int) { e.o.mu.Lock(); e.o.held["svc_ed|"] += n; e.o.mu.Unlock() }
			hold(1) // keeps the queued deployment from starting
			d2 := e.queue("svc_ed", nil)
			missed(e, "node1", inst, 137)
			<-waiting
			again <- struct{}{}
			<-waiting // still in progress: it waits once more
			if ra.count() != 0 {
				t.Fatal("started during the deployment")
			}
			tt.end(t, e, d2, inst)
			if tt.want > 0 {
				hold(-1)
			}
			again <- struct{}{}
			waitRecovers(t, e, ra, tt.want)
		})
	}
}

// The start after an engine restart fails, or does not reach the agent.
func TestEngineRestartStartFails(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_ef", nil)
	ra.fail = "driver failed programming external connectivity"
	missed(e, "node1", inst, 137)
	// One start for the engine, then the bounded attempts of any failed start.
	waitRecovers(t, e, ra, 4)
	ev := e.events(d.ID)
	if !strings.Contains(ev, "restart after the container engine came back") || !strings.Contains(ev, "attempt 3 of 3") {
		t.Errorf("timeline:\n%s", ev)
	}

	e = newTestEnv(t, 1)
	ra, d, inst = liveOne(t, e, "svc_eu", nil)
	ra.err = errors.New("agent not connected")
	missed(e, "node1", inst, 137)
	waitRecovers(t, e, ra, 1)
	if ev := e.events(d.ID); strings.Contains(ev, "Berth") {
		t.Errorf("timeline:\n%s", ev)
	}
}

// Databases the panel promotes replicas of are redeployed once for the node's whole report,
// after their proxies were started in place. Members an operator stopped stay down.
func TestEngineRestartOfReplicatedDatabase(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		e := newTestEnv(t, 2)
		redisCluster(e, "svc_edb", 2)
		e.wait(e.queue("svc_edb", nil).ID, core.DeployLive)
		e.settle()
		ra := &recoverAgent{outcome: "started"}
		e.agents.setHook(ra.hook)
		e.o.mu.Lock()
		e.o.held["svc_edb|"]++ // keep the queued redeploy from running in this test
		e.o.mu.Unlock()
		live := e.live("svc_edb")
		member := live[1][0]
		if stopped {
			e.o.OnEvent(member.NodeID, &agentpb.ContainerEvent{InstanceId: member.ID, ContainerId: member.ContainerID, Action: "stop"})
		}
		var proxies []string
		missed(e, member.NodeID, member, 137)
		for _, p := range live[databases.ProxyMember] {
			if p.NodeID == member.NodeID {
				proxies = append(proxies, p.ID)
				missed(e, p.NodeID, p, 137)
			}
		}
		missed(e, member.NodeID, member, 137)
		waitRecovers(t, e, ra, len(proxies))
		if len(proxies) == 0 || ra.sent[0].GetInstanceId() != proxies[0] {
			t.Errorf("started %v, want the proxies %v", ra.sent, proxies)
		}
		ds, err := e.st.Org(e.org).Deployments(t.Context(), "svc_edb", e.env, 20)
		if err != nil {
			t.Fatal(err)
		}
		queued, want := 0, 1
		for _, d := range ds {
			if d.Status == core.DeployQueued {
				queued++
			}
		}
		if stopped {
			want = 0
		}
		if queued != want {
			t.Errorf("stopped=%v: %d redeploys queued, want %d", stopped, queued, want)
		}
	}
}

// A database with one member and its proxy are both started in place, on the member's volume.
func TestEngineRestartOfOneMemberDatabase(t *testing.T) {
	e := newTestEnv(t, 1)
	pgCluster(e, "svc_ep", 1)
	e.wait(e.queue("svc_ep", nil).ID, core.DeployLive)
	e.settle()
	ra := &recoverAgent{outcome: "started"}
	e.agents.setHook(ra.hook)
	live := e.live("svc_ep")
	missed(e, "node1", live[0][0], 137)
	missed(e, "node1", live[databases.ProxyMember][0], 137)
	waitRecovers(t, e, ra, 2)
}
