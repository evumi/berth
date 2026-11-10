package deploy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

func statuses(t *testing.T, ch <-chan core.DeployUpdate) []core.DeployStatus {
	t.Helper()
	var out []core.DeployStatus
	timeout := time.After(10 * time.Second)
	for {
		select {
		case u, ok := <-ch:
			if !ok {
				return out
			}
			if u.Status != "" {
				out = append(out, u.Status)
			}
		case <-timeout:
			t.Fatalf("stream did not close; got %v", out)
		}
	}
}

func TestBlueGreenImage(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })

	d1 := e.queue("svc_web", nil)
	updates, unsub := e.o.Subscribe(e.org, d1.ID)
	defer unsub()
	e.wait(d1.ID, core.DeployLive)
	if got := statuses(t, updates); fmt.Sprint(got) != "[starting healthy switching live]" {
		t.Fatalf("statuses = %v", got)
	}
	insts := e.instances(d1.ID)
	if len(insts) != 2 || insts[0].NodeID == insts[1].NodeID {
		t.Fatalf("replicas not spread: %+v", insts)
	}
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.Weight != 100 || i.BackendAddr == "" {
			t.Fatalf("instance %+v", i)
		}
	}
	runs := e.agents.cmds("run")
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	for _, r := range runs {
		rc := r.msg.GetRun()
		host := core.ServiceHostname(rc.Labels["berth.service"], e.env)
		if !contains(rc.NetworkAliases, host) || rc.Env["BERTH_SERVICE_HOST"] != host || rc.Env["BERTH_SERVICE_ID"] != rc.Labels["berth.service"] || rc.Env["BERTH_ENVIRONMENT_ID"] != e.env {
			t.Fatal("stable service address and identity missing from run")
		}
		if rc.Env["DB_PASSWORD"] != secretValue || rc.Env["PORT"] != "8080" || rc.Env["BERTH_SERVICE"] != "web" || rc.Env["BERTH_ENVIRONMENT"] != "production" {
			t.Fatalf("env = %v", rc.Env)
		}
		if rc.Network != "berth-"+strings.ToLower(e.env) || rc.NetworkAliases[0] != "web" || rc.Labels["berth.instance"] != rc.InstanceId || rc.Labels["berth.deployment"] != d1.ID {
			t.Fatalf("run = %v", rc)
		}
		if rc.UseRunsc != (r.node == "node1") {
			t.Fatalf("runsc on %s = %v", r.node, rc.UseRunsc)
		}
		if !contains(rc.Redact, secretValue) || rc.CpuMilli != 1000 || rc.MemoryMb != 512 {
			t.Fatalf("redact/resources = %v %d %d", rc.Redact, rc.CpuMilli, rc.MemoryMb)
		}
	}
	if len(e.agents.cmds("pull")) != 2 || len(e.agents.cmds("network")) != 2 || len(e.agents.cmds("health")) != 2 {
		t.Fatalf("commands = %v", e.agents.kinds())
	}
	routes := e.agents.cmds("routes")
	last := string(routes[len(routes)-1].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(last, "web.example.org") || strings.Count(last, "url: http://10.0.0.") != 2 {
		t.Fatalf("routes:\n%s", last)
	}

	// Second deployment: the first is superseded and its instances drained.
	e.agents.reset()
	d2 := e.queue("svc_web", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	if e.dep(d1.ID).Status != core.DeploySuperseded {
		t.Fatalf("d1 = %s", e.dep(d1.ID).Status)
	}
	for _, i := range e.instances(d1.ID) {
		if i.State != core.InstanceStopped || i.Weight != 0 {
			t.Fatalf("old instance %+v", i)
		}
	}
	if r := e.routed("svc_web"); r[d2.ID] != 2 || len(r) != 1 {
		t.Fatalf("routed = %v", r)
	}
	// Old containers are stopped only after the switch.
	k := strings.Join(e.agents.kinds(), ",")
	if strings.Index(k, "stop") < strings.LastIndex(k, "routes") {
		t.Fatalf("old instances stopped before the route switch: %s", k)
	}
	evs := e.events(d2.ID)
	if !strings.Contains(evs, "Draining 2 previous instance(s) for 30s") || !strings.Contains(evs, "Stopped 2 previous instance(s)") {
		t.Fatalf("events:\n%s", evs)
	}
	_ = ctx
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func TestHealthFailureLeavesRoutesAndScrubs(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_api", nil)
	d1 := e.queue("svc_api", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()

	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			res := okRes(m)
			// An app that echoes its config into the health response must not leak it.
			detail := "GET /: 500 password=" + secretValue + " b64=" + base64.StdEncoding.EncodeToString([]byte(secretValue)) + " url=" + url.QueryEscape(secretValue)
			res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: detail}}
			return res, nil, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_api", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "failed its health check") || strings.Contains(got.Error, secretValue) ||
		strings.Contains(got.Error, base64.StdEncoding.EncodeToString([]byte(secretValue))) || !strings.Contains(got.Error, "password=***") {
		t.Fatalf("error = %q", got.Error)
	}
	if evs := e.events(d2.ID); strings.Contains(evs, secretValue) {
		t.Fatalf("secret in events:\n%s", evs)
	}
	if n := len(e.agents.cmds("routes")); n != 0 {
		t.Fatalf("routes pushed %d times during a failed deploy", n)
	}
	for _, i := range e.instances(d2.ID) {
		if i.State != core.InstanceFailed {
			t.Fatalf("new instance %+v", i)
		}
	}
	if len(e.agents.cmds("stop")) != 1 || len(e.agents.cmds("remove")) != 1 {
		t.Fatalf("cleanup: %v", e.agents.kinds())
	}
	if e.dep(d1.ID).Status != core.DeployLive || e.routed("svc_api")[d1.ID] != 1 {
		t.Fatal("previous version was touched")
	}
}

func TestMissingHealthResultCannotPublishCandidate(t *testing.T) {
	for _, wrongKind := range []bool{false, true} {
		t.Run(fmt.Sprint("wrong-kind=", wrongKind), func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.service("svc_api", nil)
			old := e.queue("svc_api", nil)
			e.wait(old.ID, core.DeployLive)
			e.agents.reset()
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if m.GetHealth() == nil {
					return nil, nil, false
				}
				res := okRes(m)
				if wrongKind {
					res.Result = &agentpb.CommandResult_Run{Run: &agentpb.RunContainerResult{}}
				}
				return res, nil, true
			})
			next := e.queue("svc_api", nil)
			got := e.wait(next.ID, core.DeployFailed)
			if !strings.Contains(got.Error, "missing health result") {
				t.Fatalf("error = %q", got.Error)
			}
			if e.dep(old.ID).Status != core.DeployLive || e.routed("svc_api")[old.ID] != 1 || len(e.agents.cmds("routes")) != 0 {
				t.Fatal("unverified candidate replaced the serving version")
			}
			for _, i := range e.instances(next.ID) {
				if i.State != core.InstanceFailed {
					t.Fatalf("candidate state = %s", i.State)
				}
			}
		})
	}
}

