package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// interruptedRestart seeds a deployment the previous panel process left in progress and
// restarts the orchestrator on a journal that names it. It returns once recovery handled it.
func interruptedRestart(t *testing.T, mut func(e *tenv, d *core.Deployment), after func(e *tenv)) (*tenv, *core.Deployment) {
	t.Helper()
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_rt", nil)
	e.stop()
	d := &core.Deployment{ID: "dep_interrupted", OrgID: e.org, ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env,
		Status: core.DeployStarting, Trigger: "push", CreatedBy: "usr1", Image: "nginx:1.27", CommitSHA: "abc1234", CommitMessage: "msg",
		CreatedAt: time.Now().Add(-time.Minute)}
	if mut != nil {
		mut(e, d)
	}
	if err := e.st.Org(e.org).CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	if after != nil {
		after(e)
	}
	writeJournal(t, e, journalEntry{OrgID: e.org, DeploymentID: d.ID, ServiceID: "svc_rt", EnvID: e.env})
	e.start()
	waitRecovered(e)
	return e, d
}

func writeJournal(t *testing.T, e *tenv, je journalEntry) {
	t.Helper()
	b, _ := json.Marshal([]journalEntry{je})
	if err := os.WriteFile(filepath.Join(e.dir, "deploy-journal.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitRecovered waits for recovery to finish: the journal entry goes once recoverOne
// returned, so the retry (if any) exists by then.
func waitRecovered(e *tenv) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(filepath.Join(e.dir, "deploy-journal.json")); string(b) == "[]" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *tenv) retriesOf(id string) []core.Deployment {
	ds, err := e.st.Org(e.org).Deployments(context.Background(), "svc_rt", e.env, 20)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []core.Deployment
	for _, d := range ds {
		if d.RollbackOf == id && d.Trigger == core.TriggerRestartRetry {
			out = append(out, d)
		}
	}
	return out
}

func TestRecoveryRetriesInterruptedDeploymentOnce(t *testing.T) {
	e, d := interruptedRestart(t, nil, nil)
	rs := e.retriesOf(d.ID)
	if len(rs) != 1 {
		t.Fatalf("retries = %d", len(rs))
	}
	r := rs[0]
	if r.Image != "nginx:1.27" || r.CommitSHA != "abc1234" || r.CreatedBy != "usr1" || r.IsRelease() {
		t.Fatalf("retry = %+v", r)
	}
	e.wait(r.ID, core.DeployLive)
	if got := e.dep(d.ID); got.Status != core.DeployFailed || got.Error != interruptedMessage(0, 0, false, false, true) {
		t.Fatalf("original = %s %q", got.Status, got.Error)
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "Re-queued as "+r.ID+" after the panel restart") {
		t.Fatalf("original events:\n%s", ev)
	}
	if ev := e.events(r.ID); !strings.Contains(ev, "Retry of "+d.ID+", interrupted by a panel restart") {
		t.Fatalf("retry events:\n%s", ev)
	}
}

// A first deployment has no previous version to keep serving; the message says so and that
// the retry is queued. A deployment that is not retried does not promise one.
func TestInterruptedMessageVariants(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		kept, oldServing      int
		earlier, stopped, ret bool
		want, notWant         string
	}{
		{"first deployment, retried", 0, 0, false, false, true, "There was no earlier version, so nothing serves yet. The deployment will be retried once.", "keeps serving"},
		{"first deployment, not retried", 0, 0, false, false, false, "There was no earlier version, so nothing serves yet.", "retried"},
		{"previous serves, retried", 0, 1, true, false, true, "the previous version keeps serving. The deployment will be retried once.", "no earlier version"},
		{"previous serves, not retried", 0, 2, true, false, false, restartMsg, "retried"},
		{"previous stopped by the run", 0, 0, true, true, true, "the previous version had already been stopped, so nothing serves until a deployment succeeds. The deployment will be retried once.", "keeps serving"},
		{"earlier version not serving", 0, 0, true, false, false, "no earlier version is serving, so nothing serves", "keeps serving"},
		{"partially kept", 2, 1, true, false, false, "2 new instance(s) that were already serving", "retried"},
	} {
		got := interruptedMessage(tc.kept, tc.oldServing, tc.earlier, tc.stopped, tc.ret)
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.notWant) {
			t.Errorf("%s: %q (want %q, not %q)", tc.name, got, tc.want, tc.notWant)
		}
	}
}

