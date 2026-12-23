package ghrunner_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov/fake"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

var (
	forkOrigin = github.WorkflowRunOrigin{Event: "pull_request", IsFork: true, IsPR: true}
	prOrigin   = github.WorkflowRunOrigin{Event: "pull_request", IsPR: true}
)

type vmEnv struct {
	t       *testing.T
	ctx     context.Context
	db      *sqlite.DB
	rm      *ghrunner.Manager
	mm      *machines.Manager
	fp      *fake.Provider
	gh      originGH
	cache   *ghrunner.CacheProxy
	clock   *atomic.Pointer[time.Time]
	org     string
	restart func()
}

// runnerVM is what a booted VM knows: its own token and the one runner it starts.
type runnerVM struct {
	machine, token, runner, jobID, cacheToken string
}

func newVMEnv(t *testing.T, reuse core.ReusePolicy, allowForks bool) *vmEnv {
	t.Helper()
	db, _, mm, fp, fgh, fag, cache, clock, orgID := setupRunnerEnv(t)
	e := &vmEnv{t: t, ctx: context.Background(), db: db, mm: mm, fp: fp, org: orgID, cache: cache, clock: clock,
		gh: originGH{fakeGH: fgh, origins: map[int64]github.WorkflowRunOrigin{}}}
	e.restart = func() {
		rm, err := ghrunner.New(ghrunner.Config{
			Store: db, GitHub: e.gh, Agents: fag, Machines: mm, Cache: cache,
			PanelURL: func() string { return "https://panel.example.com" },
			Now:      func() time.Time { return *clock.Load() },
		})
		if err != nil {
			t.Fatal(err)
		}
		mm.SetStandaloneBootstrapHook(rm.BootstrapJobForMachine)
		e.rm = rm
	}
	e.restart()
	prov, err := mm.CreateProvider(e.ctx, machines.CreateProviderInput{
		Name: "p", Kind: core.CloudProviderFake, Credentials: []byte("key-1234"), Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool := &core.MachinePool{
		Name: "pool", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
		InstanceType: "small", BillingUnit: core.BillingHour, ReusePolicy: reuse,
		MaxInstances: 10, Enabled: true,
	}
	if err := mm.CreatePool(e.ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := e.rm.CreateProfile(e.ctx, orgID, &core.RunnerProfile{
		Name: "vm", MatchLabels: []string{"berth"}, ExecutionMode: core.RunnerModeVM, TimeoutMinutes: 30,
		AllowForkPRs: allowForks, CacheEnabled: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *vmEnv) event(action string, id int64, runner string) {
	e.t.Helper()
	ev := github.WorkflowJobEvent{
		Action: action, InstallationID: 1, RepoID: 10, RepoFullName: "acme/web",
		IsPrivate: true, RunID: id, JobID: id, Labels: []string{"berth"}, RunnerName: runner,
	}
	if action == "completed" {
		ev.Conclusion = "success"
	}
	if err := e.rm.HandleWorkflowJob(e.ctx, e.org, ev); err != nil {
		e.t.Fatalf("%s %d: %v", action, id, err)
	}
}

func (e *vmEnv) job(id int64) core.RunnerJob {
	e.t.Helper()
	j, err := e.db.Org(e.org).RunnerJobByGitHubID(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return *j
}

func (e *vmEnv) boot(machineID string) runnerVM {
	e.t.Helper()
	m, err := e.db.System().Machine(e.ctx, machineID)
	if err != nil {
		e.t.Fatal(err)
	}
	_, tok, _ := strings.Cut(e.fp.UserData[m.ProviderInstanceID], "BOOT_TOKEN='")
	tok, _, _ = strings.Cut(tok, "'")
	ex, err := e.mm.ExchangeBootstrapToken(e.ctx, tok)
	if err != nil || ex.InitialJob == nil {
		e.t.Fatalf("boot: %+v err=%v", ex, err)
	}
	return runnerVM{
		machine: machineID, token: ex.RunnerToken, jobID: ex.InitialJob.JobID, cacheToken: ex.InitialJob.CacheToken,
		runner: strings.TrimPrefix(ex.InitialJob.EncodedJITConfig, "jit-encoded-"),
	}
}

// queueBooted queues a job and boots the VM made for it.
func (e *vmEnv) queueBooted(id int64) runnerVM {
	e.t.Helper()
	e.event("queued", id, "")
	j := e.job(id)
	if j.MachineID == "" {
		e.t.Fatalf("job %d not placed: %+v", id, j)
	}
	return e.boot(j.MachineID)
}

func (e *vmEnv) callback(vm runnerVM) {
	e.t.Helper()
	err := e.rm.CompleteJobFromMachine(e.ctx, vm.token, vm.jobID, "completed")
	// A deleted VM's token is refused, which is fine for a repeated callback.
	if err != nil && e.alive(vm.machine) {
		e.t.Fatalf("callback: %v", err)
	}
}

func (e *vmEnv) advance(d time.Duration) {
	now := e.clock.Load().Add(d)
	e.clock.Store(&now)
}

// github sets what GitHub's API says about a job.
func (e *vmEnv) github(id int64, status, runner string) {
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if e.gh.runners == nil {
		e.gh.runners = map[int64]string{}
	}
	e.gh.statuses[id], e.gh.runners[id] = status, runner
}

// pauseVMs keeps jobs from getting a VM while it is on.
func (e *vmEnv) pauseVMs(on bool) {
	e.t.Helper()
	if _, _, err := e.mm.SetKillSwitch(e.ctx, on, "test", "usr_1", false); err != nil {
		e.t.Fatal(err)
	}
}

func (e *vmEnv) alive(machineID string) bool {
	e.t.Helper()
	m, err := e.db.System().Machine(e.ctx, machineID)
	if err != nil {
		e.t.Fatal(err)
	}
	return m.State != core.MachineDeleted && m.State != core.MachineDeleting
}

// GitHub gives each of two queued jobs the runner made for the other one. Whatever order the
// reports arrive in, a VM must outlive the job running on it, and both jobs must finish.
func TestSwappedRunnersFollowTheJob(t *testing.T) {
	// inA/doneA are job 1's webhooks, cbA is the callback of the VM job 1 runs on.
	cases := []struct{ name, steps string }{
		{"usual order", "inA inB doneA cbA doneB cbB"},
		{"completed before in_progress", "doneA inA doneB inB"},
		{"repeated events", "inA inA inB inB doneA doneA inA doneB doneB inB"},
		{"callbacks after events", "inA inB doneA doneB cbA cbB cbA cbB"},
		{"callback between events", "inA inB cbA doneA cbB doneB"},
		{"callbacks before events", "cbA cbB inA inB doneA doneB"},
		{"one callback before any event", "cbA inA inB doneA cbB doneB"},
		{"completed only", "doneB doneA"},
		{"completed before callbacks", "doneA cbA doneB cbB"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVMEnv(t, core.ReuseEphemeralVM, false)
			one, two := e.queueBooted(1), e.queueBooted(2)
			onA, onB := two, one // swapped
			running := map[string]bool{"A": true, "B": true}
			for _, step := range strings.Fields(tc.steps) {
				switch step {
				case "inA":
					e.event("in_progress", 1, onA.runner)
				case "inB":
					e.event("in_progress", 2, onB.runner)
				case "doneA":
					e.event("completed", 1, onA.runner)
					running["A"] = false
				case "doneB":
					e.event("completed", 2, onB.runner)
					running["B"] = false
				case "cbA":
					e.callback(onA)
					running["A"] = false
				case "cbB":
					e.callback(onB)
					running["B"] = false
				}
				if running["A"] && !e.alive(onA.machine) {
					t.Fatalf("after %s: the VM job 1 is running on was destroyed", step)
				}
				if running["B"] && !e.alive(onB.machine) {
					t.Fatalf("after %s: the VM job 2 is running on was destroyed", step)
				}
			}
			for _, id := range []int64{1, 2} {
				if j := e.job(id); j.Status != core.RunnerJobCompleted {
					t.Fatalf("job %d = %s", id, j.Status)
				}
			}
			if e.alive(one.machine) || e.alive(two.machine) {
				t.Fatalf("VMs left after both jobs ended: %v %v", e.alive(one.machine), e.alive(two.machine))
			}
		})
	}
}

func TestSwapExchangesPlacements(t *testing.T) {
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	one, two := e.queueBooted(1), e.queueBooted(2)
	before1, before2 := e.job(1), e.job(2)
	if one.runner != "berth-"+before1.LeaseID {
		t.Fatalf("runner %q is not named after lease %s", one.runner, before1.LeaseID)
	}
	e.event("in_progress", 1, two.runner)
	after1, after2 := e.job(1), e.job(2)
	if after1.MachineID != before2.MachineID || after1.LeaseID != before2.LeaseID ||
		after2.MachineID != before1.MachineID || after2.LeaseID != before1.LeaseID {
		t.Fatalf("placements not exchanged: %+v / %+v", after1, after2)
	}
}

// A job that took a runner from a job which had none itself leaves that job to be placed again.
func TestRunnerTakenByUnplacedJobRequeuesItsOwner(t *testing.T) {
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	one := e.queueBooted(1)
	e.pauseVMs(true)
	e.event("queued", 2, "")
	e.pauseVMs(false)
	e.event("in_progress", 2, one.runner)
	owner, taker := e.job(1), e.job(2)
	if taker.MachineID != one.machine || taker.Status != core.RunnerJobRunning {
		t.Fatalf("job on the runner = %+v", taker)
	}
	if owner.Status != core.RunnerJobQueued || owner.MachineID != "" || owner.LeaseID != "" || owner.Error != "" {
		t.Fatalf("owner = %+v, want queued and unplaced", owner)
	}
	e.rm.ReconcileOnce(e.ctx)
	if j := e.job(1); j.MachineID == "" || j.MachineID == one.machine {
		t.Fatalf("owner not placed again: %+v", j)
	}
}

func TestForeignRunnerNamesChangeNothing(t *testing.T) {
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	e.queueBooted(1)
	e.queueBooted(2)
	before1, before2 := e.job(1), e.job(2)
	for _, name := range []string{"", "GitHub Actions 2", "berth-", "berth-rjb_old", "berth-mls_unknown"} {
		e.event("in_progress", 1, name)
		if a, b := e.job(1), e.job(2); a.LeaseID != before1.LeaseID || b.LeaseID != before2.LeaseID {
			t.Fatalf("%q moved a placement", name)
		}
	}
}

// Another organization's runner name must not reach into its jobs.
func TestRunnerOfAnotherOrgChangesNothing(t *testing.T) {
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	one := e.queueBooted(1)
	before := e.job(1)
	err := e.rm.HandleWorkflowJob(e.ctx, "org_other", github.WorkflowJobEvent{
		Action: "completed", JobID: 99, RepoID: 10, IsPrivate: true, RunnerName: one.runner, Conclusion: "success",
	})
	if err != nil {
		t.Fatal(err)
	}
	if j := e.job(1); j.Status != before.Status || !e.alive(one.machine) {
		t.Fatalf("job = %+v alive=%v", j, e.alive(one.machine))
	}
}

// A job Berth refused stays queued at GitHub and can land on a later job's runner.
func TestRejectedJobOnOurRunnerStopsIt(t *testing.T) {
	cases := []struct {
		name    string
		reuse   core.ReusePolicy
		known   bool // Berth has a (rejected) record of the job
		actions []string
	}{
		{"in_progress", core.ReuseEphemeralVM, true, []string{"in_progress", "completed"}},
		{"completed only", core.ReuseEphemeralVM, true, []string{"completed"}},
		{"repeated", core.ReuseSameOrgHourly, true, []string{"in_progress", "in_progress", "completed", "completed"}},
		{"warm pool", core.ReuseSameOrgHourly, true, []string{"in_progress"}},
		{"fork job Berth never saw", core.ReuseSameOrgHourly, false, []string{"in_progress"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVMEnv(t, tc.reuse, false)
			e.gh.origins[9] = forkOrigin
			if tc.known {
				e.event("queued", 9, "")
				if j := e.job(9); j.Status != core.RunnerJobRejected {
					t.Fatalf("fork job = %+v", j)
				}
			}
			vm := e.queueBooted(1)
			for _, a := range tc.actions {
				e.event(a, 9, vm.runner)
				if e.alive(vm.machine) {
					t.Fatalf("%s: runner of an untrusted job still up", a)
				}
			}
			j := e.job(1)
			if j.Status.IsTerminal() || j.MachineID == vm.machine || j.MachineID == "" {
				t.Fatalf("trusted job = %s on %q, want a new runner", j.Status, j.MachineID)
			}
			next := e.boot(j.MachineID)
			e.event("in_progress", 1, next.runner)
			e.event("completed", 1, next.runner)
			if j := e.job(1); j.Status != core.RunnerJobCompleted {
				t.Fatalf("trusted job = %s", j.Status)
			}
		})
	}
}

// The VM can report before GitHub's webhook does; it still must not serve another job.
func TestRejectedJobReportedByCallbackFirst(t *testing.T) {
	e := newVMEnv(t, core.ReuseSameOrgHourly, false)
	e.gh.origins[9] = forkOrigin
	e.event("queued", 9, "")
	vm := e.queueBooted(1)
	e.callback(vm) // the fork job ran; the VM is warm again
	e.event("in_progress", 9, vm.runner)
	e.event("queued", 2, "")
	if j := e.job(2); j.MachineID == vm.machine {
		t.Fatal("trusted job placed on the VM the fork job ran on")
	}
	claim, err := e.rm.ClaimJobForMachine(e.ctx, vm.token)
	if err == nil && claim.Action != "shutdown" {
		t.Fatalf("claim = %+v, want shutdown", claim)
	}
}

// A job that may run, but is less trusted than the one the VM was made for, spoils the VM.
func TestLessTrustedJobMakesVMSingleUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin github.WorkflowRunOrigin
	}{{"same-repo PR", prOrigin}, {"allowed fork", forkOrigin}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVMEnv(t, core.ReuseSameOrgHourly, true)
			e.gh.origins[9] = tc.origin
			other := e.queueBooted(9)
			vm := e.queueBooted(1)
			e.event("in_progress", 9, vm.runner)
			if !e.alive(vm.machine) {
				t.Fatal("an allowed job's runner was stopped")
			}
			m, err := e.db.System().Machine(e.ctx, vm.machine)
			if err != nil || m.ReusePolicy != core.ReuseEphemeralVM || m.BoundOrgID != "" {
				t.Fatalf("VM = %+v err=%v, want single-use", m, err)
			}
			e.restart()
			e.event("completed", 9, vm.runner)
			e.event("completed", 1, other.runner)
			if e.alive(vm.machine) {
				t.Fatal("VM kept after running an untrusted job")
			}
		})
	}
}

// The callback names the job the VM was given, which may no longer be the one it ran.
func TestCallbackFinishesTheJobOnTheMachine(t *testing.T) {
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	one, two := e.queueBooted(1), e.queueBooted(2)
	e.event("in_progress", 1, two.runner)
	e.event("in_progress", 2, one.runner)
	e.callback(two) // ran job 1
	if a, b := e.job(1), e.job(2); a.Status != core.RunnerJobCompleted || b.Status != core.RunnerJobRunning {
		t.Fatalf("job 1 = %s, job 2 = %s", a.Status, b.Status)
	}
	if !e.alive(one.machine) || e.alive(two.machine) {
		t.Fatalf("wrong VM destroyed: one=%v two=%v", e.alive(one.machine), e.alive(two.machine))
	}
}

// A repeated callback from a warm VM must not finish the job assigned to it next.
func TestRepeatedCallbackSparesTheNextJob(t *testing.T) {
	e := newVMEnv(t, core.ReuseSameOrgHourly, false)
	vm := e.queueBooted(1)
	e.event("in_progress", 1, vm.runner)
	e.callback(vm)
	e.event("queued", 2, "")
	if j := e.job(2); j.MachineID != vm.machine {
		t.Fatalf("job 2 not on the warm VM: %+v", j)
	}
	if claim, err := e.rm.ClaimJobForMachine(e.ctx, vm.token); err != nil || claim.Action != "run" {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	e.callback(vm)
	if j := e.job(2); j.Status != core.RunnerJobRunning {
		t.Fatalf("job 2 = %s after job 1's callback was repeated", j.Status)
	}
}

// ---------- static containers ----------

// heldAgent keeps every container running until the test ends it. Like the engine it refuses a
// second container of the same name.
type heldAgent struct {
	mu      sync.Mutex
	runners map[string]chan int32 // by runner name
	jobIDs  map[string]string     // runner name -> job_id the container is named after
	running map[string]bool       // by job_id
	quit    bool                  // containers end at once, without having run a job
	stopped []string
	over    chan struct{} // closed when the test is over
}

func (a *heldAgent) Send(ctx context.Context, _ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if s := msg.GetStopEphemeralRunner(); s != nil {
		a.mu.Lock()
		a.stopped = append(a.stopped, s.GetJobId())
		var done []chan int32
		for name, id := range a.jobIDs {
			if id == s.GetJobId() {
				done = append(done, a.runners[name])
			}
		}
		a.mu.Unlock()
		for _, c := range done {
			select {
			case c <- 137:
			default:
			}
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	r := msg.GetRunEphemeralRunner()
	a.mu.Lock()
	quit, taken := a.quit, a.running[r.GetJobId()]
	a.running[r.GetJobId()] = true
	a.mu.Unlock()
	if taken {
		return &agentpb.CommandResult{Error: "runner create container: name in use"}, nil
	}
	defer func() {
		a.mu.Lock()
		delete(a.running, r.GetJobId())
		a.mu.Unlock()
	}()
	name := strings.TrimPrefix(r.GetEncodedJitConfig(), "jit-encoded-")
	end := a.channel(name, r.GetJobId())
	if quit {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	select {
	case <-a.over:
		return &agentpb.CommandResult{Ok: true}, nil
	case code := <-end:
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_EphemeralRunner{
			EphemeralRunner: &agentpb.EphemeralRunnerResult{ContainerId: "ctr-" + name, ExitCode: code},
		}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *heldAgent) channel(name, jobID string) chan int32 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runners[name] == nil {
		a.runners[name] = make(chan int32, 1)
	}
	if jobID != "" {
		a.jobIDs[name] = jobID
	}
	return a.runners[name]
}

func (a *heldAgent) SupportsEphemeralRunner(string) bool   { return true }
func (a *heldAgent) SupportsDedicatedCIRunner(string) bool { return false }

type staticEnv struct {
	*vmEnv
	agent *heldAgent
}

func newStaticEnv(t *testing.T) *staticEnv {
	t.Helper()
	db, _, mm, fp, fgh, _, cache, clock, orgID := setupRunnerEnv(t)
	agent := &heldAgent{runners: map[string]chan int32{}, jobIDs: map[string]string{}, running: map[string]bool{}, over: make(chan struct{})}
	gh := originGH{fakeGH: fgh, origins: map[int64]github.WorkflowRunOrigin{}}
	rm, err := ghrunner.New(ghrunner.Config{
		Store: db, GitHub: gh, Agents: agent, Machines: mm, Cache: cache, Scheduler: schedulerFor(db),
		Now: func() time.Time { return *clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &staticEnv{agent: agent, vmEnv: &vmEnv{t: t, ctx: context.Background(), db: db, rm: rm, mm: mm, fp: fp, gh: gh, clock: clock, org: orgID}}
	if err := db.System().UpsertNode(e.ctx, &core.Node{
		ID: "nod_1", Name: "n1", Status: core.NodeOnline, Worker: true, Runner: true, Runsc: true, MemoryMB: 16384, Arch: "amd64", CertSerial: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := rm.CreateProfile(e.ctx, orgID, &core.RunnerProfile{
		Name: "sbx", MatchLabels: []string{"berth"}, ExecutionMode: core.RunnerModeSandbox, MemoryMB: 1024, TimeoutMinutes: 30, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Containers still held when the test ends must not block it.
	t.Cleanup(func() {
		close(agent.over)
		e.rm.Wait()
	})
	return e
}

// start queues a job and returns the name of the runner container made for it.
func (e *staticEnv) start(id int64) string {
	e.t.Helper()
	e.event("queued", id, "")
	j := e.job(id)
	if j.LeaseID == "" {
		e.t.Fatalf("job %d not placed: %+v", id, j)
	}
	e.gh.mu.Lock()
	name := e.gh.names[len(e.gh.names)-1]
	e.gh.mu.Unlock()
	e.runs(name)
	return name
}

// runs waits for a runner's container, which starts in the background.
func (e *staticEnv) runs(runner string) {
	e.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.agent.mu.Lock()
		running := e.agent.jobIDs[runner] != ""
		e.agent.mu.Unlock()
		if running {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("no container for %s", runner)
		}
	}
}

func (e *staticEnv) exit(runner string, code int32) { e.agent.channel(runner, "") <- code }

func (e *staticEnv) waitFor(id int64, want core.RunnerJobStatus) core.RunnerJob {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		j := e.job(id)
		if j.Status == want {
			return j
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("job %d = %s, want %s", id, j.Status, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestContainerExitFinishesTheJobRunningInIt(t *testing.T) {
	e := newStaticEnv(t)
	one, two := e.start(1), e.start(2)
	e.event("in_progress", 1, two)
	e.event("in_progress", 2, one)
	e.exit(two, 1) // job 1's container failed
	e.waitFor(1, core.RunnerJobFailed)
	if j := e.job(2); j.Status != core.RunnerJobRunning {
		t.Fatalf("job 2 = %s", j.Status)
	}
	e.exit(one, 0)
	e.waitFor(2, core.RunnerJobCompleted)
}

func TestCancelStopsTheContainerTheJobIsIn(t *testing.T) {
	e := newStaticEnv(t)
	one, two := e.start(1), e.start(2)
	e.event("in_progress", 1, two)
	e.event("in_progress", 2, one)
	e.agent.mu.Lock()
	want := e.agent.jobIDs[two]
	e.agent.mu.Unlock()
	if err := e.rm.CancelJob(e.ctx, e.org, e.job(1).ID); err != nil {
		t.Fatal(err)
	}
	e.agent.mu.Lock()
	stopped := append([]string(nil), e.agent.stopped...)
	e.agent.mu.Unlock()
	if len(stopped) != 1 || stopped[0] != want {
		t.Fatalf("stopped %v, want the container job 1 is in (%s)", stopped, want)
	}
	if j := e.job(2); j.Status != core.RunnerJobRunning {
		t.Fatalf("job 2 = %s", j.Status)
	}
}

func TestRejectedJobOnOurContainerStopsIt(t *testing.T) {
	e := newStaticEnv(t)
	e.gh.origins[9] = forkOrigin
	e.event("queued", 9, "")
	one := e.start(1)
	lease := e.job(1).LeaseID
	e.event("in_progress", 9, one)
	e.agent.mu.Lock()
	stopped := len(e.agent.stopped)
	e.agent.mu.Unlock()
	j := e.job(1)
	if stopped != 1 || j.Status.IsTerminal() || j.LeaseID == lease {
		t.Fatalf("stopped=%d job=%+v", stopped, j)
	}
}

// Events for swapped runners and the reports of their VMs arrive all at once.
func TestConcurrentReportsOfSwappedRunners(t *testing.T) {
	for range 3 {
		e := newVMEnv(t, core.ReuseEphemeralVM, false)
		one, two, three := e.queueBooted(1), e.queueBooted(2), e.queueBooted(3)
		var wg sync.WaitGroup
		run := func(fn func()) {
			wg.Add(1)
			go func() { defer wg.Done(); fn() }()
		}
		// 1 runs on two's VM, 2 on three's, 3 on one's.
		for id, vm := range map[int64]runnerVM{1: two, 2: three, 3: one} {
			for range 2 {
				run(func() { e.event("in_progress", id, vm.runner) })
				run(func() { e.event("completed", id, vm.runner) })
			}
		}
		run(func() { e.rm.ReconcileOnce(e.ctx) })
		wg.Wait()
		for _, vm := range []runnerVM{one, two, three} {
			e.callback(vm)
		}
		for _, id := range []int64{1, 2, 3} {
			if j := e.job(id); j.Status != core.RunnerJobCompleted {
				t.Fatalf("job %d = %s", id, j.Status)
			}
		}
		for _, vm := range []runnerVM{one, two, three} {
			if e.alive(vm.machine) {
				t.Fatalf("VM of %s left running", vm.jobID)
			}
		}
	}
}

func schedulerFor(db *sqlite.DB) *scheduler.Scheduler { return scheduler.New(db.System(), nil) }

// The webhook that announced a job can be missed, as while the panel restarts. A job of the
// repository itself keeps the runner it got; the job that runner was made for gets another.
func TestMissedJobOfTheRepositoryKeepsItsRunner(t *testing.T) {
	e := newVMEnv(t, core.ReuseSameOrgHourly, false)
	vm := e.queueBooted(1)
	e.event("in_progress", 5, vm.runner)
	if !e.alive(vm.machine) {
		t.Fatal("the runner of a legitimate job was stopped")
	}
	j := e.job(1)
	if j.Status.IsTerminal() || j.MachineID == vm.machine || j.MachineID == "" {
		t.Fatalf("job 1 = %s on %q, want a new runner", j.Status, j.MachineID)
	}
	e.event("completed", 5, vm.runner)
	if e.alive(vm.machine) {
		t.Fatal("VM kept after a job without a record")
	}
	next := e.boot(j.MachineID)
	e.event("completed", 1, next.runner)
	if j := e.job(1); j.Status != core.RunnerJobCompleted {
		t.Fatalf("job 1 = %s", j.Status)
	}
}

// Without webhooks the reconciler learns from GitHub which runner a job is on.
func TestReconcileFollowsTheRunner(t *testing.T) {
	e := newVMEnv(t, core.ReuseEphemeralVM, false)
	one, two := e.queueBooted(1), e.queueBooted(2)
	e.github(1, "completed", two.runner)
	e.github(2, "in_progress", one.runner)
	e.rm.ReconcileOnce(e.ctx)
	if e.alive(two.machine) || !e.alive(one.machine) {
		t.Fatalf("VM of the finished job alive=%v, VM of the running one alive=%v", e.alive(two.machine), e.alive(one.machine))
	}
	if j := e.job(2); j.Status != core.RunnerJobRunning || j.MachineID != one.machine {
		t.Fatalf("job 2 = %s on %q", j.Status, j.MachineID)
	}
	e.github(2, "completed", one.runner)
	e.rm.ReconcileOnce(e.ctx)
	if j := e.job(2); j.Status != core.RunnerJobCompleted || e.alive(one.machine) {
		t.Fatalf("job 2 = %s, its VM alive=%v", j.Status, e.alive(one.machine))
	}
}

// The VM reports that its runner ended, but GitHub has not started the job it was made for:
// another job had it, and its webhook is late or lost.
func TestCallbackForAJobThatNeverRan(t *testing.T) {
	e := newVMEnv(t, core.ReuseSameOrgHourly, false)
	vm := e.queueBooted(1)
	e.github(1, "queued", "")
	e.callback(vm)
	j := e.job(1)
	if j.Status.IsTerminal() || j.MachineID == "" || j.MachineID == vm.machine {
		t.Fatalf("job 1 = %s on %q, want a new runner", j.Status, j.MachineID)
	}
	if e.alive(vm.machine) {
		t.Fatal("VM kept after a job nobody knows")
	}
}

// Cache tokens start read-only (fail-closed) until GitHub confirms a trusted job is running
// on the runner; an untrusted job taking the runner keeps writes forbidden and demotes it.
func TestCacheTokenOfATakenRunnerOnlyReads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin github.WorkflowRunOrigin
		known  bool // Berth has a record of the job
	}{{"fork", forkOrigin, true}, {"PR without a record", prOrigin, false}, {"fork without a record", forkOrigin, false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVMEnv(t, core.ReuseSameOrgHourly, true)
			e.gh.origins[9] = tc.origin
			if tc.known {
				e.queueBooted(9)
			}
			vm := e.queueBooted(1)
			// Fail-closed before GitHub confirms which job picked up this runner.
			if code := reserveCache(e.cache, vm.cacheToken, "before"); code != http.StatusForbidden {
				t.Fatalf("unverified runner token must be read-only (403), got %d", code)
			}
			e.event("in_progress", 9, vm.runner)
			if !e.alive(vm.machine) {
				t.Fatal("an allowed job's runner was stopped")
			}
			if code := reserveCache(e.cache, vm.cacheToken, "after"); code != http.StatusForbidden {
				t.Fatalf("the same token in other hands: %d", code)
			}
			// Once demoted, a later Promote cannot re-enable writes.
			e.cache.Promote(vm.jobID)
			if code := reserveCache(e.cache, vm.cacheToken, "after-promote"); code != http.StatusForbidden {
				t.Fatalf("demoted runner token promoted unexpectedly: %d", code)
			}
		})
	}
}

// Fail-closed cache promotion: a runner token starts read-only, allows cache reads before
// confirmation, becomes writable only after webhook or reconciler confirms a trusted job, and
// stays writable across panel restarts.
func TestCacheTokenFailClosedUntilPromoted(t *testing.T) {
	t.Run("webhook promotion and restart", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, true)
		// Seed a committed cache entry so we can verify reads work even while unpromoted.
		seedTok := e.cache.MintToken(e.org, 10, false, e.clock.Load().Add(time.Hour))
		if code := reserveCache(e.cache, seedTok, "seeded"); code != http.StatusCreated {
			t.Fatalf("seed reserve: %d", code)
		}

		vm := e.queueBooted(1)
		// Before confirmation: writes are rejected (403), lookups are allowed (204).
		if code := reserveCache(e.cache, vm.cacheToken, "pre-confirm"); code != http.StatusForbidden {
			t.Fatalf("unconfirmed runner write = %d, want 403", code)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/_apis/artifactcache/cache?keys=seeded&version=v", nil)
		req.Header.Set("Authorization", "Bearer "+vm.cacheToken)
		e.cache.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("unconfirmed runner lookup = %d, want 204", rec.Code)
		}

		// After webhook confirms trusted job 1 on vm.runner: writes succeed (201).
		e.event("in_progress", 1, vm.runner)
		if code := reserveCache(e.cache, vm.cacheToken, "post-confirm"); code != http.StatusCreated {
			t.Fatalf("confirmed trusted runner write = %d, want 201", code)
		}

		// Demote revokes writes again immediately.
		e.cache.Demote(vm.jobID)
		if code := reserveCache(e.cache, vm.cacheToken, "post-demote"); code != http.StatusForbidden {
			t.Fatalf("demoted runner write = %d, want 403", code)
		}
	})

	t.Run("reconciler promotion on missed in_progress webhook", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm := e.queueBooted(1)
		if code := reserveCache(e.cache, vm.cacheToken, "before-reconcile"); code != http.StatusForbidden {
			t.Fatalf("before reconcile write = %d, want 403", code)
		}
		e.github(1, "in_progress", vm.runner)
		e.rm.ReconcileOnce(e.ctx)
		if code := reserveCache(e.cache, vm.cacheToken, "after-reconcile"); code != http.StatusCreated {
			t.Fatalf("after reconcile write = %d, want 201", code)
		}
	})
}

// Path A regression: when exchange(job, holder) moves an untrusted holder onto job's
// same_org_hourly VM (because job's in_progress webhook on holder's VM arrived first),
// job's original VM must immediately become single-use and its cache token must be demoted.
func TestExchangeWithUntrustedHolderMakesOldVMSingleUseAndDemotesCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin github.WorkflowRunOrigin
	}{{"same-repo PR", prOrigin}, {"allowed fork", forkOrigin}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVMEnv(t, core.ReuseSameOrgHourly, true)
			e.gh.origins[9] = tc.origin
			trustedVM := e.queueBooted(1)  // same_org_hourly VM 1 (L1, M1)
			untrustedVM := e.queueBooted(9) // ephemeral_vm VM 2 (L2, M2)

			// GitHub swaps them: trusted job 1 runs on untrustedVM (L2), untrusted job 9 runs on trustedVM (L1).
			// Only job 1's in_progress webhook arrives (on L2), triggering exchange(job1, job9).
			e.event("in_progress", 1, untrustedVM.runner)

			// VM 1 (trustedVM) must immediately be forced single-use and unbound in DB!
			m1, err := e.db.System().Machine(e.ctx, trustedVM.machine)
			if err != nil || m1.ReusePolicy != core.ReuseEphemeralVM || m1.BoundOrgID != "" {
				t.Fatalf("VM 1 after untrusted holder moved onto it = %+v err=%v, want single-use", m1, err)
			}
			// L1's cache token must be demoted (cannot write even if Promote is called).
			e.cache.Promote(trustedVM.jobID)
			if code := reserveCache(e.cache, trustedVM.cacheToken, "poison-l1"); code != http.StatusForbidden {
				t.Fatalf("L1 cache write after untrusted holder exchange = %d, want 403", code)
			}
			// L2's cache token was promoted for trusted job 1!
			if code := reserveCache(e.cache, untrustedVM.cacheToken, "trusted-l2"); code != http.StatusCreated {
				t.Fatalf("L2 cache write for confirmed trusted job = %d, want 201", code)
			}

			// Even across a restart and without job 9's webhook ever arriving, VM 1 is destroyed
			// on completion and never reused by a later trusted job.
			e.restart()
			e.callback(trustedVM)
			if e.alive(trustedVM.machine) {
				t.Fatal("VM 1 kept alive after untrusted holder ran on it")
			}
			e.event("queued", 2, "")
			if j2 := e.job(2); j2.MachineID == trustedVM.machine {
				t.Fatal("trusted job 2 reused VM 1 after untrusted exchange")
			}
		})
	}
}

// Path B regression: when VM 1 finishes and calls CompleteJobFromMachine, if GitHub reports
// job 1 is running or completed on a DIFFERENT runner (e.g. VM 2), giveBack must NOT mark
// job 1 completed from VM 1's report and must destroy VM 1 (never keeping it warm for reuse).
func TestGiveBackWhenRunnerNameDiffersPreservesJobAndDestroysStolenVM(t *testing.T) {
	t.Run("job 1 still in_progress on VM 2 while thief finished on VM 1", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm1 := e.queueBooted(1) // same_org_hourly VM 1 (made for job 1)
		vm2 := e.queueBooted(2) // same_org_hourly VM 2 (made for job 2)

		// GitHub actually gave job 1 to vm2, while an unknown/untrusted job stole vm1.
		e.github(1, "in_progress", vm2.runner)

		// vm1 finishes the thief job and reports "completed" before webhooks arrive.
		e.callback(vm1)

		// vm1 must be destroyed (never left warm for reuse after unknown thief!).
		if e.alive(vm1.machine) {
			t.Fatal("stolen same_org_hourly VM 1 was kept warm for reuse")
		}
		// Job 1 must NOT be marked completed; it must now track vm2 and stay running!
		j1 := e.job(1)
		if j1.Status != core.RunnerJobRunning || j1.MachineID != vm2.machine || j1.LeaseID != vm2.jobID {
			t.Fatalf("job 1 = %+v, want running on vm2 (%s / %s)", j1, vm2.machine, vm2.jobID)
		}
		// Job 2 (which held vm2) was requeued and got a fresh VM (not vm1 and not vm2).
		j2 := e.job(2)
		if j2.Status.IsTerminal() || j2.MachineID == "" || j2.MachineID == vm1.machine || j2.MachineID == vm2.machine {
			t.Fatalf("job 2 = %+v, want placed on a fresh VM", j2)
		}
	})

	t.Run("job 1 failed on VM 2 while thief succeeded on VM 1", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm1 := e.queueBooted(1)
		vm2 := e.queueBooted(2)

		e.gh.mu.Lock()
		if e.gh.runners == nil {
			e.gh.runners = map[int64]string{}
		}
		e.gh.statuses[1] = "completed"
		e.gh.runners[1] = vm2.runner
		e.gh.conclusions = map[int64]string{1: "failure"}
		e.gh.mu.Unlock()

		// vm1 reports "completed" (thief succeeded) — must NOT corrupt job 1's status to completed!
		e.callback(vm1)

		if e.alive(vm1.machine) {
			t.Fatal("stolen VM 1 was kept alive")
		}
		if j1 := e.job(1); j1.Status != core.RunnerJobFailed {
			t.Fatalf("job 1 status = %s, want failed (not corrupted by VM 1 callback)", j1.Status)
		}
	})
}

// Fail-closed standalone VM reuse: a same_org_hourly VM whose lease was never positively
// confirmed to have run a trusted job (via webhook or GetWorkflowJob with matching RunnerName)
// must be destroyed on release rather than returned to the warm pool.
func TestStandaloneVMReuseFailsClosedWithoutConfirmation(t *testing.T) {
	t.Run("callback without webhook or runner_name confirmation destroys VM", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm := e.queueBooted(1)
		// fakeGH returns Status="in_progress", RunnerName="" (unverified).
		e.callback(vm)
		if e.alive(vm.machine) {
			t.Fatal("unverified same_org_hourly VM was kept warm for reuse")
		}
		e.event("queued", 2, "")
		if j2 := e.job(2); j2.MachineID == vm.machine {
			t.Fatal("job 2 reused an unverified VM")
		}
	})

	t.Run("completed webhook without runner_name destroys VM", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm := e.queueBooted(1)
		e.event("completed", 1, "")
		if e.alive(vm.machine) {
			t.Fatal("unverified same_org_hourly VM was kept warm after runnerless completed webhook")
		}
	})

	t.Run("GetWorkflowJob matching RunnerName confirms trusted job for reuse", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm := e.queueBooted(1)
		e.github(1, "completed", vm.runner)
		e.callback(vm)
		if !e.alive(vm.machine) {
			t.Fatal("confirmed trusted same_org_hourly VM was destroyed")
		}
		e.event("queued", 2, "")
		if j2 := e.job(2); j2.MachineID != vm.machine || j2.TierUsed != "hourly_reuse" {
			t.Fatalf("expected job 2 to reuse confirmed warm VM, got %+v", j2)
		}
	})

	t.Run("unheld untrusted webhook destroys warm VM", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		e.gh.origins[9] = forkOrigin
		e.event("queued", 9, "")
		vm := e.queueBooted(1)
		// Suppose lease was already released somehow before the untrusted webhook arrived.
		if err := e.mm.Release(e.ctx, vm.jobID, vm.machine, "completed", true); err != nil {
			t.Fatal(err)
		}
		if !e.alive(vm.machine) {
			t.Fatal("expected VM alive before untrusted webhook")
		}
		e.event("in_progress", 9, vm.runner)
		if e.alive(vm.machine) {
			t.Fatal("unheld warm VM was not destroyed after untrusted webhook")
		}
	})
}