func TestGitBuild(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main", Subdir: "web"}
		s.Replicas = 2
	})
	d := e.queue("svc_app", nil)
	updates, unsub := e.o.Subscribe(e.org, d.ID)
	defer unsub()
	var logs strings.Builder
	var sts []core.DeployStatus
	for u := range updates {
		logs.Write(u.BuildLog)
		if u.Status != "" {
			sts = append(sts, u.Status)
		}
	}
	got := e.wait(d.ID, core.DeployLive)
	if fmt.Sprint(sts) != "[building starting healthy switching live]" {
		t.Fatalf("statuses = %v", sts)
	}
	// The deployment log: the build output, then the run phase.
	if !strings.HasPrefix(logs.String(), "==> Build\nBuilding on node node1.\nstep 1/2\nstep 2/2\n==> Deploy\n") ||
		!strings.HasSuffix(logs.String(), "==> Live\nDeployment is live.\n") {
		t.Fatalf("streamed log = %q", logs.String())
	}
	stored, _ := e.st.Org(e.org).BuildLog(context.Background(), d.ID)
	if string(stored) != logs.String() {
		t.Fatalf("stored log = %q", stored)
	}
	b := e.agents.cmds("build")[0]
	bc := b.msg.GetBuild()
	want := "berth/svc_app:" + strings.ToLower(d.ID)
	if bc.Image != want || bc.GitToken != "ghp_tokenvalue123" || bc.Ref != "main" || bc.Subdir != "web" || bc.BuildSecrets["NPM_TOKEN"] != buildSecret || bc.OrgId != e.org {
		t.Fatalf("build = %v", bc)
	}
	for key, want := range map[string]string{"BERTH": "1", "BERTH_ENV": "production", "BERTH_DEPLOYMENT_ID": d.ID, "BERTH_PROJECT_ID": e.proj, "BERTH_PUBLIC_URL": "https://app.example.org"} {
		if bc.BuildEnv[key] != want {
			t.Fatalf("build %s = %q, want %q", key, bc.BuildEnv[key], want)
		}
	}
	if _, ok := bc.BuildEnv["NPM_TOKEN"]; ok {
		t.Fatal("secret promoted to build argument")
	}
	for _, cmd := range e.agents.cmds("run") {
		env := cmd.msg.GetRun().GetEnv()
		if env["BERTH_GIT_COMMIT_SHA"] != got.CommitSHA || env["BERTH_DEPLOYMENT_ID"] != d.ID {
			t.Fatalf("runtime metadata = %v", env)
		}
	}
	if !contains(bc.Redact, buildSecret) || !contains(bc.Redact, "ghp_tokenvalue123") {
		t.Fatalf("build redact = %v", bc.Redact)
	}
	if got.Image != want || got.CommitSHA != "0123456789abcdef" {
		t.Fatalf("deployment = %+v", got)
	}
	// Locally built image: no pull, every replica on the build node.
	if len(e.agents.cmds("pull")) != 0 {
		t.Fatal("pulled a local image")
	}
	for _, i := range e.instances(d.ID) {
		if i.NodeID != b.node {
			t.Fatalf("instance on %s, built on %s", i.NodeID, b.node)
		}
	}

	// A build failure that mentions the token is scrubbed.
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetBuild() != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "clone https://x:ghp_tokenvalue123@github.com failed"}, nil, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_app", nil)
	f := e.wait(d2.ID, core.DeployFailed)
	if strings.Contains(f.Error, "ghp_tokenvalue123") || !strings.HasPrefix(f.Error, "Build failed: clone https://x:***@github.com failed") {
		t.Fatalf("error = %q", f.Error)
	}

	// Rollback reuses the image of d without building, on the node that has it.
	e.agents.setHook(nil)
	e.agents.reset()
	rb := e.queue("svc_app", func(x *core.Deployment) { x.RollbackOf = d.ID; x.Trigger = "rollback" })
	r := e.wait(rb.ID, core.DeployLive)
	if r.Image != want || len(e.agents.cmds("build")) != 0 {
		t.Fatalf("rollback image %q, builds %d", r.Image, len(e.agents.cmds("build")))
	}
}

