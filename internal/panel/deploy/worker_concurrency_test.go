package deploy

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// workerAgentLedger records actual simulated agent start/stop state, not just the
// deployment status: a Live row alone would miss old/new process overlap.
type workerAgentLedger struct {
	e          *tenv
	mu         sync.Mutex
	volumes    map[string][]string
	max        map[string]int
	violations []string
	beforeStop func(string) *agentpb.CommandResult
}

func installWorkerLedger(e *tenv) *workerAgentLedger {
	l := &workerAgentLedger{e: e, volumes: map[string][]string{}, max: map[string]int{}}
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if b := m.GetBuild(); b != nil {
			e.agents.emit(m.RequestId, &agentpb.LogChunk{Eof: true})
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Build{Build: &agentpb.BuildResult{Image: b.Image, CommitSha: b.WorkerRevision, WorkerLockfile: "concurrency-test-lock", Builder: "worker"}}}, nil, true
		}
		if stop := m.GetStop(); stop != nil {
			l.mu.Lock()
			callback := l.beforeStop
			l.mu.Unlock()
			if callback != nil {
				if response := callback(stop.ContainerId); response != nil {
					return response, nil, true
				}
			}
		}
		if run := m.GetRun(); run != nil {
			l.mu.Lock()
			defer l.mu.Unlock()
			e.agents.mu.Lock()
			defer e.agents.mu.Unlock()
			id := "ctr-" + run.InstanceId
			for _, volume := range run.Volumes {
				l.volumes[id] = append(l.volumes[id], volume.Name)
			}
			e.agents.running[id] = true
			for _, volume := range run.Volumes {
				active := 0
				for cid, volumes := range l.volumes {
					if !e.agents.running[cid] {
						continue
					}
					for _, name := range volumes {
						if name == volume.Name {
							active++
						}
					}
				}
				if active > l.max[volume.Name] {
					l.max[volume.Name] = active
				}
				if active > 1 {
					l.violations = append(l.violations, fmt.Sprintf("%s: %d active containers", volume.Name, active))
				}
			}
			e.agents.port++
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Run{Run: &agentpb.RunContainerResult{ContainerId: id, BackendAddr: fmt.Sprintf("127.0.0.1:%d", e.agents.port)}}}, nil, true
		}
		return nil, nil, false
	})
	return l
}

func workerConcurrencySetup(t *testing.T) (*tenv, *workerAgentLedger, []string) {
	t.Helper()
	e := newTestEnv(t, 1)
	e.service("svc_worker_concurrency", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceWorker}
		s.Port = 3000
		s.Replicas = 1
		s.Stateful = true
		s.Strategy = core.StrategyRecreate
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	revisions := make([]string, 8)
	previous := ""
	for i := range revisions {
		revisions[i] = fmt.Sprintf("worker-revision-%d", i)
		d := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_worker_concurrency", Revision: revisions[i], Database: "sqlite", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: fmt.Sprintf("export function GET(){return %d}", i)}}}
		if err := e.st.Org(e.org).PutWorkerDocument(context.Background(), d, previous); err != nil {
			t.Fatal(err)
		}
		previous = d.Revision
	}
	return e, installWorkerLedger(e), revisions
}

