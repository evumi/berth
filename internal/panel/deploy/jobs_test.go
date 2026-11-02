package deploy

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/panel/store"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// buildWith makes the fake builder return berth.json (the agent read it from the checkout).
func buildWith(e *tenv, berthJSON string, job func(*agentpb.RunJob, string) *agentpb.CommandResult) {
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if b := m.GetBuild(); b != nil {
			e.agents.emit(m.RequestId, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_BUILD, Data: []byte("built\n"), Eof: true})
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_Build{Build: &agentpb.BuildResult{
				Image: b.Image, CommitSha: "abc", Builder: "dockerfile", FilesChecked: true,
				FoundBerthJson: berthJSON != "", BerthJson: []byte(berthJSON)}}}, nil, true
		}
		if j := m.GetRunJob(); j != nil && job != nil {
			return job(j, m.RequestId), nil, true
		}
		return nil, nil, false
	})
}

func jobGitService(e *tenv, mut func(*core.Service)) *core.Service {
	return e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
		if mut != nil {
			mut(s)
		}
	})
}

func TestPredeployFailureKeepsTheOldVersion(t *testing.T) {
	e := newTestEnv(t, 1)
	jobGitService(e, nil)
	buildWith(e, `{"crons":[{"name":"c","schedule":"@daily","command":["true"]}]}`, nil)
	d1 := e.queue("svc_app", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	if cfg, err := DeploymentJobConfig(context.Background(), e.st.Org(e.org), d1.ID); err != nil || cfg == nil || len(cfg.Crons) != 1 {
		t.Fatalf("job config of d1: %+v %v", cfg, err)
	}
	e.agents.reset()

	var got *agentpb.RunJob
	buildWith(e, `{"predeploy":["npm","run","migrate"]}`, func(j *agentpb.RunJob, req string) *agentpb.CommandResult {
		got = j
		e.agents.emit(req, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_JOB, Data: []byte("migrating with " + secretValue + "\n")})
		e.agents.emit(req, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_JOB, Eof: true})
		return &agentpb.CommandResult{RequestId: req, Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: &agentpb.RunJobResult{ExitCode: 3}}}
	})
	d2 := e.queue("svc_app", nil)
	f := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "predeploy command failed with exit code 3") {
		t.Fatalf("error = %q", f.Error)
	}
	if len(e.agents.cmds("run")) != 0 || len(e.instances(d2.ID)) != 0 {
		t.Fatal("an instance of the new version started after a failed predeploy")
	}
	if r := e.routed("svc_app"); r[d1.ID] != 1 || len(r) != 1 {
		t.Fatalf("routes = %v, want the old version", r)
	}
	if got == nil || strings.Join(got.GetContainer().GetCommand(), " ") != "npm run migrate" || got.GetContainer().GetInstanceId() != "" ||
		got.GetContainer().GetContainerPort() != 0 || len(got.GetContainer().GetVolumes()) != 0 || got.GetContainer().GetEnv()["DB_PASSWORD"] != secretValue ||
		got.GetContainer().GetImage() != e.dep(d2.ID).Image || !strings.HasPrefix(got.GetRunId(), "pre_") {
		t.Fatalf("RunJob = %+v", got)
	}
	if env := got.GetContainer().GetEnv(); env["BERTH_DEPLOYMENT_ID"] != d2.ID || env["BERTH_GIT_COMMIT_SHA"] != "abc" {
		t.Fatalf("predeploy metadata = %v", env)
	}
	log, _ := e.st.Org(e.org).BuildLog(context.Background(), d2.ID)
	if !strings.Contains(string(log), "[predeploy] migrating with ***\n") || strings.Contains(string(log), secretValue) {
		t.Fatalf("deployment log = %q", log)
	}

	// A predeploy that succeeds lets the deployment go live.
	buildWith(e, `{"predeploy":["npm","run","migrate"]}`, func(j *agentpb.RunJob, req string) *agentpb.CommandResult {
		return &agentpb.CommandResult{RequestId: req, Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: &agentpb.RunJobResult{ExitCode: 0}}}
	})
	d3 := e.queue("svc_app", nil)
	e.wait(d3.ID, core.DeployLive)
	e.settle()

	// A rollback restores the jobs of the version it rolls back to (d1: one cron, no predeploy).
	e.agents.reset()
	rb := e.queue("svc_app", func(x *core.Deployment) { x.RollbackOf = d1.ID; x.Trigger = "rollback" })
	e.wait(rb.ID, core.DeployLive)
	for _, cmd := range e.agents.cmds("run") {
		env := cmd.msg.GetRun().GetEnv()
		if env["BERTH_DEPLOYMENT_ID"] != rb.ID || env["BERTH_GIT_COMMIT_SHA"] != e.dep(d1.ID).CommitSHA {
			t.Fatalf("rollback metadata = %v", env)
		}
	}
	if cfg, _ := DeploymentJobConfig(context.Background(), e.st.Org(e.org), rb.ID); cfg == nil || len(cfg.Crons) != 1 || len(cfg.Predeploy) != 0 {
		t.Fatalf("rollback job config: %+v", cfg)
	}
	if n := len(e.agents.cmds("other")); n != 0 {
		// RunJob is "other" for cmdKind: the rollback ran no predeploy
		t.Fatalf("rollback sent %d other commands", n)
	}
}