func TestCanary(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_c", func(s *core.Service) { s.Strategy = core.StrategyCanary; s.Canary = 20; s.Replicas = 2 })
	d1 := e.queue("svc_c", nil)
	e.wait(d1.ID, core.DeployLive) // first deploy: nothing to split with
	d2 := e.queue("svc_c", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	if e.dep(d1.ID).Status != core.DeployLive {
		t.Fatalf("old deployment = %s, want live (canary keeps it)", e.dep(d1.ID).Status)
	}
	for _, i := range e.instances(d1.ID) {
		if i.Weight != 80 || i.State != core.InstanceHealthy {
			t.Fatalf("old %+v", i)
		}
	}
	for _, i := range e.instances(d2.ID) {
		if i.Weight != 20 {
			t.Fatalf("new %+v", i)
		}
	}
	routes := e.agents.cmds("routes")
	y := string(routes[len(routes)-1].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(y, "weighted:") || !strings.Contains(y, "weight: 80") || !strings.Contains(y, "weight: 20") {
		t.Fatalf("yaml:\n%s", y)
	}
	if len(e.agents.cmds("stop")) != 0 {
		t.Fatal("canary stopped old instances")
	}
	// A later blue-green deploy replaces both and supersedes both.
	svc, _ := e.st.Org(e.org).Service(context.Background(), "svc_c")
	svc.Strategy = core.StrategyBlueGreen
	_ = e.st.Org(e.org).UpdateService(context.Background(), svc)
	d3 := e.queue("svc_c", nil)
	e.wait(d3.ID, core.DeployLive)
	e.settle()
	if e.dep(d1.ID).Status != core.DeploySuperseded || e.dep(d2.ID).Status != core.DeploySuperseded {
		t.Fatal("canary deployments not superseded")
	}
	if r := e.routed("svc_c"); len(r) != 1 || r[d3.ID] != 2 {
		t.Fatalf("routed = %v", r)
	}
}

func TestRolling(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_r", func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 8 })
	d1 := e.queue("svc_r", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.reset()

	// At every route push the service keeps 8 routed instances.
	var bad atomic.Value
	pushes := 0
	e.agents.setOnRoutes(func() {
		pushes++
		n := 0
		for _, c := range e.routed("svc_r") {
			n += c
		}
		if n != 8 {
			bad.Store(fmt.Sprintf("push %d had %d routed instances", pushes, n))
		}
	})
	d2 := e.queue("svc_r", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	if v := bad.Load(); v != nil {
		t.Fatal(v)
	}
	if pushes != 4 { // batches of max(1, 8/4) = 2
		t.Fatalf("pushes = %d", pushes)
	}
	for _, i := range e.instances(d1.ID) {
		if i.State != core.InstanceStopped {
			t.Fatalf("old %+v", i)
		}
	}
	// Starts are interleaved with stops (batch by batch), not all at once.
	k := strings.Join(e.agents.kinds(), ",")
	if strings.Index(k, "stop") > strings.LastIndex(k, "run") {
		t.Fatalf("not rolling: %s", k)
	}
	if !strings.Contains(e.events(d2.ID), "Batch 4 of 4 is serving traffic") {
		t.Fatal(e.events(d2.ID))
	}

	// A failure in batch 2 removes only that batch: batch 1 already took over traffic from 2
	// old instances (stopped), so it keeps serving next to the 6 old ones (partial rollout).
	e.agents.setOnRoutes(nil)
	var runs atomic.Int32
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil && runs.Add(1) == 3 {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "image pull backoff"}, nil, true
		}
		return nil, nil, false
	})
	d3 := e.queue("svc_r", nil)
	f := e.wait(d3.ID, core.DeployFailed)
	e.settle()
	if !strings.Contains(f.Error, "batch 2 of 4") || !strings.Contains(f.Error, "Partially rolled out: 2 new, 6 old serving.") {
		t.Fatalf("error = %q", f.Error)
	}
	r := e.routed("svc_r")
	if r[d3.ID] != 2 || r[d2.ID] != 6 {
		t.Fatalf("routed after failure = %v", r)
	}
	// The failing batch is gone; nothing of it is routed or running.
	for _, i := range e.instances(d3.ID) {
		if i.State != core.InstanceHealthy && (i.Weight != 0 || e.agents.running[i.ContainerID]) {
			t.Fatalf("failing batch instance left: %+v", i)
		}
	}
}

// Scaling up with rolling (1 → 4): batch 1 replaces the only old instance, then batch 2 fails.
// The new instance that is already serving must stay; nothing routed would be an outage.
func TestRollingFailureNeverLeavesZeroRouted(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_q", func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 1 })
	d1 := e.queue("svc_q", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	svc, _ := e.st.Org(e.org).Service(context.Background(), "svc_q")
	svc.Replicas = 4
	if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil && runs.Add(1) == 2 {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "boom"}, nil, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_q", nil)
	f := e.wait(d2.ID, core.DeployFailed)
	e.settle()
	if r := e.routed("svc_q"); r[d2.ID] != 1 {
		t.Fatalf("routed after failed rolling deploy = %v (old: %+v)", r, e.instances(d1.ID))
	}
	if !strings.Contains(f.Error, "Partially rolled out: 1 new, 0 old serving.") {
		t.Fatalf("error = %q", f.Error)
	}
	y := string(e.agents.cmds("routes")[len(e.agents.cmds("routes"))-1].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(y, e.instances(d2.ID)[0].BackendAddr) {
		t.Fatalf("serving instance not in the routes:\n%s", y)
	}
}

func TestRecreate(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", func(s *core.Service) {
		s.Stateful = true
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	d2 := e.queue("svc_db", nil)
	e.wait(d2.ID, core.DeployLive)
	k := strings.Join(e.agents.kinds(), ",")
	if !strings.HasPrefix(k, "network,pull,routes,stop,remove,run") {
		t.Fatalf("recreate order: %s", k)
	}
	run := e.agents.cmds("run")[0].msg.GetRun()
	// Docker volume names carry the environment and service so nothing shares a volume.
	if len(run.Volumes) != 1 || run.Volumes[0].Name != dockerVolumeName(e.org, "svc_db", d2.EnvironmentID, "data") {
		t.Fatalf("volumes = %v", run.Volumes)
	}
	if !strings.Contains(e.events(d2.ID), "unavailable until the new version is healthy") {
		t.Fatal(e.events(d2.ID))
	}
}

func TestCancellation(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_x", nil)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()

	inHealth := make(chan struct{}, 1)
	// The health check hangs until released, like an agent waiting for start_timeout.
	block := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			select {
			case inHealth <- struct{}{}:
			default:
			}
			<-block
			return nil, context.Canceled, true
		}
		return nil, nil, false
	})
	defer close(block)
	d2 := e.queue("svc_x", nil)
	<-inHealth
	// What the API does: CAS to cancelled, then Kick.
	if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d2.ID, core.DeployStarting, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.Kick()
	// The fake ignores ctx inside the hook, so release it once the cancel is observed.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.events(d2.ID), "cancelled") && time.Now().Before(deadline) {
		select {
		case block <- struct{}{}:
		case <-time.After(10 * time.Millisecond):
		}
	}
	waitEvent(t, e, d2.ID, "Deployment cancelled")
	if e.dep(d2.ID).Status != core.DeployCancelled || e.dep(d1.ID).Status != core.DeployLive {
		t.Fatal("statuses changed")
	}
	if len(e.agents.cmds("routes")) != 0 {
		t.Fatal("routes changed by a cancelled deployment")
	}
	for _, i := range e.instances(d2.ID) {
		if i.State != core.InstanceStopped {
			t.Fatalf("instance %+v", i)
		}
	}
}

