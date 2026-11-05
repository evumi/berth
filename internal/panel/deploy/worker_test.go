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
	doc := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_functions", Revision: strings.Repeat("a", 64), Database: "none", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: "original"}}}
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
		t.Fatal("legacy volume Worker moved away from its volume")
	}
	for _, r := range e.agents.cmds("run") {
		if _, ok := r.msg.GetRun().Env["BERTH_SQLITE_PATH"]; ok {
			t.Fatal("Workers have no local SQLite path")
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
	doc := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_functions", Revision: "r1", Database: "none", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: "source"}}}
	if err := e.st.Org(e.org).PutWorkerDocument(context.Background(), doc, ""); err != nil {
		t.Fatal(err)
	}
	dep := e.queue("svc_functions", func(d *core.Deployment) { d.CommitSHA = "r1" })
	failed := e.wait(dep.ID, core.DeployFailed)
	if !strings.Contains(failed.Error, "update the agent") || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("old agent accepted %+v", failed)
	}
}

func TestGitWorkerBuildContract(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsupported", true: "supported"}[supported], func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.service("svc_git_worker", func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceWorker, RepoURL: "https://github.com/example/app.git", Branch: "main"}
				s.Port = 3000
				s.Replicas = 1
				s.Strategy = core.StrategyRecreate
				s.Stateful = true
				s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
			})
			doc := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_git_worker", Revision: strings.Repeat("b", 64), Database: "none", Mode: store.WorkerModeGit}
			if err := e.st.Org(e.org).PutWorkerDocument(context.Background(), doc, ""); err != nil {
				t.Fatal(err)
			}
			sha := strings.Repeat("a", 40)
			e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				b := m.GetBuild()
				if b == nil {
					return nil, nil, false
				}
				if !b.WorkerApp || b.RepoUrl == "" || b.WorkerDatabase != "none" || b.WorkerRevision != "" || len(b.WorkerFiles) != 0 {
					t.Errorf("incorrect Git Worker envelope %+v", b)
				}
				e.agents.emit(m.RequestId, &agentpb.LogChunk{Eof: true})
				result := &agentpb.BuildResult{Image: b.Image, CommitSha: sha}
				if supported {
					result.Builder = "worker"
					result.FilesChecked = true
					result.FoundBerthJson = true
					result.BerthJson = []byte(`{"worker":{"framework":"custom","entry":"server.ts"}}`)
				}
				return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Build{Build: result}}, nil, true
			})
			d := e.queue("svc_git_worker", func(d *core.Deployment) { d.Trigger = "manual" })
			if supported {
				e.wait(d.ID, core.DeployLive)
				if e.dep(d.ID).CommitSHA != sha {
					t.Fatal("resolved commit lost")
				}
			} else {
				failed := e.wait(d.ID, core.DeployFailed)
				if !strings.Contains(failed.Error, "update the agent") || len(e.agents.cmds("run")) != 0 {
					t.Fatalf("unsupported agent accepted: %+v", failed)
				}
			}
		})
	}
}

func TestEditableAppBuildContract(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsupported", true: "supported"}[supported], func(t *testing.T) {
			e := newTestEnv(t, 1)
			ctx := context.Background()
			e.service("svc_app", func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceWorker}
				s.Port = 3000
				s.Replicas = 1
				s.Strategy = core.StrategyRecreate
			})
			doc := &store.WorkerDocument{ProjectID: e.proj, ServiceID: "svc_app", Revision: strings.Repeat("c", 64), Database: "none", Mode: store.WorkerModeApp, Dependencies: map[string]string{},
				Files: []store.WorkerFile{{Path: "berth.json", Content: `{"worker":{"framework":"tanstack-start"}}`}, {Path: "package.json", Content: "{}"}}}
			if err := e.st.Org(e.org).PutWorkerDocument(ctx, doc, ""); err != nil {
				t.Fatal(err)
			}
			e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				b := m.GetBuild()
				if b == nil {
					return nil, nil, false
				}
				if !b.WorkerApp || b.RepoUrl != "" || b.GitToken != "" || len(b.WorkerDependencies) != 0 || b.WorkerRevision != doc.Revision || b.WorkerFiles["berth.json"] == "" {
					t.Errorf("incorrect app envelope %+v", b)
				}
				e.agents.emit(m.RequestId, &agentpb.LogChunk{Eof: true})
				result := &agentpb.BuildResult{Image: b.Image, CommitSha: b.WorkerRevision, Builder: "worker", WorkerLockfile: "resolved-lock"}
				if supported {
					result.FilesChecked = true
					result.FoundBerthJson = true
					result.BerthJson = []byte(doc.Files[0].Content)
				}
				return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Build{Build: result}}, nil, true
			})
			d := e.queue("svc_app", func(d *core.Deployment) { d.CommitSHA = doc.Revision })
			if !supported {
				failed := e.wait(d.ID, core.DeployFailed)
				if !strings.Contains(failed.Error, "update the agent") || len(e.agents.cmds("run")) != 0 {
					t.Fatalf("unsupported agent accepted: %+v", failed)
				}
				return
			}
			e.wait(d.ID, core.DeployLive)
			if frozen, err := e.st.Org(e.org).WorkerRevision(ctx, e.proj, doc.Revision); err != nil || frozen.Lockfile != "resolved-lock" {
				t.Fatal("the resolved lock was not recorded", err)
			}
		})
	}
}
