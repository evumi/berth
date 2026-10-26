package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// StopEnvironment while a rolling deployment is mid-batch: the deployment's failure handling
// (route revert) must not put old instances back after the stop took them down.
func TestStopEnvironmentWaitsForRunningDeployment(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_s", func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 2 })
	d1 := e.queue("svc_s", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	var runs atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil && runs.Add(1) == 2 {
			close(entered)
			<-release // an agent that answers a little after the cancel
			return nil, errors.New("cancelled"), true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_s", nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no second run")
	}
	go func() { time.Sleep(50 * time.Millisecond); close(release) }()
	if err := e.o.StopEnvironment(context.Background(), e.org, e.env); err != nil {
		t.Fatal(err)
	}
	if st := e.dep(d2.ID).Status; st != core.DeployFailed {
		t.Fatalf("StopEnvironment returned before the deployment finished: %s", st)
	}
	e.settle()
	if r := e.routed("svc_s"); len(r) > 0 {
		for _, d := range []string{d1.ID, d2.ID} {
			for _, i := range e.instances(d) {
				t.Logf("%s %s state=%s weight=%d", d, i.ID, i.State, i.Weight)
			}
		}
		t.Fatalf("instances routed after the environment was stopped: %v", r)
	}
}

// While a stop is in progress no new deployment of that service starts.
func TestStopServiceHoldsQueue(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_h", nil)
	e.o.mu.Lock()
	e.o.held["svc_h|"]++
	e.o.mu.Unlock()
	d := e.queue("svc_h", nil)
	time.Sleep(80 * time.Millisecond)
	if st := e.dep(d.ID).Status; st != core.DeployQueued {
		t.Fatalf("deployment started during a stop: %s", st)
	}
	e.o.mu.Lock()
	delete(e.o.held, "svc_h|")
	e.o.mu.Unlock()
	e.o.Kick()
	e.wait(d.ID, core.DeployLive)
}

// A crash while old instances drain (after the deployment is live) must not leak them: the
// journal entry stays until the drain is done, so the next start stops them.
func TestCrashDuringDrainStopsOldOnRestart(t *testing.T) {
	for _, lostJournal := range []bool{false, true} {
		t.Run(map[bool]string{false: "journal", true: "sweep"}[lostJournal], func(t *testing.T) {
			block := make(chan struct{})
			e := newTestEnv(t, 1, func(c *Config) {
				c.Sleep = func(ctx context.Context, d time.Duration) error {
					if d > 0 {
						<-block // the process dies during the drain
					}
					return nil
				}
			})
			e.service("svc_d", func(s *core.Service) { s.DrainSecs = 30 })
			d1 := e.queue("svc_d", nil)
			e.wait(d1.ID, core.DeployLive)
			d2 := e.queue("svc_d", nil)
			e.wait(d2.ID, core.DeployLive)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				e.o.mu.Lock()
				n := len(e.o.active)
				e.o.mu.Unlock()
				if n == 0 {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if e.instances(d1.ID)[0].State != core.InstanceDraining {
				t.Fatalf("old = %+v", e.instances(d1.ID)[0])
			}
			b, _ := os.ReadFile(filepath.Join(e.dir, "deploy-journal.json"))
			if !strings.Contains(string(b), d2.ID) {
				t.Fatalf("journal dropped the deployment while its drain runs: %s", b)
			}
			if lostJournal {
				_ = os.Remove(filepath.Join(e.dir, "deploy-journal.json"))
			}
			// Abandon the first orchestrator (crash); at the end let its goroutines finish before
			// the temp dir goes away.
			oldCancel, oldDone := e.cancel, e.done
			e.cancel = nil
			t.Cleanup(func() { close(block); oldCancel(); <-oldDone })
			sched := scheduler.New(e.st.System(), nil)
			router := routing.NewRefresher(e.st, e.agents, sched, e.secrets, routing.Options{}, nil)
			o2, err := New(Config{DataDir: e.dir, PollInterval: 20 * time.Millisecond}, Deps{Store: e.st, Agents: e.agents, Placer: sched, Router: router, Secrets: e.secrets})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = o2.Run(ctx); close(done) }()
			defer func() { cancel(); <-done }()
			deadline = time.Now().Add(5 * time.Second)
			for e.instances(d1.ID)[0].State == core.InstanceDraining && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			old := e.instances(d1.ID)[0]
			if old.State != core.InstanceStopped {
				t.Fatalf("old instance leaked after a crash during drain: %+v", old)
			}
			if e.routed("svc_d")[d2.ID] != 1 {
				t.Fatalf("routed = %v", e.routed("svc_d"))
			}
		})
	}
}