func TestInvalidBerthJSONFailsTheBuild(t *testing.T) {
	e := newTestEnv(t, 1)
	jobGitService(e, nil)
	buildWith(e, `{"crons":[{"name":"x","schedule":"61 * * * *","command":["a"]}]}`, nil)
	d := e.queue("svc_app", nil)
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "berth.json: crons[0].schedule") {
		t.Fatalf("error = %q", f.Error)
	}
}

func TestPredeployRefusedForStatefulVolumes(t *testing.T) {
	e := newTestEnv(t, 1)
	jobGitService(e, func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} })
	buildWith(e, `{"predeploy":["migrate"]}`, nil)
	d := e.queue("svc_app", nil)
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "not supported for stateful services with volumes") {
		t.Fatalf("error = %q", f.Error)
	}
}

func TestPredeployNeverBorrowsRecreateReplacementCapacity(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.agents.reset()
	ctx := context.Background()
	shrinkNode(t, e, "node1", func(n *core.Node) { n.CPUMilli = 1000 })
	sched := scheduler.New(e.st.System(), nil)
	sched.SetReservationStore(e.st)
	e.o.placer = sched
	svc := e.service("svc_app", func(s *core.Service) {
		s.Strategy = core.StrategyRecreate
		s.Resources.CPURequestMilli = 500
	})
	old := core.Instance{ID: "old", NodeID: "node1", State: core.InstanceHealthy, Resources: &svc.Resources}
	if err := e.st.Org(e.org).CreateInstance(ctx, &old); err != nil {
		t.Fatal(err)
	}
	// execute currently loads old instances after predeploy. Keep the no-credit policy
	// explicit even if a future reorder has already loaded that snapshot.
	r := &run{o: e.o, os: e.st.Org(e.org), svc: svc, dep: &core.Deployment{ID: "next", OrgID: e.org}, env: &core.Environment{ID: e.env}, old: []core.Instance{old}, jobCfg: &berthjson.Config{Predeploy: []string{"true"}}}
	defer r.releaseReservations()
	if err := r.predeploy(ctx); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("predeploy must reserve in addition to the live old container: %v", err)
	}
	if len(e.agents.kinds()) != 0 {
		t.Fatalf("predeploy started without capacity: %v", e.agents.kinds())
	}
	if _, err := r.place(ctx, 1); err != nil {
		t.Fatalf("the actual recreate replacement should still fit: %v", err)
	}
}

