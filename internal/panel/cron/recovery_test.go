package cron

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type recoveryAgents struct {
	*fakeAgents
	mu               sync.Mutex
	state            *agentpb.JobStatus
	err              error
	inspectError     string
	lostRunReply     bool
	failedRunReply   bool
	missingRunResult bool
	lostHTTPReply    bool
	inspects         []*agentpb.InspectJob
	nodes            []string
	checked          chan struct{}
}

func (f *recoveryAgents) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if inspect := cmd.GetInspectJob(); inspect != nil {
		f.mu.Lock()
		f.inspects = append(f.inspects, inspect)
		f.nodes = append(f.nodes, node)
		state, err, message := f.state, f.err, f.inspectError
		f.mu.Unlock()
		select {
		case f.checked <- struct{}{}:
		default:
		}
		return &agentpb.CommandResult{Ok: message == "", Error: message, Result: &agentpb.CommandResult_JobStatus{JobStatus: state}}, err
	}
	if cancel := cmd.GetCancelJob(); cancel != nil {
		f.mu.Lock()
		f.state = &agentpb.JobStatus{State: "completed", Result: &agentpb.RunJobResult{Cancelled: true, ExitCode: -1}}
		f.mu.Unlock()
	}
	res, err := f.fakeAgents.Send(ctx, node, cmd)
	if cmd.GetRunJob() != nil && (f.lostRunReply || f.failedRunReply || f.missingRunResult) {
		f.mu.Lock()
		f.state = &agentpb.JobStatus{State: "completed", Result: res.GetRunJob()}
		f.mu.Unlock()
		if f.failedRunReply {
			return &agentpb.CommandResult{Error: "the journal could not be read after the container ran"}, nil
		}
		if f.missingRunResult {
			return &agentpb.CommandResult{Ok: true}, nil
		}
		return nil, errors.New("connection lost after the job committed its effect")
	}
	if cmd.GetInvokeHttp() != nil && f.lostHTTPReply {
		return nil, errors.New("connection lost after the handler ran")
	}
	return res, err
}

func recoveryWorld(t *testing.T) (*world, *recoveryAgents) {
	w := newWorld(t)
	f := &recoveryAgents{fakeAgents: w.agents, checked: make(chan struct{}, 16)}
	w.m.Agents = f
	w.m.recoveryInterval = time.Millisecond
	must(t, w.st.System().UpsertNode(context.Background(), &core.Node{ID: "original-node", Name: "original-node", Status: core.NodeOffline}))
	return w, f
}

func previousRun(t *testing.T, w *world, j *Job, kind string) *store.CronRun {
	t.Helper()
	r := &store.CronRun{JobID: j.ID, EnvironmentID: w.prod, Trigger: store.TriggerSchedule, Status: store.RunRunning,
		NodeID: "original-node", ExecutionKind: kind, DeploymentID: "original-deployment", TimeoutSeconds: 300, StartedAt: w.clock}
	must(t, w.os.CreateCronRun(context.Background(), r, time.Time{}))
	return r
}

func TestLostCommandResponseReconcilesWithoutExecutingAgain(t *testing.T) {
	w, f := recoveryWorld(t)
	f.lostRunReply = true
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r, err := w.m.RunNow(context.Background(), w.org, w.project, j.ID, w.prod, "usr_a")
	must(t, err)
	w.m.Dispatch(context.Background())
	got := w.wait(t, j.ID, store.RunSucceeded)
	w.m.wg.Wait()
	if got.ID != r.ID || got.ExecutionKind != "command" || got.DeploymentID != "dep_1" {
		t.Fatalf("identity %+v", got)
	}
	f.fakeAgents.mu.Lock()
	jobs := append([]*agentpb.RunJob(nil), f.jobs...)
	f.fakeAgents.mu.Unlock()
	if len(jobs) != 1 || !jobs[0].GetRecoverable() {
		t.Fatalf("dispatches %+v", jobs)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inspects) != 1 || f.inspects[0].GetRunId() != r.ID || f.inspects[0].GetOrgId() != w.org {
		t.Fatalf("inspects %+v", f.inspects)
	}
	w.orch.mu.Lock()
	defer w.orch.mu.Unlock()
	if len(w.orch.queued) != 1 {
		t.Fatalf("completed evidence not queued for cleanup: %v", w.orch.queued)
	}
}