// Agent Hello sweeps leftovers on that node: a draining instance of a superseded deployment
// that nothing drains is stopped, after the routes were pushed.
func TestHelloSweepsLeftovers(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_l", nil)
	d1 := e.queue("svc_l", nil)
	e.wait(d1.ID, core.DeployLive)
	d2 := e.queue("svc_l", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	os_ := e.st.Org(e.org)
	left := e.instances(d1.ID)[0]
	left.State, left.Weight, left.ContainerID = core.InstanceDraining, 0, "ctr-left"
	_ = os_.UpdateInstance(ctx, &left)
	e.agents.reset()
	n, _ := e.st.System().Node(ctx, "node1")
	e.o.OnHello(ctx, *n, &agentpb.Hello{NodeId: "node1"})
	if got := e.instances(d1.ID)[0]; got.State != core.InstanceStopped {
		t.Fatalf("leftover = %+v", got)
	}
	k := strings.Join(e.agents.kinds(), ",")
	if !strings.HasPrefix(k, "routes,") || !strings.Contains(k, "stop") {
		t.Fatalf("commands = %s", k)
	}
	if got := e.instances(d2.ID)[0]; got.State != core.InstanceHealthy || got.Weight != 100 {
		t.Fatalf("live instance touched: %+v", got)
	}
}

// Recreate destroys the old version before the new one is healthy, so from then on the
// deployment cannot be cancelled (a cancel could not give the old version back).
func TestRecreateNotCancellableAfterOldStopped(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", func(s *core.Service) {
		s.Stateful = true
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	inHealth := make(chan struct{}, 1)
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			select {
			case inHealth <- struct{}{}:
			default:
			}
			<-release
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_db", nil)
	<-inHealth
	if st := e.dep(d2.ID).Status; st != core.DeploySwitching {
		t.Fatalf("status while the new version starts = %s, want switching", st)
	}
	if e.instances(d1.ID)[0].State != core.InstanceStopped {
		t.Fatal("old version not stopped first")
	}
	// What the API's cancel does: a CAS from a pre-switching state. It must not apply.
	for _, from := range []core.DeployStatus{core.DeployStarting, core.DeployHealthy} {
		if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d2.ID, from, core.DeployCancelled, "", time.Now()); err == nil {
			t.Fatalf("cancel from %s succeeded after the old version was stopped", from)
		}
	}
	close(release)
	e.wait(d2.ID, core.DeployLive)
	if !strings.Contains(e.events(d2.ID), "can no longer be cancelled") {
		t.Fatal(e.events(d2.ID))
	}
}

// A recreate failing after the old version is gone says so instead of "old version untouched".
func TestRecreateFailureAfterStopSaysSo(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", func(s *core.Service) { s.Stateful = true })
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "no space left"}, nil, true
		}
		return nil, nil, false
	})
	f := e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
	if !strings.Contains(f.Error, "previous version was already stopped") {
		t.Fatalf("error = %q", f.Error)
	}
}

// A second canary replaces the first canary; the stable version keeps 100-canary.
func TestSecondCanaryReplacesFirst(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_c", func(s *core.Service) { s.Strategy = core.StrategyCanary; s.Canary = 20; s.Replicas = 2 })
	d1 := e.queue("svc_c", nil)
	e.wait(d1.ID, core.DeployLive)
	d2 := e.queue("svc_c", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	d3 := e.queue("svc_c", nil)
	e.wait(d3.ID, core.DeployLive)
	e.settle()
	for _, i := range e.instances(d1.ID) {
		if i.Weight != 80 || i.State != core.InstanceHealthy {
			t.Fatalf("stable %+v", i)
		}
	}
	for _, i := range e.instances(d2.ID) {
		if i.State != core.InstanceStopped {
			t.Fatalf("first canary not replaced: %+v", i)
		}
	}
	for _, i := range e.instances(d3.ID) {
		if i.Weight != 20 {
			t.Fatalf("new canary %+v", i)
		}
	}
	if e.dep(d1.ID).Status != core.DeployLive || e.dep(d2.ID).Status != core.DeploySuperseded {
		t.Fatalf("statuses %s %s", e.dep(d1.ID).Status, e.dep(d2.ID).Status)
	}
}

// A move off a node rebuilds a local image from the live commit, not the branch head.
func TestKeepImageLocalRebuildPinsCommit(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.stop()
	e.service("svc_k", nil)
	os_ := e.st.Org(e.org)
	live := &core.Deployment{ID: "dep_live", ProjectID: e.proj, ServiceID: "svc_k", EnvironmentID: e.env, Status: core.DeployLive,
		Image: "berth/svc_k:dep_live", CommitSHA: "abc1234def", CommitMessage: "m", CreatedAt: time.Now()}
	_ = os_.CreateDeployment(ctx, live)
	d := &core.Deployment{ServiceID: "svc_k", EnvironmentID: e.env}
	e.o.keepImage(ctx, os_, d)
	if d.Image != "" || d.CommitSHA != "abc1234def" {
		t.Fatalf("move deployment = image %q commit %q", d.Image, d.CommitSHA)
	}
}
