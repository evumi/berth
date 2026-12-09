package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// restartOrchestrator abandons e's orchestrator (a crash: its goroutines are released only at
// cleanup) and starts a new one on the same data dir and store.
func restartOrchestrator(t *testing.T, e *tenv, release func()) *Orchestrator {
	t.Helper()
	oldCancel, oldDone := e.cancel, e.done
	e.cancel = nil
	t.Cleanup(func() { release(); oldCancel(); <-oldDone })
	sched := scheduler.New(e.st.System(), nil)
	router := routing.NewRefresher(e.st, e.agents, sched, e.secrets, routing.Options{}, nil)
	o2, err := New(Config{DataDir: e.dir, PollInterval: 20 * time.Millisecond, RouteRetry: 10 * time.Millisecond},
		Deps{Store: e.st, Agents: e.agents, Placer: sched, Router: router, Secrets: e.secrets})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = o2.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return o2
}

// A panel restart during batch 2 of a rolling update, after batch 1 took over all traffic and
// the only old instance was stopped: recovery keeps the serving new instance routed (it
// passes a health check) and removes only the unrouted one, instead of leaving zero routed.
func TestCrashMidRollingKeepsServing(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_q", func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 1 })
	d1 := e.queue("svc_q", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	svc, _ := e.st.Org(e.org).Service(context.Background(), "svc_q")
	svc.Replicas = 2
	_ = e.st.Org(e.org).UpdateService(context.Background(), svc)
	block := make(chan struct{})
	var health atomic.Int32
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil && health.Add(1) == 2 {
			<-block // the panel dies while batch 2 is health-checked
			return nil, context.Canceled, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_q", nil)
	deadline := time.Now().Add(5 * time.Second)
	for health.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	for e.instances(d1.ID)[0].State != core.InstanceStopped && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if r := e.routed("svc_q"); r[d2.ID] != 1 || r[d1.ID] != 0 {
		t.Fatalf("before the crash: routed = %v", r)
	}
	e.agents.setHook(nil)
	healthBefore := len(e.agents.cmds("health"))
	o2 := restartOrchestrator(t, e, func() { close(block) })
	got := e.wait(d2.ID, core.DeployFailed)
	if r := e.routed("svc_q"); r[d2.ID] != 1 {
		t.Fatalf("after restart: routed = %v; new=%+v old=%+v", r, e.instances(d2.ID), e.instances(d1.ID))
	}
	if !strings.Contains(got.Error, "Partially rolled out: 1 new, 0 old serving") {
		t.Fatalf("message = %q", got.Error)
	}
	if len(e.agents.cmds("health")) == healthBefore {
		t.Fatal("the kept instance was not health-checked")
	}
	var unrouted *core.Instance
	for _, i := range e.instances(d2.ID) {
		if i.Weight == 0 {
			unrouted = &i
		}
	}
	if unrouted == nil || unrouted.State != core.InstanceFailed {
		t.Fatalf("unrouted batch-2 instance: %+v", unrouted)
	}
	// Removed at once (the nodes are connected); the kept one is not.
	if pending := append(o2.PendingCleanup("node1"), o2.PendingCleanup("node2")...); len(pending) != 0 {
		t.Fatalf("cleanup = %v", pending)
	}
	var removed []string
	for _, s := range e.agents.cmds("remove") {
		removed = append(removed, s.msg.GetRemove().GetContainerId())
	}
	kept := e.instances(d2.ID)
	for _, i := range kept {
		if i.Weight > 0 && slices.Contains(removed, i.ContainerID) {
			t.Fatalf("serving %s removed", i.ContainerID)
		}
	}
	if !slices.Contains(removed, unrouted.ContainerID) {
		t.Fatalf("removed = %v, want %s", removed, unrouted.ContainerID)
	}
}

// A serving instance that fails the recovery health check is removed like the others.
func TestCrashMidRollingRemovesUnhealthyServing(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_q", func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 1 })
	d1 := e.queue("svc_q", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	svc, _ := e.st.Org(e.org).Service(context.Background(), "svc_q")
	svc.Replicas = 2
	_ = e.st.Org(e.org).UpdateService(context.Background(), svc)
	block := make(chan struct{})
	var health atomic.Int32
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil && health.Add(1) == 2 {
			<-block
			return nil, context.Canceled, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_q", nil)
	deadline := time.Now().Add(5 * time.Second)
	for (health.Load() < 2 || e.instances(d1.ID)[0].State != core.InstanceStopped) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			res := okRes(m)
			res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: "connection refused"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	restartOrchestrator(t, e, func() { close(block) })
	got := e.wait(d2.ID, core.DeployFailed)
	if r := e.routed("svc_q"); len(r) != 0 {
		t.Fatalf("an unhealthy instance stayed routed: %v", r)
	}
	if !strings.Contains(got.Error, "nothing serves") {
		t.Fatalf("message = %q", got.Error)
	}
}

// One connected ingress whose Traefik never confirms must not stall the queue: rolling
// deployments do not wait for it inside their worker, so an unrelated deployment starts.
func TestUnconfirmedIngressDoesNotStallQueue(t *testing.T) {
	e := newTestEnv(t, 2)
	for i := range 5 {
		id := fmt.Sprintf("svc_r%d", i)
		e.service(id, func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 2 })
		d := e.queue(id, nil)
		e.wait(d.ID, core.DeployLive)
	}
	e.settle()
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	var ds []*core.Deployment
	for i := range 4 {
		ds = append(ds, e.queue(fmt.Sprintf("svc_r%d", i), nil))
	}
	other := e.queue("svc_r4", nil)
	e.wait(other.ID, core.DeployLive)
	for _, d := range ds {
		e.wait(d.ID, core.DeployLive)
	}
	// Nothing old was stopped while unconfirmed.
	if n := len(e.agents.cmds("stop")); n != 0 {
		t.Fatalf("%d old instance(s) stopped before the routes were confirmed", n)
	}
	e.agents.mu.Lock()
	e.agents.unconfirmed = false
	e.agents.mu.Unlock()
	e.settle()
	for i := range 5 {
		is, _ := e.st.Org(e.org).ServiceInstances(context.Background(), fmt.Sprintf("svc_r%d", i), e.env)
		for _, x := range is {
			if x.State == core.InstanceDraining {
				t.Fatalf("old instance not stopped after the routes were confirmed: %+v", x)
			}
		}
	}
}

// Past ConfirmTimeout the deployment is live with a warning, the old instances keep running
// (out of the routes), and the reconciler stops them once the ingress confirms.
func TestConfirmTimeoutKeepsOldUntilConfirmed(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = 50 * time.Millisecond })
	e.service("svc_k", nil)
	d1 := e.queue("svc_k", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	d2 := e.queue("svc_k", nil)
	e.wait(d2.ID, core.DeployLive)
	waitEvent(t, e, d2.ID, "keep running until they do")
	e.settle()
	if old := e.instances(d1.ID)[0]; old.State != core.InstanceDraining || len(e.agents.cmds("stop")) != 0 {
		t.Fatalf("old instance not kept: %+v", old)
	}
	if b, _ := os.ReadFile(filepath.Join(e.dir, "deploy-journal.json")); !strings.Contains(string(b), d2.ID) {
		t.Fatalf("journal dropped a deployment with kept instances: %s", b)
	}
	e.agents.mu.Lock()
	e.agents.unconfirmed = false
	e.agents.mu.Unlock()
	waitEvent(t, e, d2.ID, "stopped 1 previous instance(s) that were kept running")
	if old := e.instances(d1.ID)[0]; old.State != core.InstanceStopped {
		t.Fatalf("kept instance not stopped: %+v", old)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(filepath.Join(e.dir, "deploy-journal.json")); string(b) == "[]" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("journal entry not removed after the kept instances stopped")
}

// A recreate waiting for an ingress to confirm does not hold a worker slot.
func TestRecreateConfirmWaitReleasesWorker(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.Concurrency = 1 })
	e.service("svc_db", func(s *core.Service) { s.Strategy = core.StrategyRecreate })
	e.service("svc_web", nil)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	d2 := e.queue("svc_db", nil)
	waitEvent(t, e, d2.ID, "keeps running until every connected ingress node confirms")
	other := e.queue("svc_web", nil)
	// The other service gets a worker while the recreate waits. It has no earlier version
	// serving, so it too waits for the ingress before it is marked live.
	e.wait(other.ID, core.DeploySwitching)
	if st := e.dep(d2.ID).Status; st != core.DeploySwitching {
		t.Fatalf("recreate = %s", st)
	}
	e.agents.mu.Lock()
	e.agents.unconfirmed = false
	e.agents.mu.Unlock()
	e.wait(d2.ID, core.DeployLive)
	e.wait(other.ID, core.DeployLive)
}

// A truncated or garbled journal (a crash before the data reached the disk) must not keep the
// panel from starting: it is moved aside and recovery falls back to the store.
func TestCorruptJournalIsMovedAside(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "garbage": `[{"deployment_id":"dep_x",`} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.service("svc_j", nil)
			e.stop()
			ctx := context.Background()
			d := &core.Deployment{ID: "dep_active", ProjectID: e.proj, ServiceID: "svc_j", EnvironmentID: e.env, Status: core.DeployStarting, CreatedAt: time.Now()}
			_ = e.st.Org(e.org).CreateDeployment(ctx, d)
			path := filepath.Join(e.dir, "deploy-journal.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			e.start()
			e.wait(d.ID, core.DeployFailed)
			aside, _ := filepath.Glob(path + ".corrupt-*")
			if len(aside) != 1 {
				t.Fatalf("corrupt journal not moved aside: %v", aside)
			}
			if b, _ := os.ReadFile(aside[0]); string(b) != body {
				t.Fatalf("moved file = %q", b)
			}
		})
	}
}