func TestUnconfirmedCommandReplyReconcilesBeforeFinalizing(t *testing.T) {
	for _, mode := range []string{"error-response", "missing-result"} {
		t.Run(mode, func(t *testing.T) {
			w, f := recoveryWorld(t)
			f.failedRunReply, f.missingRunResult = mode == "error-response", mode == "missing-result"
			j := w.job(t, "cleanup", "@daily", cmdTarget)
			_, err := w.m.RunNow(context.Background(), w.org, w.project, j.ID, w.prod, "usr_a")
			must(t, err)
			w.m.Dispatch(context.Background())
			w.wait(t, j.ID, store.RunSucceeded)
			w.m.wg.Wait()
			if len(f.jobs) != 1 || len(f.inspects) != 1 {
				t.Fatalf("dispatches=%d inspections=%d", len(f.jobs), len(f.inspects))
			}
			w.orch.mu.Lock()
			defer w.orch.mu.Unlock()
			if len(w.orch.queued) != 1 {
				t.Fatalf("cleanup before confirmed result: %v", w.orch.queued)
			}
		})
	}
}

func TestRecoveryUsesOriginalExecutionAfterDefinitionAndDeploymentChange(t *testing.T) {
	w, f := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "command")
	changed, err := w.os.CronJob(context.Background(), j.ID)
	must(t, err)
	changed.Kind, changed.Command, changed.Path, changed.Method = "http", nil, "/new-target", "POST"
	must(t, w.os.UpdateCronJob(context.Background(), changed))
	f.state = &agentpb.JobStatus{State: "completed", Result: &agentpb.RunJobResult{ExitCode: 7}}
	w.m.Recover(context.Background())
	got := w.wait(t, j.ID, store.RunFailed)
	w.m.wg.Wait()
	if got.ExitCode == nil || *got.ExitCode != 7 || got.DeploymentID != r.DeploymentID || got.ExecutionKind != "command" {
		t.Fatalf("recovered %+v", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.nodes) != 1 || f.nodes[0] != "original-node" || len(f.jobs) != 0 || len(f.invokes) != 0 {
		t.Fatalf("recovery moved the execution: %v", f.nodes)
	}
}

func TestRunningRecoverySurvivesAnotherPanelRestartAndHello(t *testing.T) {
	w, f := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "command")
	f.state = &agentpb.JobStatus{State: "running"}
	ctx, cancel := context.WithCancel(context.Background())
	w.m.OnHello(ctx, r.NodeID, &agentpb.Hello{Jobs: []*agentpb.RunningJob{{RunId: r.ID, OrgId: w.org}}})
	w.m.Recover(ctx)
	select {
	case <-f.checked:
	case <-time.After(time.Second):
		t.Fatal("not inspected")
	}
	cancel()
	w.m.cancelAll()
	w.m.wg.Wait()
	got, err := w.os.CronRun(context.Background(), r.ID)
	must(t, err)
	if got.Status != store.RunRecovering || len(w.orch.removed) != 0 || len(w.orch.queued) != 0 {
		t.Fatalf("lost live execution: %+v", got)
	}
	f.mu.Lock()
	f.state = &agentpb.JobStatus{State: "completed", Result: &agentpb.RunJobResult{ExitCode: 0}}
	f.mu.Unlock()
	w.m = &Manager{Store: w.st, Agents: f, Orch: w.orch, Box: fakeBox{}, Now: func() time.Time { return w.clock }, recoveryInterval: time.Millisecond}
	w.m.Recover(context.Background())
	w.wait(t, j.ID, store.RunSucceeded)
	w.m.wg.Wait()
	if len(f.jobs) != 0 {
		t.Fatal("recovery dispatched another RunJob")
	}
}

func TestOfflineRecoveryRemainsPendingWithoutDeletingEvidence(t *testing.T) {
	w, f := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "command")
	f.err = errors.New("node is offline")
	ctx, cancel := context.WithCancel(context.Background())
	w.m.Recover(ctx)
	select {
	case <-f.checked:
	case <-time.After(time.Second):
		t.Fatal("not inspected")
	}
	cancel()
	w.m.cancelAll()
	w.m.wg.Wait()
	got, err := w.os.CronRun(context.Background(), r.ID)
	must(t, err)
	if got.Status != store.RunRecovering || got.Finished() || len(w.orch.queued) != 0 || len(f.jobs) != 0 {
		t.Fatalf("offline execution %+v", got)
	}
}