// follow.go default: branch regression: when an active job arrives on a live runner whose
// previous holder was already cleared (holder == nil, held == true), the job must be attached
// to that live runner lease rather than detached, preserving CancelJob and VM callbacks.
func TestFollowDefaultRetainsActiveJobOnLiveRunner(t *testing.T) {
	t.Run("CancelJob reaches live runner after default branch attachment", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm1 := e.queueBooted(1)
		// Job 5 starts on vm1 before its queued webhook arrives -> holder (job 1) is requeued,
		// leaving vm1 live (held == true) with holder == nil.
		e.event("in_progress", 5, vm1.runner)
		e.pauseVMs(true)
		e.event("queued", 5, "")
		e.pauseVMs(false)
		// Now followLocked runs for active job 5 on live vm1 (holder == nil -> default: branch).
		e.event("in_progress", 5, vm1.runner)

		j5 := e.job(5)
		if j5.Status != core.RunnerJobRunning || j5.MachineID != vm1.machine || j5.LeaseID != vm1.jobID {
			t.Fatalf("job 5 not attached to live runner: %+v, want %s/%s", j5, vm1.machine, vm1.jobID)
		}
		if err := e.rm.CancelJob(e.ctx, e.org, j5.ID); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		if e.alive(vm1.machine) {
			t.Fatal("CancelJob did not destroy the live VM attached in default branch")
		}
	})

	t.Run("VM callback finishes active job attached in default branch", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		vm1 := e.queueBooted(1)
		e.event("in_progress", 5, vm1.runner)
		e.pauseVMs(true)
		e.event("queued", 5, "")
		e.pauseVMs(false)
		e.event("in_progress", 5, vm1.runner)

		e.callback(vm1)
		if j5 := e.job(5); j5.Status != core.RunnerJobCompleted {
			t.Fatalf("job 5 status = %s after VM callback, want completed", j5.Status)
		}
	})
}

