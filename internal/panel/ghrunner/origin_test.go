package ghrunner_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/github"
)

// flakyGH cannot classify runs while down.
type flakyGH struct {
	originGH
	mu      sync.Mutex
	down    bool
	lookups int
}

func (g *flakyGH) WorkflowRunOrigin(ctx context.Context, inst, repo, run int64) (github.WorkflowRunOrigin, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lookups++
	if g.down {
		return github.WorkflowRunOrigin{IsFork: true, IsPR: true}, errors.New("502 from GitHub")
	}
	return g.originGH.WorkflowRunOrigin(ctx, inst, repo, run)
}

func (g *flakyGH) asked() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lookups
}

func (g *flakyGH) set(down bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = down
}

func newFlakyEnv(t *testing.T, allowForks bool) (*vmEnv, *flakyGH) {
	t.Helper()
	e := newVMEnv(t, core.ReuseSameOrgHourly, allowForks)
	gh := &flakyGH{originGH: e.gh, down: true}
	rm, err := ghrunner.New(ghrunner.Config{Store: e.db, GitHub: gh, Machines: e.mm})
	if err != nil {
		t.Fatal(err)
	}
	e.rm = rm
	return e, gh
}

func TestUnverifiedOriginIsHeldUntilGitHubAnswers(t *testing.T) {
	cases := []struct {
		name       string
		origin     github.WorkflowRunOrigin
		allowForks bool
		status     core.RunnerJobStatus
		fork, pr   bool
	}{
		{"trusted push", github.WorkflowRunOrigin{}, false, core.RunnerJobProvisioning, false, false},
		{"same-repo PR", prOrigin, false, core.RunnerJobProvisioning, false, true},
		{"allowed fork", forkOrigin, true, core.RunnerJobProvisioning, true, true},
		{"refused fork", forkOrigin, false, core.RunnerJobRejected, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, gh := newFlakyEnv(t, tc.allowForks)
			gh.origins[1] = tc.origin
			e.event("queued", 1, "")
			j := e.job(1)
			if j.Status != core.RunnerJobQueued || j.MachineID != "" || !strings.Contains(j.Error, "could not verify") || e.liveMachines() != 0 {
				t.Fatalf("job = %+v, want held", j)
			}
			asked := gh.asked()
			for pass := 1; pass <= 3; pass++ {
				e.rm.ReconcileOnce(e.ctx)
				if n := gh.asked() - asked; n != pass {
					t.Fatalf("%d lookups after %d passes", n, pass)
				}
			}
			gh.set(false)
			e.rm.ReconcileOnce(e.ctx)
			j = e.job(1)
			if j.Status != tc.status || j.IsForkPR != tc.fork || j.IsPR != tc.pr || strings.Contains(j.Error, "could not verify") {
				t.Fatalf("job = %+v", j)
			}
			want := 1
			if tc.status == core.RunnerJobRejected {
				want = 0
				if j.FinishedAt.IsZero() || j.Error == "" {
					t.Fatalf("rejected job = %+v", j)
				}
			}
			if n := e.liveMachines(); n != want {
				t.Fatalf("%d VMs, want %d", n, want)
			}
		})
	}
}

func TestUnverifiedOriginInPublicRepo(t *testing.T) {
	queue := func(e *vmEnv) core.RunnerJob {
		if err := e.rm.HandleWorkflowJob(e.ctx, e.org, github.WorkflowJobEvent{
			Action: "queued", InstallationID: 1, RepoID: 10, RunID: 1, JobID: 1, Labels: []string{"berth"},
		}); err != nil {
			e.t.Fatal(err)
		}
		return e.job(1)
	}
	t.Run("public repositories off", func(t *testing.T) {
		e, _ := newFlakyEnv(t, false)
		if j := queue(e); j.Status != core.RunnerJobRejected {
			t.Fatalf("job = %+v", j)
		}
	})
	t.Run("public repositories on", func(t *testing.T) {
		e, gh := newFlakyEnv(t, false)
		profiles, err := e.db.Org(e.org).ListRunnerProfiles(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		profiles[0].AllowPublicRepos = true
		if err := e.rm.UpdateProfile(e.ctx, e.org, &profiles[0]); err != nil {
			t.Fatal(err)
		}
		if j := queue(e); j.Status != core.RunnerJobQueued || e.liveMachines() != 0 {
			t.Fatalf("job = %+v, want held", j)
		}
		gh.set(false)
		e.rm.ReconcileOnce(e.ctx)
		if j := e.job(1); j.Status != core.RunnerJobProvisioning {
			t.Fatalf("job = %+v", j)
		}
	})
}

// Until its origin is known, a job is treated like one that may not run.
func TestUnverifiedJobOnOurRunner(t *testing.T) {
	e, gh := newFlakyEnv(t, false)
	gh.set(false)
	vm := e.queueBooted(1)
	gh.set(true)
	e.event("queued", 9, "")
	e.event("in_progress", 9, vm.runner)
	if e.alive(vm.machine) {
		t.Fatal("runner of an unverified job still up")
	}
	if j := e.job(1); j.Status.IsTerminal() || j.MachineID == vm.machine {
		t.Fatalf("trusted job = %+v", j)
	}
}
