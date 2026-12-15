package deploy

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// A service container that exits with code 0 is not restarted by the engine's on-failure
// policy (Hoppscotch exits after saving settings): the panel starts it again after a short
// wait, and the first attempt does not use the engine's 30 s grace.
func TestCleanExitIsRestartedAfterAShortWait(t *testing.T) {
	var mu sync.Mutex
	var waits []time.Duration
	e := newTestEnv(t, 1, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			waits = append(waits, d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	ra, d, inst := liveOne(t, e, "svc_clean", nil)
	die(e, "node1", inst, 0)
	waitRecovers(t, e, ra, 1)
	die(e, "node1", inst, 0)
	waitRecovers(t, e, ra, 2)
	mu.Lock()
	got := append([]time.Duration(nil), waits...)
	mu.Unlock()
	if len(got) < 2 || got[len(got)-2] != cleanExitDelay || got[len(got)-1] <= cleanExitDelay {
		t.Fatalf("waits %v: want the short wait first, then the normal backoff", got)
	}
	ev := e.events(d.ID)
	if !strings.Contains(ev, "exited with code 0") || !strings.Contains(ev, "Berth started it again (attempt 1 of 3)") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// A crash loop writes a handful of exit lines, one note that the rest is suppressed, and the
// same lines as platform lines in the runtime log history; an oom event and the die event of
// the same kill are one line.
func TestExitEventsAreRateLimitedAndReachTheLog(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_loop", nil)
	ra.outcome = "running" // nothing to start: only the events are under test
	inst.Resources = &core.Resources{MemoryMB: 256}
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "oom"})
	die(e, "node1", inst, 137) // the same kill: no second line
	for range 10 {
		die(e, "node1", inst, 1)
	}
	e.o.bg.Wait()
	ev := e.events(d.ID)
	if n := strings.Count(ev, "exited with code 1"); n != exitEventBurst-1 {
		t.Fatalf("%d exit lines, want %d:\n%s", n, exitEventBurst-1, ev)
	}
	if strings.Count(ev, "code 137") != 0 || strings.Count(ev, "out of memory") != 1 {
		t.Fatalf("oom and its die event should be one line:\n%s", ev)
	}
	if n := strings.Count(ev, "keeps exiting: further exits are not recorded"); n != 1 {
		t.Fatalf("%d suppression notes:\n%s", n, ev)
	}
	lines, err := e.st.Org(e.org).RuntimeLogs(context.Background(), store.RuntimeLogFilter{ServiceID: inst.ServiceID, EnvironmentID: inst.EnvironmentID, Asc: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	platform := 0
	for _, l := range lines {
		if l.System && strings.HasPrefix(l.Line, "[berth] ") {
			platform++
		}
	}
	if platform != exitEventBurst+1 {
		t.Fatalf("%d platform lines, want %d: %+v", platform, exitEventBurst+1, lines)
	}
}

// The start-up check asks the agent to start a container that exits with code 0 again.
func TestStartupHealthAsksToRestartExitedContainers(t *testing.T) {
	e := newTestEnv(t, 1)
	var mu sync.Mutex
	var seen []bool
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if h := m.GetHealth(); h != nil {
			mu.Lock()
			seen = append(seen, h.GetRestartExited())
			mu.Unlock()
		}
		return nil, nil, false
	})
	e.service("svc_startup", nil)
	d := e.queue("svc_startup", nil)
	e.wait(d.ID, core.DeployLive)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 || !seen[0] {
		t.Fatalf("CheckHealth.restart_exited not set: %v", seen)
	}
}

// With no earlier version serving, a deployment is not live while an ingress node has not
// shown its routes (the entry would still answer the not-ready page); once it confirms, or the
// confirm timeout passes, it is.
func TestFirstDeploymentWaitsForIngressConfirmation(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = 3 * time.Second; c.RouteRetry = 10 * time.Millisecond })
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	e.service("svc_first", nil)
	d := e.queue("svc_first", nil)
	waitEvent(t, e, d.ID, "Continuing; the previous version keeps running")
	time.Sleep(150 * time.Millisecond)
	if st := e.dep(d.ID).Status; st == core.DeployLive {
		t.Fatalf("live before any ingress node showed the routes: %s", st)
	}
	e.agents.mu.Lock()
	e.agents.unconfirmed = false
	e.agents.mu.Unlock()
	e.wait(d.ID, core.DeployLive)
	if ev := e.events(d.ID); !strings.Contains(ev, "Ingress nodes confirmed the new routes.") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

func TestFirstDeploymentGoesLiveAfterConfirmTimeout(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = 80 * time.Millisecond; c.RouteRetry = 10 * time.Millisecond })
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	e.service("svc_first2", nil)
	d := e.queue("svc_first2", nil)
	e.wait(d.ID, core.DeployLive)
	if ev := e.events(d.ID); !strings.Contains(ev, "marked live anyway") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// A running service that exits with code 0 asks to be restarted (Hoppscotch after a settings