func waitEvent(t *testing.T, e *tenv, id, text string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(e.events(id), text) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %q event:\n%s", text, e.events(id))
}

func TestNewerQueuedCancelsOlder(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop() // queue both before the loop sees either
	e.service("svc_q", nil)
	a := e.queue("svc_q", nil)
	b := e.queue("svc_q", nil)
	e.start()
	e.wait(b.ID, core.DeployLive)
	if e.dep(a.ID).Status != core.DeployCancelled || !strings.Contains(e.events(a.ID), "newer deployment") {
		t.Fatalf("older = %s\n%s", e.dep(a.ID).Status, e.events(a.ID))
	}
}

func TestAgentDisconnectMidDeploy(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_d", nil)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			e.agents.mu.Lock()
			e.agents.offline[node] = true
			e.agents.mu.Unlock()
			return nil, fmt.Errorf("node %s: %w", node, errOffline), true
		}
		return nil, nil, false
	})
	d := e.queue("svc_d", nil)
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "node1") || !strings.Contains(f.Error, "not connected") {
		t.Fatalf("error = %q", f.Error)
	}
	pending := e.o.PendingCleanup("node1")
	if len(pending) != 1 {
		t.Fatalf("pending cleanup = %v", pending)
	}
	// The node comes back: Hello flushes the cleanup.
	e.agents.setHook(nil)
	e.agents.mu.Lock()
	e.agents.offline["node1"] = false
	e.agents.log = nil
	e.agents.mu.Unlock()
	n, _ := e.st.System().Node(context.Background(), "node1")
	e.o.OnHello(context.Background(), *n, &agentpb.Hello{NodeId: "node1"})
	// The cleanup runs exactly once. The routes reach the node at least once: Hello pushes
	// them, and the push that failed while the node was away is also retried on its own (the
	// run's settleRoutes, the refresher's retry timer), which may land once the node is back.
	// The table is the same and applying it again changes nothing, so "exactly one push" is
	// not an invariant.
	if len(e.o.PendingCleanup("node1")) != 0 || len(e.agents.cmds("remove")) != 1 || len(e.agents.cmds("routes")) < 1 {
		t.Fatalf("after hello: %v", e.agents.kinds())
	}
}

