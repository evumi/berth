package deploy

import (
	"context"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"strings"
	"testing"
)

func TestWorkerPinnedSourceLockAndVolumeBuildNode(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	os := e.st.Org(e.org)
	e.service("svc_functions", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceWorker}
		s.Port = 3000
		s.Replicas = 1
		s.Stateful = true
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	doc := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_functions", Revision: strings.Repeat("a", 64), Database: "sqlite", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: "original"}}}
	if err := os.PutWorkerDocument(ctx, doc, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVolumeNode(ctx, "svc_functions", e.env, "node2"); err != nil {
		t.Fatal(err)
	}
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		b := m.GetBuild()
		if b == nil {
			return nil, nil, false
		}
		if node != "node2" || b.RepoUrl != "" || b.Ref != "" || b.GitToken != "" || len(b.BuildSecrets) != 0 || b.WorkerRevision != doc.Revision || b.WorkerFiles["functions/index.ts"] != "original" {
			t.Errorf("wrong build envelope: %+v node %s", b, node)
		}
		e.agents.emit(m.RequestId, &agentpb.LogChunk{Eof: true})
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Build{Build: &agentpb.BuildResult{Image: b.Image, CommitSha: b.WorkerRevision, Builder: "worker", WorkerLockfile: "pinned-lock"}}}, nil, true
	})
	dep := e.queue("svc_functions", func(d *core.Deployment) { d.CommitSHA = doc.Revision })
	e.wait(dep.ID, core.DeployLive)
	e.settle()
	frozen, err := os.WorkerRevision(ctx, e.proj, doc.Revision)
	if err != nil || frozen.Lockfile != "pinned-lock" {
		t.Fatal("lock not saved", err)
	}
	if e.instances(dep.ID)[0].NodeID != "node2" {
		t.Fatal("Worker moved away from its data")
	}
	for _, r := range e.agents.cmds("run") {
		if r.msg.GetRun().Env["BERTH_SQLITE_PATH"] != "/data/worker.sqlite" {
			t.Fatal("missing SQLite path")
		}
	}
	// Editing the draft does not affect an automatic restart with no new source requested.
	next := *doc
	next.Revision = strings.Repeat("b", 64)
	next.Files = []store.WorkerFile{{Path: "functions/index.ts", Content: "draft"}}
	if err := os.PutWorkerDocument(ctx, &next, doc.Revision); err != nil {
		t.Fatal(err)
	}
	restart := e.queue("svc_functions", nil)
	e.wait(restart.ID, core.DeployLive)
	if e.dep(restart.ID).CommitSHA != doc.Revision {
		t.Fatal("restart published draft")
	}
}
func TestWorkerFailsClosedWithoutAgentSupport(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_functions", func(s *core.Service) { s.Source = core.Source{Type: core.SourceWorker} })
	doc := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_functions", Revision: "r1", Database: "sqlite", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: "source"}}}
	if err := e.st.Org(e.org).PutWorkerDocument(context.Background(), doc, ""); err != nil {
		t.Fatal(err)
	}
	dep := e.queue("svc_functions", func(d *core.Deployment) { d.CommitSHA = "r1" })
	failed := e.wait(dep.ID, core.DeployFailed)
	if !strings.Contains(failed.Error, "update the agent") || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("old agent accepted %+v", failed)
	}
}