func TestWorkerConcurrentPublishesSerializeReplacementAndIsolatePreview(t *testing.T) {
	e, ledger, revisions := workerConcurrencySetup(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	initial := e.queue("svc_worker_concurrency", func(d *core.Deployment) { d.CommitSHA = revisions[0] })
	e.wait(initial.ID, core.DeployLive)
	e.settle()
	oldContainer := e.instances(initial.ID)[0].ContainerID
	stopEntered, releaseStop := make(chan struct{}), make(chan struct{})
	var once sync.Once
	ledger.mu.Lock()
	ledger.beforeStop = func(cid string) *agentpb.CommandResult {
		if cid == oldContainer {
			once.Do(func() { close(stopEntered); <-releaseStop })
		}
		return nil
	}
	ledger.mu.Unlock()
	// Always release a blocked fake command before cleanup shuts down the orchestrator.
	defer func() {
		select {
		case <-releaseStop:
		default:
			close(releaseStop)
		}
	}()
	replacing := e.queue("svc_worker_concurrency", func(d *core.Deployment) { d.CommitSHA = revisions[1] })
	select {
	case <-stopEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement never reached old-container stop")
	}

	// Simultaneous publications arrive while the current replacement is stopping.
	// Explicit ids avoid the test fixture's sequential depSeq helper in goroutines.
	queued := make([]*core.Deployment, 6)
	errors := make(chan error, len(queued))
	var wg sync.WaitGroup
	start := make(chan struct{})
	stamp := time.Now()
	for i := range queued {
		queued[i] = &core.Deployment{ID: fmt.Sprintf("worker-concurrent-%d", i), ServiceID: "svc_worker_concurrency", EnvironmentID: e.env, ProjectID: e.proj, CommitSHA: revisions[i+2], Status: core.DeployQueued, Trigger: "manual", CreatedAt: stamp.Add(time.Duration(i) * time.Millisecond)}
		wg.Add(1)
		go func(d *core.Deployment) { defer wg.Done(); <-start; errors <- os.CreateDeployment(ctx, d); e.o.Kick() }(queued[i])
	}
	close(start)
	wg.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}

	preview := &core.Environment{ProjectID: e.proj, Kind: core.EnvPreview, Name: "worker-preview", Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	previewDeployment := e.queue("svc_worker_concurrency", func(d *core.Deployment) { d.EnvironmentID = preview.ID; d.CommitSHA = revisions[0] })
	e.wait(previewDeployment.ID, core.DeployLive)
	// Another environment can run while production's old process is still stopping.
	e.agents.mu.Lock()
	stillRunning := e.agents.running[oldContainer]
	e.agents.mu.Unlock()
	if !stillRunning {
		t.Fatal("blocked stop did not keep the original process running")
	}
	for _, command := range e.agents.cmds("run") {
		if command.msg.GetRun().Labels["berth.env"] == e.env && command.msg.GetRun().Labels["berth.deployment"] != initial.ID {
			t.Fatal("new production process started before old stop completed")
		}
	}
	close(releaseStop)
	newest := queued[len(queued)-1]
	e.wait(newest.ID, core.DeployLive)
	e.settle()
	if e.dep(replacing.ID).Status != core.DeploySuperseded {
		t.Fatalf("active replacement not superseded: %s", e.dep(replacing.ID).Status)
	}
	for _, d := range queued[:len(queued)-1] {
		if e.dep(d.ID).Status != core.DeployCancelled {
			t.Fatalf("older publish %s=%s", d.ID, e.dep(d.ID).Status)
		}
	}
	if e.dep(newest.ID).CommitSHA != revisions[7] {
		t.Fatal("newest source revision was not published")
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if len(ledger.violations) > 0 {
		t.Fatalf("overlapping processes: %v", ledger.violations)
	}
	if len(ledger.max) != 2 {
		t.Fatalf("production and preview did not get two distinct volumes: %v", ledger.max)
	}
	for volume, max := range ledger.max {
		if max != 1 {
			t.Fatalf("%s reached %d concurrent processes", volume, max)
		}
	}
	e.agents.mu.Lock()
	defer e.agents.mu.Unlock()
	running := 0
	for cid, active := range e.agents.running {
		if active && len(ledger.volumes[cid]) > 0 {
			running++
		}
	}
	if running != 2 {
		t.Fatalf("expected one production and one preview process, got %d", running)
	}
}

func TestWorkerRapidPublishFailsClosedWhenPreviousContainerCannotStop(t *testing.T) {
	e, ledger, revisions := workerConcurrencySetup(t)
	initial := e.queue("svc_worker_concurrency", func(d *core.Deployment) { d.CommitSHA = revisions[0] })
	e.wait(initial.ID, core.DeployLive)
	e.settle()
	oldContainer := e.instances(initial.ID)[0].ContainerID
	ledger.mu.Lock()
	ledger.beforeStop = func(cid string) *agentpb.CommandResult {
		if cid == oldContainer {
			return &agentpb.CommandResult{Ok: false, Error: "container stop not confirmed"}
		}
		return nil
	}
	ledger.mu.Unlock()
	for i := 1; i <= 2; i++ {
		d := e.queue("svc_worker_concurrency", func(d *core.Deployment) { d.CommitSHA = revisions[i] })
		e.wait(d.ID, core.DeployFailed)
		e.settle()
	}
	if len(e.agents.cmds("run")) != 1 {
		t.Fatal("a replacement was started despite an unconfirmed stop")
	}
	e.agents.mu.Lock()
	oldRunning := e.agents.running[oldContainer]
	e.agents.mu.Unlock()
	if !oldRunning {
		t.Fatal("failed stop was mistaken for a stopped process")
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if len(ledger.violations) != 0 {
		t.Fatalf("overlap: %v", ledger.violations)
	}
}