func TestHelloReconcile(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_h", nil)
	d := e.queue("svc_h", nil)
	e.wait(d.ID, core.DeployLive)
	e.agents.reset()
	inst := e.instances(d.ID)[0]
	n, _ := e.st.System().Node(context.Background(), "node1")
	e.o.OnHello(context.Background(), *n, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
		{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "running", BackendAddr: "127.0.0.1:40000"},
		{InstanceId: "ins_orphan", ContainerId: "ctr-orphan", State: "running"},
	}})
	got := e.instances(d.ID)[0]
	if got.BackendAddr != "127.0.0.1:40000" {
		t.Fatalf("backend not updated: %s", got.BackendAddr)
	}
	stops := e.agents.cmds("stop")
	if len(stops) != 1 || stops[0].msg.GetStop().ContainerId != "ctr-orphan" {
		t.Fatalf("stops = %v", e.agents.kinds())
	}
	// Routes go out before anything is removed.
	if k := strings.Join(e.agents.kinds(), ","); !strings.HasPrefix(k, "routes,") {
		t.Fatalf("commands = %s", k)
	}
	y := string(e.agents.cmds("routes")[0].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(y, "127.0.0.1:40000") {
		t.Fatal(y)
	}
}

func TestRestartRecovery(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_rr", nil)
	d1 := e.queue("svc_rr", nil)
	e.wait(d1.ID, core.DeployLive)
	e.stop()

	// Simulate a crash during switching: new instance routed, old draining, journal on disk.
	os_ := e.st.Org(e.org)
	old := e.instances(d1.ID)[0]
	d2 := &core.Deployment{ID: "dep_crashed", ProjectID: e.proj, ServiceID: "svc_rr", EnvironmentID: e.env, Status: core.DeploySwitching, CreatedAt: time.Now()}
	_ = os_.CreateDeployment(ctx, d2)
	nw := &core.Instance{ID: "ins_new", DeploymentID: d2.ID, ServiceID: "svc_rr", EnvironmentID: e.env, NodeID: "node1", ContainerID: "ctr-new", BackendAddr: "127.0.0.1:39999", State: core.InstanceHealthy, Weight: 100}
	_ = os_.CreateInstance(ctx, nw)
	changed := old
	changed.Weight, changed.State = 0, core.InstanceDraining
	_ = os_.UpdateInstance(ctx, &changed)
	j := []journalEntry{{OrgID: e.org, DeploymentID: d2.ID, ServiceID: "svc_rr", EnvID: e.env, New: []string{nw.ID},
		Old: []oldRouting{{ID: old.ID, Weight: 100, State: core.InstanceHealthy}}, RoutesTouched: true}}
	b, _ := json.Marshal(j)
	if err := os.WriteFile(filepath.Join(e.dir, "deploy-journal.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	e.agents.reset()
	e.start()
	got := e.wait(d2.ID, core.DeployFailed)
	if got.Error != restartMsg {
		t.Fatalf("error = %q", got.Error)
	}
	o := e.instances(d1.ID)[0]
	if o.Weight != 100 || o.State != core.InstanceHealthy {
		t.Fatalf("old not restored: %+v", o)
	}
	if n := e.instances(d2.ID)[0]; n.State != core.InstanceFailed || n.Weight != 0 {
		t.Fatalf("new = %+v", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(e.agents.cmds("routes")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	y := string(e.agents.cmds("routes")[0].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(y, old.BackendAddr) || strings.Contains(y, "39999") {
		t.Fatalf("routes after recovery:\n%s", y)
	}
	// The node is connected, so the new container is removed at once (not left for a Hello
	// that may already have been handled before recovery ran).
	if p := e.o.PendingCleanup("node1"); len(p) != 0 {
		t.Fatalf("pending = %v", p)
	}
	removed := false
	for _, s := range e.agents.cmds("remove") {
		removed = removed || s.msg.GetRemove().GetContainerId() == "ctr-new"
	}
	if !removed {
		t.Fatalf("ctr-new not removed: %v", e.agents.kinds())
	}
	if b, _ := os.ReadFile(filepath.Join(e.dir, "deploy-journal.json")); string(b) != "[]" {
		t.Fatalf("journal not cleared: %s", b)
	}
}

func TestShutdownMidDeploy(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_s", nil)
	started := make(chan struct{}, 1)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			started <- struct{}{}
			time.Sleep(50 * time.Millisecond)
			return nil, context.Canceled, true
		}
		return nil, nil, false
	})
	d := e.queue("svc_s", nil)
	<-started
	e.stop()
	got := e.dep(d.ID)
	if got.Status != core.DeployFailed || !strings.Contains(got.Error, "shut down") {
		t.Fatalf("got %s %q", got.Status, got.Error)
	}
}

func TestStopService(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_del", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_del", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle() // the run's route sync after it ends, before the command log is counted
	e.agents.reset()
	if err := e.o.StopService(context.Background(), e.org, "svc_del"); err != nil {
		t.Fatal(err)
	}
	for _, i := range e.instances(d.ID) {
		if i.State != core.InstanceStopped || i.Weight != 0 {
			t.Fatalf("%+v", i)
		}
	}
	k := strings.Join(e.agents.kinds(), ",")
	if k != "routes,stop,remove,stop,remove" {
		t.Fatalf("commands = %s", k)
	}
	// Its domain stays, answered by the platform's not-ready page; nothing routes to the service.
	y := string(e.agents.cmds("routes")[0].msg.GetRoutes().TraefikYaml)
	if strings.Contains(y, "svc-svc_del") || strings.Contains(y, routing.DomainRouterPrefix+"dom_svc_del") ||
		!strings.Contains(y, routing.NotReadyRouterPrefix+"dom_svc_del") {
		t.Fatal(y)
	}
	// Another org cannot stop it.
	d2 := e.queue("svc_del", nil)
	e.wait(d2.ID, core.DeployLive)
	_ = e.o.StopService(context.Background(), "org_other", "svc_del")
	if e.routed("svc_del")[d2.ID] != 2 {
		t.Fatal("cross-org stop touched instances")
	}
}

func TestServiceLogs(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_l", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_l", nil)
	e.wait(d.ID, core.DeployLive)
	ch, err := e.o.ServiceLogs(context.Background(), e.org, "svc_l", e.env, core.LogOptions{Tail: 10})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for l := range ch {
		lines = append(lines, fmt.Sprintf("%v:%s", l.Stderr, l.Line))
	}
	if len(lines) != 6 {
		t.Fatalf("lines = %v", lines)
	}
	for _, want := range []string{"false:hello", "false:world", "true:oops"} {
		n := 0
		for _, l := range lines {
			if l == want {
				n++
			}
		}
		if n != 2 {
			t.Fatalf("%q x%d in %v", want, n, lines)
		}
	}
	lg := e.agents.cmds("logs")[0].msg.GetLogs()
	if lg.Tail != 10 || !contains(lg.Redact, secretValue) {
		t.Fatalf("logs cmd = %v", lg)
	}
	if _, err := e.o.ServiceLogs(context.Background(), e.org, "svc_l", e.env, core.LogOptions{InstanceID: "ins_nope"}); err == nil {
		t.Fatal("unknown instance accepted")
	}
	// Cancelling a follow stream sends StopStream.
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetLogs() != nil {
			return okRes(m), nil, true // acknowledged, then silent
		}
		return nil, nil, false
	})
	ctx, cancel := context.WithCancel(context.Background())
	ch, _ = e.o.ServiceLogs(ctx, e.org, "svc_l", e.env, core.LogOptions{Follow: true})
	time.Sleep(50 * time.Millisecond)
	cancel()
	for range ch {
	}
	if n := len(e.agents.cmds("stopstream")); n != 2 {
		t.Fatalf("stopstream = %d", n)
	}
}