// change): every such restart comes after the short wait and none counts against the budget,
// so more restarts than the budget allows still happen within one window.
func TestCleanExitOfARunningServiceDoesNotSpendTheBudget(t *testing.T) {
	var offset atomic.Int64
	var mu sync.Mutex
	var waits []time.Duration
	e := newTestEnv(t, 1, func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			waits = append(waits, d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	ra, d, inst := liveOne(t, e, "svc_restarts", nil)
	runs := e.o.cfg.RecoverMaxAttempts + 2
	for n := 1; n <= runs; n++ {
		e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
		offset.Add(int64(2 * time.Minute)) // ran for two minutes, then exited cleanly
		die(e, "node1", inst, 0)
		waitRecovers(t, e, ra, n)
	}
	mu.Lock()
	got := append([]time.Duration(nil), waits...)
	mu.Unlock()
	for _, w := range got {
		if w != cleanExitDelay {
			t.Fatalf("waits %v: every clean restart comes after %s", got, cleanExitDelay)
		}
	}
	ev := e.events(d.ID)
	if n := strings.Count(ev, "does not count against the restart limit"); n != runs {
		t.Fatalf("%d clean-restart lines, want %d:\n%s", n, runs, ev)
	}
	if strings.Contains(ev, "recovery stopped") || strings.Contains(ev, "attempt ") {
		t.Fatalf("a clean restart spent the budget:\n%s", ev)
	}
	// A clean exit right after a start is a start-up loop: it counts like a crash.
	e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: "start"})
	die(e, "node1", inst, 0)
	waitRecovers(t, e, ra, runs+1)
	if ev := e.events(d.ID); !strings.Contains(ev, "Berth started it again (attempt 1 of 3)") {
		t.Fatalf("a quick clean exit was not counted:\n%s", ev)
	}
}

// Once the budget is spent the instance keeps saying so: the runtime checks that follow do not
// replace it with a plainer "not running".
func TestSpentBudgetReasonStays(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	})
	ra, d, inst := liveOne(t, e, "svc_spent", nil)
	for n := 1; n <= e.o.cfg.RecoverMaxAttempts; n++ {
		die(e, "node1", inst, 1)
		waitRecovers(t, e, ra, n)
	}
	die(e, "node1", inst, 1) // the budget is spent: no command, the reason says so
	e.o.bg.Wait()
	spent := e.instances(d.ID)[0].HealthReason
	if !strings.Contains(spent, "automatic restarts stopped") {
		t.Fatalf("reason after the budget ran out: %q", spent)
	}
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRecoverContainer() == nil {
			return nil, nil, false
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: "exited"}}}, nil, true
	})
	cur := e.instances(d.ID)[0]
	e.o.checkRuntimeHealth(context.Background(), cur)
	e.o.bg.Wait()
	if got := e.instances(d.ID)[0].HealthReason; got != spent {
		t.Fatalf("a runtime check replaced the reason %q with %q", spent, got)
	}
}

// A container that crashes again after every restart spends its budget within the window. The
// backoff once grew past the window (32 min after three attempts), so every earlier attempt
// aged out before the next one was counted and the loop was restarted forever.
func TestCrashLoopSpendsTheBudget(t *testing.T) {
	var offset atomic.Int64
	e := newTestEnv(t, 1, func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			offset.Add(int64(d)) // the wait really passes
			return ctx.Err()
		}
	})
	ra, d, inst := liveOne(t, e, "svc_crashloop", nil)
	for n := 1; n <= e.o.cfg.RecoverMaxAttempts; n++ {
		die(e, "node1", inst, 1)
		waitRecovers(t, e, ra, n)
	}
	die(e, "node1", inst, 1)
	e.o.bg.Wait()
	if got := ra.count(); got != e.o.cfg.RecoverMaxAttempts {
		t.Fatalf("%d restarts, want the budget of %d", got, e.o.cfg.RecoverMaxAttempts)
	}
	if reason := e.instances(d.ID)[0].HealthReason; !strings.Contains(reason, "automatic restarts stopped") {
		t.Fatalf("reason %q: the budget was not reported as spent", reason)
	}
}

func TestSlotsWaitText(t *testing.T) {
	if got := slotsWaitText(4, 0, 4); !strings.Contains(got, "4 deployments are running and the panel runs at most 4") {
		t.Fatal(got)
	}
	got := slotsWaitText(8, 4, 4)
	if !strings.Contains(got, "4 deployments and 4 health checks or restarts are running") || strings.Contains(got, "8") {
		t.Fatalf("counts health checks as deployments: %s", got)
	}
}

// Concurrent OnEvent goroutines can deliver die(137) right before oom for the same kill:
// decideExit deduplicates in both orders without suppressing a subsequent real kill.
func TestDecideExitDeduplicatesDie137BeforeOOM(t *testing.T) {
	var nowNS atomic.Int64
	nowNS.Store(time.Unix(1000, 0).UnixNano())
	e := newTestEnv(t, 1, func(c *Config) { c.Now = func() time.Time { return time.Unix(0, nowNS.Load()) } })
	if got := e.o.decideExit("ins_1", "die", 137); got != exitRecord {
		t.Fatalf("first die(137): got=%v, want exitRecord", got)
	}
	nowNS.Add(int64(time.Second))
	if got := e.o.decideExit("ins_1", "oom", 0); got != exitSkip {
		t.Fatalf("oom right after die(137): got=%v, want exitSkip", got)
	}
	// A second kill 1s later is a new kill (the earlier pairing consumed lastDie137).
	nowNS.Add(int64(time.Second))
	if got := e.o.decideExit("ins_1", "oom", 0); got != exitRecord {
		t.Fatalf("second oom kill: got=%v, want exitRecord", got)
	}
	nowNS.Add(int64(time.Second))
	if got := e.o.decideExit("ins_1", "die", 137); got != exitSkip {
		t.Fatalf("die(137) right after second oom: got=%v, want exitSkip", got)
	}
}