// The failure text of a first deployment cut off by a restart, end to end through recovery.
func TestRecoveryFirstDeploymentMessage(t *testing.T) {
	e, d := interruptedRestart(t, nil, nil)
	got := e.dep(d.ID).Error
	if strings.Contains(got, "keeps serving") || !strings.Contains(got, "no earlier version") || !strings.Contains(got, "retried once") {
		t.Fatalf("error = %q", got)
	}
}

func TestRecoveryRetriesStaticBundle(t *testing.T) {
	e, d := interruptedRestart(t, func(e *tenv, d *core.Deployment) {
		d.Image, d.StaticBundleID, d.StaticBundleSHA256, d.StaticBundleSize, d.StaticFileCount = "", "dep_interrupted", "sha", 10, 2
		d.StaticStorageBackend, d.StaticStorageKey, d.StaticRulesJSON = "local", "key", "{}"
	}, nil)
	rs := e.retriesOf(d.ID)
	if len(rs) != 1 || rs[0].StaticBundleSHA256 != "sha" || rs[0].StaticStorageKey != "key" || rs[0].StaticRulesJSON != "{}" {
		t.Fatalf("retries = %+v", rs)
	}
}

func TestRecoveryDoesNotRetry(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		mut   func(e *tenv, d *core.Deployment)
		after func(e *tenv)
	}{
		{"cancelled", func(e *tenv, d *core.Deployment) { d.Status = core.DeployCancelled }, nil},
		{"no artifact", func(e *tenv, d *core.Deployment) { d.Image = "" }, nil},
		{"already a retry", func(e *tenv, d *core.Deployment) { d.Trigger = core.TriggerRestartRetry; d.RollbackOf = "dep_earlier" }, nil},
		{"superseded", nil, func(e *tenv) {
			n := &core.Deployment{ID: "dep_newer", ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env, Status: core.DeployFailed, CreatedAt: time.Now().Add(-time.Second)}
			if err := e.st.Org(e.org).CreateDeployment(ctx, n); err != nil {
				t.Fatal(err)
			}
		}},
		{"paused", nil, func(e *tenv) {
			if err := e.st.Org(e.org).SetServicePaused(ctx, "svc_rt", time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"deleting", nil, func(e *tenv) {
			if err := e.st.Org(e.org).MarkServiceDeleting(ctx, "svc_rt"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := interruptedRestart(t, tc.mut, tc.after)
			assertNoRetry(t, e)
		})
	}
	t.Run("partially kept", func(t *testing.T) {
		e := interruptedKept(t)
		assertNoRetry(t, e)
	})
}

func assertNoRetry(t *testing.T, e *tenv) {
	t.Helper()
	ds, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_rt", e.env, 20)
	for _, x := range ds {
		if x.Trigger == core.TriggerRestartRetry && x.RollbackOf != "dep_earlier" {
			t.Fatalf("unexpected retry deployment %s", x.ID)
		}
	}
}

// interruptedKept is a run whose new instance already served traffic and passes its health
// check: recovery keeps it ("partially rolled out"), so nothing is retried.
func interruptedKept(t *testing.T) *tenv {
	t.Helper()
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_rt", nil)
	e.stop()
	d := &core.Deployment{ID: "dep_interrupted", OrgID: e.org, ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env,
		Status: core.DeploySwitching, Trigger: "push", Image: "nginx:1.27", CreatedAt: time.Now().Add(-time.Minute)}
	if err := e.st.Org(e.org).CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	nw := &core.Instance{ID: "ins_keep", DeploymentID: d.ID, ServiceID: "svc_rt", EnvironmentID: e.env, NodeID: "node1", ContainerID: "ctr-keep", BackendAddr: "127.0.0.1:39999", State: core.InstanceHealthy, Weight: 100}
	if err := e.st.Org(e.org).CreateInstance(ctx, nw); err != nil {
		t.Fatal(err)
	}
	writeJournal(t, e, journalEntry{OrgID: e.org, DeploymentID: d.ID, ServiceID: "svc_rt", EnvID: e.env, New: []string{nw.ID}, Serving: []string{nw.ID}})
	e.start()
	got := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "Partially rolled out") {
		t.Fatalf("error = %q (the new instance was not kept)", got.Error)
	}
	e.settle()
	return e
}

// Graceful panel shutdown (runCtx cancelled while a deployment is in flight) must queue a
// restart-retry deployment just like crash recovery, and the retry goes live after restart.
func TestGracefulShutdownQueuesRestartRetry(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_rt", nil)
	inHealth := make(chan struct{})
	var once bool
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil && !once {
			once = true
			close(inHealth)
			e.o.mu.Lock()
			rctx := e.o.runCtx
			e.o.mu.Unlock()
			<-rctx.Done()
			return nil, rctx.Err(), true
		}
		return nil, nil, false
	})
	d := e.queue("svc_rt", nil)
	select {
	case <-inHealth:
	case <-time.After(5 * time.Second):
		t.Fatal("deployment did not reach health check")
	}
	e.stop()
	got := e.dep(d.ID)
	if got.Status != core.DeployFailed || !strings.Contains(got.Error, "The deployment will be retried once.") {
		t.Fatalf("original after graceful shutdown = %s %q", got.Status, got.Error)
	}
	rs := e.retriesOf(d.ID)
	if len(rs) != 1 || rs[0].Trigger != core.TriggerRestartRetry || rs[0].RollbackOf != d.ID {
		t.Fatalf("retries = %+v, want one restart-retry", rs)
	}
	if b, _ := os.ReadFile(filepath.Join(e.dir, "deploy-journal.json")); string(b) != "[]" {
		t.Fatalf("journal not cleared after terminal shutdown write: %s", string(b))
	}
	e.agents.setHook(nil)
	e.start()
	e.wait(rs[0].ID, core.DeployLive)
}