func TestSubscribeTerminalAndOrgScope(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_t", nil)
	d := e.queue("svc_t", nil)
	e.wait(d.ID, core.DeployLive)
	ch, _ := e.o.Subscribe(e.org, d.ID)
	if got := statuses(t, ch); fmt.Sprint(got) != "[live]" {
		t.Fatalf("got %v", got)
	}
	ch, _ = e.o.Subscribe("org_other", d.ID)
	if got := statuses(t, ch); len(got) != 0 {
		t.Fatalf("cross-org subscribe got %v", got)
	}
}

func TestNodeRemovedQueuesRedeploy(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_n", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_n", nil)
	e.wait(d.ID, core.DeployLive)
	e.o.NodeRemoved(context.Background(), "node2")
	ds, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_n", e.env, 10)
	n := 0
	for _, d := range ds {
		if d.Trigger == "config" {
			n++
		}
	}
	if len(ds) != 2 || n != 1 {
		t.Fatalf("deployments = %+v", ds)
	}
}

func TestRedactor(t *testing.T) {
	r := NewRedactor([]string{"s3cr3t/value", "", "abc"})
	in := "a s3cr3t/value b " + base64.StdEncoding.EncodeToString([]byte("s3cr3t/value")) + " c " + url.QueryEscape("s3cr3t/value") + " d abc"
	got := r.String(in)
	if got != "a *** b *** c *** d ***" {
		t.Fatalf("got %q", got)
	}
	if NewRedactor().String("plain") != "plain" {
		t.Fatal("empty redactor changed text")
	}
}