func reserveCache(c *ghrunner.CacheProxy, token, key string) int {
	req := httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches", strings.NewReader(`{"key":"`+key+`","version":"v","cacheSize":1}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	return rec.Code
}

// A job can be placed on the same VM twice, once before another job took its runner and once
// after that one ended. The report of the first runner is not about the second.
func TestLateReportSparesTheSameJobsNextRunner(t *testing.T) {
	for _, status := range []string{"completed", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			e := newVMEnv(t, core.ReuseSameOrgHourly, false)
			vm := e.queueBooted(1)
			e.pauseVMs(true)
			e.event("queued", 2, "")
			e.event("in_progress", 2, vm.runner)
			e.pauseVMs(false)
			e.event("completed", 2, vm.runner)
			before := e.job(1)
			if before.MachineID != vm.machine || before.LeaseID == "" {
				t.Fatalf("job 1 is not on the warm VM: %+v", before)
			}
			e.github(1, "queued", "")
			if err := e.rm.CompleteJobFromMachine(e.ctx, vm.token, vm.jobID, status); err != nil {
				t.Fatal(err)
			}
			if j := e.job(1); j.Status != before.Status || j.LeaseID != before.LeaseID || !e.alive(vm.machine) {
				t.Fatalf("job 1 = %+v, its VM alive=%v", j, e.alive(vm.machine))
			}
			if claim, err := e.rm.ClaimJobForMachine(e.ctx, vm.token); err != nil || claim.Action != "run" || claim.Job.JobID == vm.jobID {
				t.Fatalf("claim: %+v %v", claim, err)
			}
		})
	}
}