// The journal is written durably: after a save the file parses and holds the entry.
func TestJournalSaveIsComplete(t *testing.T) {
	dir := t.TempDir()
	j, err := openJournal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.update("dep_1", func(e *journalEntry) { e.OrgID = "org1"; e.Serving = []string{"ins_a"} }); err != nil {
		t.Fatal(err)
	}
	j2, err := openJournal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if es := j2.entries(); len(es) != 1 || es[0].Serving[0] != "ins_a" {
		t.Fatalf("entries = %+v", es)
	}
	if _, err := os.Stat(filepath.Join(dir, "deploy-journal.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("temp file left: %v", err)
	}
}

// An agent reconnect that republishes an instance's port mid-deployment: the deployment's
// route writes (from copies read before the reconnect) must not put the old address back.
func TestHelloAddressSurvivesRouteSwitch(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_c", func(s *core.Service) { s.Strategy = core.StrategyCanary; s.Canary = 20 })
	d1 := e.queue("svc_c", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	old := e.instances(d1.ID)[0]
	n, _ := e.st.System().Node(context.Background(), "node1")
	var once atomic.Bool
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil && once.CompareAndSwap(false, true) {
			// The agent reconnects while the new instance is health-checked.
			e.o.OnHello(context.Background(), *n, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
				{InstanceId: old.ID, ContainerId: old.ContainerID, BackendAddr: "127.0.0.1:45678"},
			}})
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_c", nil)
	e.wait(d2.ID, core.DeployLive)
	got, _ := e.st.Org(e.org).Instance(context.Background(), old.ID)
	if got.BackendAddr != "127.0.0.1:45678" {
		t.Fatalf("the route switch put the old address back: %+v", got)
	}
	if got.Weight != 80 || got.State != core.InstanceHealthy {
		t.Fatalf("stable instance %+v", got)
	}
}