func TestUnconfirmedRoutes(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_u", nil)
	d1 := e.queue("svc_u", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	d2 := e.queue("svc_u", nil)
	e.wait(d2.ID, core.DeployLive)
	// The old version keeps running while the connected ingress has not confirmed: it would
	// otherwise send traffic to a stopped container.
	waitEvent(t, e, d2.ID, "keeps running until every connected ingress node confirms")
	for len(e.agents.cmds("routes")) < 8 {
		time.Sleep(5 * time.Millisecond)
	}
	if len(e.agents.cmds("stop")) != 0 || e.instances(d1.ID)[0].State != core.InstanceDraining {
		t.Fatalf("old instance stopped before the routes were confirmed: %v", e.agents.kinds())
	}
	evs := e.events(d2.ID)
	if !strings.Contains(evs, "Warning: Ingress node(s) [node1]: Traefik has not confirmed") {
		t.Fatalf("events:\n%s", evs)
	}
	e.agents.mu.Lock()
	e.agents.unconfirmed = false
	e.agents.mu.Unlock()
	e.settle()
	waitEvent(t, e, d2.ID, "Ingress nodes confirmed the new routes.")
	k := strings.Join(e.agents.kinds(), ",")
	if strings.LastIndex(k, "routes") > strings.Index(k, "stop") {
		t.Fatalf("commands = %s", k)
	}
	if e.instances(d1.ID)[0].State != core.InstanceStopped {
		t.Fatal("old instance not drained")
	}
}

func TestWaitsForAWorker(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	_ = e.st.System().SetNodeStatus(ctx, "node1", core.NodeOffline, time.Now())
	e.service("svc_w", nil)
	d := e.queue("svc_w", nil)
	waitEvent(t, e, d.ID, "Waiting for a worker node to come online.")
	time.Sleep(60 * time.Millisecond) // a few poll rounds
	if got := e.dep(d.ID).Status; got != core.DeployQueued {
		t.Fatalf("status = %s, want queued", got)
	}
	if strings.Count(e.events(d.ID), "Waiting for a worker") != 1 {
		t.Fatal(e.events(d.ID))
	}
	_ = e.st.System().SetNodeStatus(ctx, "node1", core.NodeOnline, time.Now())
	n, _ := e.st.System().Node(ctx, "node1")
	e.o.OnHello(ctx, *n, &agentpb.Hello{NodeId: "node1"})
	e.wait(d.ID, core.DeployLive)
}

func TestShortHostRegisteredOnContainerAndStableAcrossRedeploy(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	env, err := os.Environment(ctx, e.env)
	if err != nil {
		t.Fatal(err)
	}
	env.DNSCode = "abc234"
	if err := os.UpdateEnvironment(ctx, env); err != nil {
		t.Fatal(err)
	}
	node, err := e.st.System().Node(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	node.ShortEnvironmentDNS, node.ShortServiceDNS = true, true
	if err := e.st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	svc := e.service("svc_web", func(s *core.Service) { s.DNSLabel = "svc-alpha-def567" })
	for attempt := 0; attempt < 3; attempt++ {
		if attempt == 2 {
			// Even an offline older agent must not receive a hostname its proxy cannot register.
			if err := e.st.System().UpsertNode(ctx, &core.Node{ID: "old-node", Status: core.NodeOffline, Version: "v99.0.0", ShortEnvironmentDNS: true}); err != nil {
				t.Fatal(err)
			}
		}
		d := e.queue("svc_web", nil)
		e.wait(d.ID, core.DeployLive)
	}
	runs := e.agents.cmds("run")
	if len(runs) != 3 {
		t.Fatalf("run count: %d", len(runs))
	}
	for index, command := range runs {
		run := command.msg.GetRun()
		want := env.ServiceHostname(svc.ID)
		if index == 1 {
			want = svc.ServiceHostname(*env)
		}
		if run.Env["BERTH_SERVICE_HOST"] != want {
			t.Fatal("runtime did not receive short hostname")
		}
		for _, host := range svc.ServiceHostnames(*env) {
			if !contains(run.NetworkAliases, host) {
				t.Fatalf("DNS alias %q was not registered", host)
			}
		}
		if run.Network != networkName(env.ID) {
			t.Fatal("DNS code changed network identity")
		}
	}
}