// The runner a job was made for can still be busy with another job on the node the job is
// placed on again.
func TestJobReturnsToTheNodeOfItsTakenRunner(t *testing.T) {
	e := newStaticEnv(t)
	one := e.start(1)
	e.event("in_progress", 5, one) // the webhook that announced job 5 was missed
	second := e.job(1).LeaseID
	if second == "" || "berth-"+second == one {
		t.Fatalf("job 1 has no runner of its own again: %+v", e.job(1))
	}
	e.runs("berth-" + second)
	if j := e.job(1); j.Status != core.RunnerJobRunning {
		t.Fatalf("job 1 = %s: %s", j.Status, j.Error)
	}
	e.exit("berth-"+second, 0)
	e.waitFor(1, core.RunnerJobCompleted)
}

// A runner image that exits at once must not be started for ever.
func TestRunnersThatDoNotRunTheirJobAreGivenUp(t *testing.T) {
	const most = 3
	check := func(t *testing.T, e *vmEnv, started func() int) {
		t.Helper()
		if n := started(); n != 2 {
			t.Fatalf("%d runners before the first reconcile pass, want one more than the first", n)
		}
		for range 3 {
			e.rm.ReconcileOnce(e.ctx)
			started()
		}
		if n := started(); n != most {
			t.Fatalf("%d runners for a job none of them ran", n)
		}
		if j := e.job(1); j.Status != core.RunnerJobFailed || !strings.Contains(j.Error, "without running") {
			t.Fatalf("job 1 = %s: %q", j.Status, j.Error)
		}
	}
	t.Run("containers", func(t *testing.T) {
		e := newStaticEnv(t)
		e.agent.quit = true
		e.github(1, "queued", "")
		e.event("queued", 1, "")
		check(t, e.vmEnv, func() int {
			e.rm.Wait()
			e.agent.mu.Lock()
			defer e.agent.mu.Unlock()
			return len(e.agent.jobIDs)
		})
	})
	t.Run("VMs", func(t *testing.T) {
		e := newVMEnv(t, core.ReuseSameOrgHourly, false)
		e.github(1, "queued", "")
		vms := map[string]bool{}
		e.event("queued", 1, "")
		check(t, e, func() int {
			for {
				id := e.job(1).MachineID
				if id == "" || vms[id] {
					break
				}
				vms[id] = true
				e.callback(e.boot(id))
			}
			return len(vms)
		})
		for id := range vms {
			if e.alive(id) {
				t.Error("a VM is left")
			}
		}
	})
}

