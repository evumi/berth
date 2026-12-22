package ghrunner_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/machines"
)

type originGH struct {
	*fakeGH
	origins map[int64]github.WorkflowRunOrigin // by run ID; absent = trusted push
}

func (g originGH) WorkflowRunOrigin(_ context.Context, _, _, runID int64) (github.WorkflowRunOrigin, error) {
	return g.origins[runID], nil
}

// A VM created for an untrusted job must never serve a later job, however the first one ends.
func TestVMForUntrustedJobIsSingleUse(t *testing.T) {
	type env struct {
		ctx    context.Context
		rm     *ghrunner.Manager
		mm     *machines.Manager
		job    core.RunnerJob
		ev     github.WorkflowJobEvent
		token  string
		org    string
		setNow func(time.Duration)
	}
	completed := func(conclusion string) func(*testing.T, env) {
		return func(t *testing.T, e env) {
			ev := e.ev
			ev.Action, ev.Conclusion = "completed", conclusion
			if err := e.rm.HandleWorkflowJob(e.ctx, e.org, ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	callback := func(status string) func(*testing.T, env) {
		return func(t *testing.T, e env) {
			if err := e.rm.CompleteJobFromMachine(e.ctx, e.token, e.job.ID, status); err != nil {
				t.Fatal(err)
			}
		}
	}
	fork := github.WorkflowRunOrigin{Event: "pull_request", IsFork: true, IsPR: true}
	samePR := github.WorkflowRunOrigin{Event: "pull_request", IsPR: true}

	cases := []struct {
		name    string
		origin  github.WorkflowRunOrigin
		public  bool
		end     func(*testing.T, env)
		reusing bool
	}{
		{name: "trusted push still reuses", end: func(t *testing.T, e env) {
			ev := e.ev
			ev.Action, ev.RunnerName = "in_progress", "berth-"+e.job.LeaseID
			if err := e.rm.HandleWorkflowJob(e.ctx, e.org, ev); err != nil {
				t.Fatal(err)
			}
			callback("completed")(t, e)
		}, reusing: true},
		{name: "fork success", origin: fork, end: completed("success")},
		{name: "fork failure", origin: fork, end: completed("failure")},
		{name: "fork cancelled on GitHub", origin: fork, end: completed("cancelled")},
		{name: "fork VM callback", origin: fork, end: callback("completed")},
		{name: "fork VM callback failed", origin: fork, end: callback("failed")},
		{name: "fork CancelJob", origin: fork, end: func(t *testing.T, e env) {
			if err := e.rm.CancelJob(e.ctx, e.org, e.job.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "fork lease expires", origin: fork, end: func(t *testing.T, e env) {
			e.setNow(46 * time.Minute) // past the lease, still inside the paid hour
			if _, err := e.mm.ReconcileOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "same-repo PR", origin: samePR, end: completed("success")},
		{name: "public repo", public: true, end: completed("success")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, _, mm, fp, fgh, fag, cache, clock, orgID := setupRunnerEnv(t)
			ctx := context.Background()
			gh := originGH{fakeGH: fgh, origins: map[int64]github.WorkflowRunOrigin{1: tc.origin}}
			newManager := func() *ghrunner.Manager {
				rm, err := ghrunner.New(ghrunner.Config{
					Store: db, GitHub: gh, Agents: fag, Machines: mm, Cache: cache,
					Now: func() time.Time { return *clock.Load() },
				})
				if err != nil {
					t.Fatal(err)
				}
				mm.SetStandaloneBootstrapHook(rm.BootstrapJobForMachine)
				return rm
			}
			rm := newManager()

			prov, err := mm.CreateProvider(ctx, machines.CreateProviderInput{
				Name: "p", Kind: core.CloudProviderFake, Credentials: []byte("key-1234"), Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			pool := &core.MachinePool{
				Name: "hourly", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
				InstanceType: "small", BillingUnit: core.BillingHour, ReusePolicy: core.ReuseSameOrgHourly,
				MaxInstances: 3, Enabled: true,
			}
			if err := mm.CreatePool(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if err := rm.CreateProfile(ctx, orgID, &core.RunnerProfile{
				Name: "vm", MatchLabels: []string{"berth"}, ExecutionMode: core.RunnerModeVM, TimeoutMinutes: 30,
				AllowForkPRs: true, AllowPublicRepos: true, Enabled: true,
			}); err != nil {
				t.Fatal(err)
			}

			queue := func(id int64, private bool) (github.WorkflowJobEvent, core.RunnerJob) {
				ev := github.WorkflowJobEvent{
					Action: "queued", InstallationID: 1, RepoID: 10, RepoFullName: "acme/web",
					IsPrivate: private, RunID: id, JobID: id, Labels: []string{"berth"},
				}
				if err := rm.HandleWorkflowJob(ctx, orgID, ev); err != nil {
					t.Fatal(err)
				}
				j, err := db.Org(orgID).RunnerJobByGitHubID(ctx, id)
				if err != nil || j.MachineID == "" {
					t.Fatalf("job %d not placed: %+v err=%v", id, j, err)
				}
				return ev, *j
			}

			ev, job := queue(1, !tc.public)
			m, err := db.System().Machine(ctx, job.MachineID)
			if err != nil {
				t.Fatal(err)
			}
			_, boot, _ := strings.Cut(fp.UserData[m.ProviderInstanceID], "BOOT_TOKEN='")
			boot, _, _ = strings.Cut(boot, "'")
			ex, err := mm.ExchangeBootstrapToken(ctx, boot)
			if err != nil {
				t.Fatal(err)
			}
			wantPolicy, wantOrg := core.ReuseEphemeralVM, ""
			if tc.reusing {
				wantPolicy, wantOrg = core.ReuseSameOrgHourly, orgID
			}
			// The VM's script decides from this whether to ask for another job.
			if ex.ReusePolicy != wantPolicy || m.ReusePolicy != wantPolicy || m.BoundOrgID != wantOrg {
				t.Fatalf("policy sent=%s stored=%s org=%q, want %s %q", ex.ReusePolicy, m.ReusePolicy, m.BoundOrgID, wantPolicy, wantOrg)
			}

			tc.end(t, env{
				ctx: ctx, rm: rm, mm: mm, job: job, ev: ev, token: ex.RunnerToken, org: orgID,
				setNow: func(d time.Duration) { n := clock.Load().Add(d); clock.Store(&n) },
			})
			rm = newManager() // nothing about the decision may live only in memory

			_, next := queue(2, true)
			if got := next.MachineID == job.MachineID; got != tc.reusing {
				t.Fatalf("trusted job reused the first VM = %v, want %v", got, tc.reusing)
			}
			if !tc.reusing {
				// Code left on the VM still holds its token; asking for work must get it destroyed.
				claim, err := rm.ClaimJobForMachine(ctx, ex.RunnerToken)
				if err == nil && claim.Action != "shutdown" {
					t.Fatalf("claim = %+v, want shutdown", claim)
				}
			}
		})
	}
}