// A node that never comes back must not hold the job's overlap check forever.
func TestRecoveryGivesUpOnALostNode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(w *world)
	}{
		{"removed", func(w *world) { must(t, w.st.System().DeleteNode(context.Background(), "original-node")) }},
		{"away past the timeout", func(w *world) { w.clock = w.clock.Add(300*time.Second + recoverGiveUp + time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, f := recoveryWorld(t)
			j := w.job(t, "cleanup", "@daily", cmdTarget)
			r := previousRun(t, w, j, "command")
			f.err = errors.New("node is offline")
			tc.setup(w)
			w.m.Recover(context.Background())
			w.wait(t, j.ID, store.RunResultUnknown)
			w.m.wg.Wait()
			if len(f.jobs) != 0 {
				t.Fatal("the run was sent again")
			}
			got, err := w.os.CronRun(context.Background(), r.ID)
			must(t, err)
			if !got.Finished() {
				t.Fatalf("run %+v", got)
			}
		})
	}
}

func TestTemporaryAgentInspectionFailureDoesNotBecomeUnknown(t *testing.T) {
	w, f := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	previousRun(t, w, j, "command")
	f.inspectError = "Docker socket temporarily unavailable"
	ctx := t.Context()
	w.m.Recover(ctx)
	select {
	case <-f.checked:
	case <-time.After(time.Second):
		t.Fatal("not inspected")
	}
	f.mu.Lock()
	f.inspectError = ""
	f.state = &agentpb.JobStatus{State: "completed", Result: &agentpb.RunJobResult{ExitCode: 0}}
	f.mu.Unlock()
	w.wait(t, j.ID, store.RunSucceeded)
	w.m.wg.Wait()
}

func TestMemoryStoreRejectsExecutionChangesAndPreservesCancellation(t *testing.T) {
	w, _ := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "command")
	r.CancelRequested = true
	must(t, w.os.UpdateCronRun(context.Background(), r, store.RunRunning))
	r.CancelRequested, r.Status = false, store.RunRecovering
	must(t, w.os.UpdateCronRun(context.Background(), r, store.RunRunning))
	got, err := w.os.CronRun(context.Background(), r.ID)
	must(t, err)
	if !got.CancelRequested || got.Finished() {
		t.Fatalf("state %+v", got)
	}
	r.NodeID = "different-node"
	if err := w.os.UpdateCronRun(context.Background(), r, store.RunRecovering); err == nil {
		t.Fatal("execution changed")
	}
}

func TestRemovedJobReleasesRetainedRecoveryEvidence(t *testing.T) {
	w, f := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "command")
	f.state = &agentpb.JobStatus{State: "running"}
	w.m.Recover(context.Background())
	select {
	case <-f.checked:
	case <-time.After(time.Second):
		t.Fatal("not inspected")
	}
	must(t, w.os.DeleteCronJob(context.Background(), j.ID))
	w.m.wg.Wait()
	w.orch.mu.Lock()
	defer w.orch.mu.Unlock()
	if len(w.orch.queued) != 1 || w.orch.queued[0] != r.NodeID+"/"+r.ID {
		t.Fatalf("retained deleted job: %v", w.orch.queued)
	}
}

func TestPersistedCancellationSurvivesRestart(t *testing.T) {
	w, f := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "command")
	r.CancelRequested = true
	must(t, w.os.UpdateCronRun(context.Background(), r, store.RunRunning))
	f.state = &agentpb.JobStatus{State: "running"}
	w.m.Recover(context.Background())
	w.wait(t, j.ID, store.RunCancelled)
	w.m.wg.Wait()
	f.fakeAgents.mu.Lock()
	defer f.fakeAgents.mu.Unlock()
	if len(f.cancelled) != 1 || f.cancelled[0] != r.ID {
		t.Fatalf("cancellations %v", f.cancelled)
	}
}

func TestUnknownRecoveryAndHTTPReplyLossNeverReplay(t *testing.T) {
	for _, kind := range []string{"command", "http"} {
		t.Run(kind, func(t *testing.T) {
			w, f := recoveryWorld(t)
			j := w.job(t, "cleanup", "@daily", cmdTarget)
			previousRun(t, w, j, kind)
			f.state = &agentpb.JobStatus{State: "unknown"}
			w.m.Recover(context.Background())
			w.wait(t, j.ID, store.RunResultUnknown)
			w.m.wg.Wait()
			if len(f.jobs) != 0 || len(f.invokes) != 0 {
				t.Fatal("unknown execution was sent again")
			}
		})
	}
	w, f := recoveryWorld(t)
	f.lostHTTPReply = true
	j := w.job(t, "http", "@daily", Target{Kind: "http", Method: "POST", Path: "/task"})
	_, err := w.m.RunNow(context.Background(), w.org, w.project, j.ID, w.prod, "usr_a")
	must(t, err)
	w.m.Dispatch(context.Background())
	w.wait(t, j.ID, store.RunResultUnknown)
	w.m.wg.Wait()
	if len(f.invokes) != 1 {
		t.Fatalf("HTTP invocations %d", len(f.invokes))
	}
}