// A job can be on a runner no record holds: its record came after GitHub had started it. The
// reconciler finds it on every pass, and its time counts from the first.
func TestReconcileKeepsTheStartOfAJob(t *testing.T) {
	e := newVMEnv(t, core.ReuseSameOrgHourly, false)
	vm := e.queueBooted(1)
	e.event("in_progress", 5, vm.runner)
	e.event("queued", 5, "")
	e.github(5, "in_progress", vm.runner)
	for range 4 {
		e.rm.ReconcileOnce(e.ctx)
		e.advance(5 * time.Minute)
	}
	e.event("completed", 5, vm.runner)
	if j := e.job(5); j.Status != core.RunnerJobCompleted || j.BillableSeconds != 20*60 {
		t.Fatalf("job 5 = %s after %d s, want 20 minutes", j.Status, j.BillableSeconds)
	}
}

// Containers started before an upgrade are named after their job.
func TestCancelReachesAContainerOfAnEarlierRelease(t *testing.T) {
	e := newStaticEnv(t)
	e.start(1)
	e.advance(time.Minute)
	upgraded, err := ghrunner.New(ghrunner.Config{Store: e.db, GitHub: e.gh, Agents: e.agent, Machines: e.mm, Now: func() time.Time { return *e.clock.Load() }})
	if err != nil {
		t.Fatal(err)
	}
	j := e.job(1)
	if err := upgraded.CancelJob(e.ctx, e.org, j.ID); err != nil {
		t.Fatal(err)
	}
	e.agent.mu.Lock()
	defer e.agent.mu.Unlock()
	if !slices.Equal(e.agent.stopped, []string{j.LeaseID, j.ID}) {
		t.Fatalf("stopped %v, want %s and %s", e.agent.stopped, j.LeaseID, j.ID)
	}
}