// More than 20 failed deployments after a live one must not hide the live version from
// hadEarlierVersionWith.
func TestHadEarlierVersionChecksLiveDeploymentBeyond20Failures(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	ctx := context.Background()
	e.service("svc_rt", nil)
	os := e.st.Org(e.org)
	base := time.Now().Add(-time.Hour)
	if err := os.CreateDeployment(ctx, &core.Deployment{
		ID: "dep_live_old", OrgID: e.org, ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env,
		Status: core.DeployLive, Image: "nginx:1.26", CreatedAt: base,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 25 {
		if err := os.CreateDeployment(ctx, &core.Deployment{
			ID: fmt.Sprintf("dep_fail_%02d", i), OrgID: e.org, ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env,
			Status: core.DeployFailed, Image: "nginx:1.27", CreatedAt: base.Add(time.Duration(i+1) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	cur := &core.Deployment{
		ID: "dep_cur", OrgID: e.org, ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env,
		Status: core.DeployStarting, Image: "nginx:1.27", CreatedAt: base.Add(time.Minute),
	}
	if err := os.CreateDeployment(ctx, cur); err != nil {
		t.Fatal(err)
	}
	// Pass only the newest 20 deployments (all failed) to prove LiveDeployment is consulted.
	ds, err := os.Deployments(ctx, "svc_rt", e.env, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !e.o.hadEarlierVersionWith(ctx, os, cur, ds, nil) {
		t.Fatal("hadEarlierVersionWith returned false despite a live deployment older than 20 failures")
	}
}

type failRetryCreateStore struct{ store.Store }
type failRetryCreateOrg struct{ store.OrgStore }

func (s failRetryCreateStore) Org(id string) store.OrgStore {
	return failRetryCreateOrg{s.Store.Org(id)}
}
func (s failRetryCreateStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(tx store.Store) error { return fn(failRetryCreateStore{tx}) })
}
func (o failRetryCreateOrg) CreateDeployment(ctx context.Context, d *core.Deployment) error {
	if d.Trigger == core.TriggerRestartRetry {
		return errors.New("injected create failure")
	}
	return o.OrgStore.CreateDeployment(ctx, d)
}

// If queueing the retry deployment fails inside the transaction, recoverOne still marks the
// original deployment failed and does not promise a retry in its error text.
func TestRecoverOneDoesNotPromiseRetryWhenCreateFails(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_rt", nil)
	e.stop()
	ctx := context.Background()
	d := &core.Deployment{
		ID: "dep_fail_retry", OrgID: e.org, ProjectID: e.proj, ServiceID: "svc_rt", EnvironmentID: e.env,
		Status: core.DeployStarting, Trigger: "push", Image: "nginx:1.27", CreatedAt: time.Now().Add(-time.Minute),
	}
	if err := e.st.Org(e.org).CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	e.o.store = failRetryCreateStore{e.st}
	e.o.recoverOne(ctx, journalEntry{OrgID: e.org, DeploymentID: d.ID, ServiceID: "svc_rt", EnvID: e.env})
	got := e.dep(d.ID)
	if got.Status != core.DeployFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
	if strings.Contains(got.Error, "retried") {
		t.Fatalf("promised a retry after CreateDeployment failed: %q", got.Error)
	}
	assertNoRetry(t, e)
}
