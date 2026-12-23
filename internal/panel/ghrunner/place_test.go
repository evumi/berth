package ghrunner_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/machines"
)

// slowMachines holds the first VM request until the test lets it through.
type slowMachines struct {
	ghrunner.MachineAcquirer
	calls   atomic.Int32
	entered chan struct{}
	proceed chan struct{}
}

func (s *slowMachines) Acquire(ctx context.Context, req machines.AcquireRequest) (*machines.AcquireResult, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.proceed
	}
	return s.MachineAcquirer.Acquire(ctx, req)
}

func newSlowEnv(t *testing.T) (*vmEnv, *slowMachines, func()) {
	t.Helper()
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	slow := &slowMachines{MachineAcquirer: e.mm, entered: make(chan struct{}), proceed: make(chan struct{})}
	rm, err := ghrunner.New(ghrunner.Config{Store: e.db, GitHub: e.gh, Machines: slow})
	if err != nil {
		t.Fatal(err)
	}
	e.rm = rm
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.event("queued", 1, "")
	}()
	<-slow.entered
	return e, slow, func() { close(slow.proceed); <-done }
}

func (e *vmEnv) liveMachines() int {
	e.t.Helper()
	list, err := e.db.System().ListMachines(e.ctx, "", false)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, m := range list {
		if e.alive(m.ID) {
			n++
		}
	}
	return n
}

// The webhook, the dispatcher and the reconciler can all find the same job unplaced.
func TestOnePlacementPerJob(t *testing.T) {
	e, slow, finish := newSlowEnv(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); e.rm.ReconcileOnce(e.ctx) }()
	}
	wg.Wait()
	finish()
	e.rm.ReconcileOnce(e.ctx)
	if n, live := slow.calls.Load(), e.liveMachines(); n != 1 || live != 1 {
		t.Fatalf("asked for %d VMs, %d running, want one", n, live)
	}
}

func TestJobEndingWhileItsVMIsCreated(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(e *vmEnv)
	}{
		{"cancelled in Berth", func(e *vmEnv) {
			if err := e.rm.CancelJob(e.ctx, e.org, e.job(1).ID); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"completed on GitHub", func(e *vmEnv) { e.event("completed", 1, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, finish := newSlowEnv(t)
			done := make(chan struct{})
			go func() { defer close(done); tc.end(e) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("ending the job waited for the VM")
			}
			want := e.job(1).Status
			finish()
			if j := e.job(1); j.Status != want || j.MachineID != "" || e.liveMachines() != 0 {
				t.Fatalf("job = %s on %q, %d VMs left", j.Status, j.MachineID, e.liveMachines())
			}
		})
	}
}

// A runner taken by another event while the job is being placed leaves no second VM.
func TestJobStartedElsewhereWhileItsVMIsCreated(t *testing.T) {
	e, _, finish := newSlowEnv(t)
	e.event("in_progress", 1, "GitHub Actions 2")
	finish()
	if j := e.job(1); j.Status != core.RunnerJobRunning || j.MachineID != "" || e.liveMachines() != 0 {
		t.Fatalf("job = %s on %q, %d VMs left", j.Status, j.MachineID, e.liveMachines())
	}
}

// hookedGH runs a step while a runner config is being made.
type hookedGH struct {
	originGH
	during func()
}

func (g *hookedGH) GenerateRepoJITConfig(ctx context.Context, inst, repo int64, name string, labels []string) (*github.JITRunnerConfig, error) {
	if g.during != nil {
		g.during()
	}
	return g.originGH.GenerateRepoJITConfig(ctx, inst, repo, name, labels)
}

func TestJobCancelledWhileItsContainerIsPrepared(t *testing.T) {
	e := newStaticEnv(t)
	gh := &hookedGH{originGH: e.gh}
	rm, err := ghrunner.New(ghrunner.Config{
		Store: e.db, GitHub: gh, Agents: e.agent, Machines: e.mm, Scheduler: schedulerFor(e.db),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.rm = rm
	gh.during = func() {
		if err := e.rm.CancelJob(e.ctx, e.org, e.job(1).ID); err != nil {
			t.Fatal(err)
		}
	}
	e.event("queued", 1, "")
	leases, err := e.db.System().ActiveLeasesByNode(e.ctx, "nod_1", time.Now().Add(-24*365*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	e.agent.mu.Lock()
	started := len(e.agent.jobIDs)
	e.agent.mu.Unlock()
	if j := e.job(1); j.Status != core.RunnerJobCancelled || len(leases) != 0 || started != 0 {
		t.Fatalf("job = %s, %d leases, %d containers", j.Status, len(leases), started)
	}
}