// flakyStore fails the write that finishes a run, `fail` times (SQLITE_BUSY, a Postgres failover).
type flakyStore struct {
	store.Store
	fail *atomic.Int32
	read *atomic.Int32
}
type flakyOrg struct {
	store.OrgStore
	f flakyStore
}

func (f flakyStore) Org(id string) store.OrgStore { return flakyOrg{f.Store.Org(id), f} }
func (o flakyOrg) UpdateCronRun(ctx context.Context, r *store.CronRun, from ...string) error {
	if r.Finished() && o.f.fail.Add(-1) >= 0 {
		return errors.New("database is locked (5) (SQLITE_BUSY)")
	}
	return o.OrgStore.UpdateCronRun(ctx, r, from...)
}
func (o flakyOrg) CronRun(ctx context.Context, id string) (*store.CronRun, error) {
	if o.f.read.Add(-1) >= 0 {
		return nil, errors.New("database is locked (5) (SQLITE_BUSY)")
	}
	return o.OrgStore.CronRun(ctx, id)
}

// One failed store call ends the observer of a run early. Dispatch must take the run over
// again; left unfinished, it would make every later slot of its job skipped.
func TestTransientStoreErrorDoesNotStopTheJob(t *testing.T) {
	httpTarget := Target{Kind: "http", Path: "/x", Method: "GET"}
	for _, tc := range []struct {
		name                  string
		target                Target
		failWrites, failReads int32
	}{
		{"command, final write fails", cmdTarget, 1, 0},
		{"command, observer read fails", cmdTarget, 0, 1},
		{"http, final write fails", httpTarget, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, f := recoveryWorld(t)
			f.lostRunReply = tc.failReads > 0
			fail, read := &atomic.Int32{}, &atomic.Int32{}
			fail.Store(tc.failWrites)
			read.Store(tc.failReads)
			ctx := context.Background()
			w.clock = time.Date(2026, 10, 26, 9, 59, 40, 0, time.UTC)
			j := w.job(t, "every-minute", "* * * * *", tc.target)
			w.m.Store = flakyStore{w.st, fail, read}
			w.clock = time.Date(2026, 10, 26, 10, 0, 1, 0, time.UTC)
			w.m.Evaluate(ctx, w.clock)
			w.m.Dispatch(ctx)
			w.m.wg.Wait()
			if n := w.runs(t, j.ID); len(n) != 1 || n[0].Finished() {
				t.Fatalf("setup: the store error did not leave the run unfinished: %+v", n)
			}
			for range 3 {
				w.m.Dispatch(ctx)
				w.m.wg.Wait()
				w.clock = w.clock.Add(time.Minute)
				w.m.Evaluate(ctx, w.clock)
			}
			w.m.Dispatch(ctx)
			w.m.wg.Wait()
			runs := w.runs(t, j.ID)
			if len(runs) != 4 {
				t.Fatalf("runs = %d, want 4", len(runs))
			}
			for _, r := range runs {
				if !r.Finished() || r.Status == store.RunSkipped {
					t.Errorf("run %s is %s", r.ID, r.Status)
				}
			}
		})
	}
}

// Dispatch also sees the runs this panel is still waiting for; those stay with their observer.
func TestDispatchLeavesObservedRunsAlone(t *testing.T) {
	w, _ := recoveryWorld(t)
	j := w.job(t, "cleanup", "@daily", cmdTarget)
	r := previousRun(t, w, j, "http") // unobserved, it would be closed as result_unknown
	w.m.init()
	w.m.mu.Lock()
	w.m.active[r.ID] = &activeRun{id: r.ID, project: w.project}
	w.m.mu.Unlock()
	w.m.Dispatch(context.Background())
	if got := w.runs(t, j.ID); got[0].Status != store.RunRunning {
		t.Fatalf("an observed run became %s", got[0].Status)
	}
	w.m.mu.Lock()
	delete(w.m.active, r.ID)
	w.m.mu.Unlock()
	w.m.Dispatch(context.Background())
	if got := w.runs(t, j.ID); got[0].Status != store.RunResultUnknown {
		t.Fatalf("an unobserved run stayed %s", got[0].Status)
	}
}