func TestJobContainer(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_web", nil)
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	tgt, err := e.o.JobContainer(context.Background(), e.org, "svc_web", e.env, []string{"node", "x.js"})
	if err != nil {
		t.Fatal(err)
	}
	inst := e.instances(d.ID)[0]
	c := tgt.Container
	if c.GetEnv()["BERTH_DEPLOYMENT_ID"] != d.ID || c.GetEnv()["BERTH_ENV"] != "production" {
		t.Fatal("Cron metadata missing")
	}
	if tgt.Node.ID != inst.NodeID || c.GetImage() != "nginx:1.27" || c.GetEnv()["DB_PASSWORD"] != secretValue || c.GetEnv()["BERTH_SERVICE"] != "web" || c.GetEnv()["BERTH_SERVICE_HOST"] != core.ServiceHostname("svc_web", e.env) ||
		c.GetNetwork() != networkName(e.env) || len(c.GetNetworkAliases()) != 0 || c.GetContainerPort() != 0 || c.GetLabels()["berth.instance"] != "" ||
		strings.Join(c.GetCommand(), " ") != "node x.js" || !contains(tgt.Redact, secretValue) {
		t.Fatalf("target = %+v %+v", tgt.Node, c)
	}
	if _, err := e.o.JobContainer(context.Background(), e.org, "svc_web", "env_other", nil); err == nil {
		t.Fatal("unknown environment")
	}
	e.service("svc_db", func(s *core.Service) { s.Volumes = []core.Volume{{Name: "d", MountPath: "/d"}} })
	if _, err := e.o.JobContainer(context.Background(), e.org, "svc_db", e.env, nil); !errors.Is(err, ErrStatefulVolumes) {
		t.Fatalf("stateful: %v", err)
	}
	e.service("svc_new", nil)
	if _, err := e.o.JobContainer(context.Background(), e.org, "svc_new", e.env, nil); !errors.Is(err, ErrNoLiveDeployment) {
		t.Fatalf("no deployment: %v", err)
	}
}

func TestQueuedJobRemoval(t *testing.T) {
	e := newTestEnv(t, 1)
	e.agents.mu.Lock()
	e.agents.offline["node1"] = true
	e.agents.mu.Unlock()
	if err := e.o.RemoveJob("node1", e.org, "run_x"); err == nil {
		t.Fatal("removal on an offline node did not fail")
	}
	if p := e.o.PendingCleanup("node1"); len(p) != 1 || p[0] != "job:run_x" {
		t.Fatalf("pending = %v", p)
	}
	e.agents.mu.Lock()
	e.agents.offline["node1"] = false
	e.agents.mu.Unlock()
	e.o.flushCleanup("node1")
	if p := e.o.PendingCleanup("node1"); len(p) != 0 {
		t.Fatalf("pending after flush = %v", p)
	}
	rm := e.agents.cmds("remove")
	if len(rm) == 0 || rm[len(rm)-1].msg.GetRemove().GetJobRunId() != "run_x" {
		t.Fatalf("remove = %v", rm)
	}
}

// A replica on a cordoned node does not stop a command job: the next healthy replica on an
// eligible node runs it. Only when no replica's node can take the job is it refused.
func TestJobContainerSkipsCordonedReplica(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_web", nil)
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	ctx := context.Background()
	os := e.st.Org(e.org)
	live := e.instances(d.ID)[0]
	// A second healthy replica of the live deployment on the other node.
	other := "node1"
	if live.NodeID == other {
		other = "node2"
	}
	twin := live
	twin.ID, twin.NodeID = "ins_twin", other
	if err := os.CreateInstance(ctx, &twin); err != nil {
		t.Fatal(err)
	}
	insts, err := os.ServiceInstances(ctx, "svc_web", e.env)
	if err != nil {
		t.Fatal(err)
	}
	var first, second string
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.DeploymentID != d.ID {
			continue
		}
		if first == "" {
			first = i.NodeID
		} else if i.NodeID != first {
			second = i.NodeID
		}
	}
	if first == "" || second == "" {
		t.Fatalf("want replicas on two nodes, got %q %q", first, second)
	}
	cordon := func(id string) {
		if err := e.st.System().SetNodeScheduling(ctx, id, store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
			t.Fatal(err)
		}
	}
	cordon(first)
	tgt, err := e.o.JobContainer(ctx, e.org, "svc_web", e.env, []string{"true"})
	if err != nil {
		t.Fatalf("a replica on an eligible node should run the job: %v", err)
	}
	if tgt.Node.ID != second {
		t.Fatalf("job on %s, want the eligible %s", tgt.Node.ID, second)
	}
	cordon(second)
	if _, err := e.o.JobContainer(ctx, e.org, "svc_web", e.env, []string{"true"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("every replica cordoned: %v", err)
	}
}
