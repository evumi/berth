package api

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func newFinalWorker(t *testing.T, h *harness, world *world, name string) (string, workerView, core.Environment) {
	t.Helper()
	var p struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	world.owner.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": name}, &p)
	root := "/orgs/" + world.orgA + "/projects/" + p.Project.ID + "/worker"
	var doc workerView
	world.owner.must(201, "POST", root, map[string]string{}, &doc)
	return root, doc, p.Env
}

func TestWorkerRevisionDetailIsImmutableScopedAndOmitsLockfile(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	c := world.owner
	root, doc, _ := newFinalWorker(t, h, world, "Revision details")
	first := workerWrite{Revision: doc.Revision, Database: doc.Database, Dependencies: doc.Dependencies, Files: append(doc.Files, store.WorkerFile{Path: "functions/private.ts", Content: "export function GET(){return 'first revision'}"})}
	c.must(200, "PUT", root, first, &doc)
	old := doc.Revision
	must(t, h.db.Org(world.orgA).SetWorkerLockfile(context.Background(), doc.ProjectID, old, "private-lock-content"))
	second := workerWrite{Revision: old, Database: doc.Database, Dependencies: doc.Dependencies, Files: append(doc.Files, store.WorkerFile{Path: "functions/new.ts", Content: "export function GET(){return 'new revision'}"})}
	c.must(200, "PUT", root, second, &doc)
	var history store.WorkerDocument
	response := c.must(200, "GET", root+"/versions/"+old, nil, &history)
	if history.Revision != old || len(history.Files) != len(first.Files) {
		t.Fatal("history returned current draft or omitted files")
	}
	if strings.Contains(string(response.body), "private-lock-content") || strings.Contains(string(response.body), "lockfile") {
		t.Fatal("dependency lock exposed in API")
	}
	var current workerView
	c.must(200, "GET", root, nil, &current)
	if current.Revision != doc.Revision {
		t.Fatal("reading history changed current draft")
	}
	c.must(404, "GET", root+"/versions/missing", nil, nil)
	otherRoot, _, _ := newFinalWorker(t, h, world, "Other revision project")
	c.must(404, "GET", otherRoot+"/versions/"+old, nil, nil)
	h.createUser("revision-outsider@example.com", "long outsider test credential")
	outsider := h.login("revision-outsider@example.com", "long outsider test credential")
	outsider.must(404, "GET", root+"/versions/"+old, nil, nil)
}

func TestWorkerTesterChoosesHealthyInstanceOfLiveDeploymentOnly(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	c := world.owner
	ctx := context.Background()
	root, doc, production := newFinalWorker(t, h, world, "Live tester")
	scoped := h.db.Org(world.orgA)
	add := func(env string, status core.DeployStatus, state core.InstanceState, cid string, at time.Time) *core.Instance {
		d := &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: env, Status: status, CommitSHA: doc.Revision, Image: "worker-image", CreatedAt: at}
		must(t, scoped.CreateDeployment(ctx, d))
		in := &core.Instance{DeploymentID: d.ID, NodeID: "worker-node", ContainerID: cid, BackendAddr: "127.0.0.1:23456", State: state, CreatedAt: at}
		must(t, scoped.CreateInstance(ctx, in))
		return in
	}
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "worker-node", Status: core.NodeOnline}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "lost-node", Status: core.NodeOffline}))
	stamp := time.Now()
	selected := add(production.ID, core.DeployLive, core.InstanceHealthy, "live-container", stamp)
	// A replica of the live deployment on an offline node is still marked healthy; it is skipped.
	lost := &core.Instance{DeploymentID: selected.DeploymentID, NodeID: "lost-node", ContainerID: "lost-container", BackendAddr: "127.0.0.1:23457", State: core.InstanceHealthy, CreatedAt: stamp.Add(-time.Second)}
	must(t, scoped.CreateInstance(ctx, lost))
	add(production.ID, core.DeployStarting, core.InstanceHealthy, "new-starting-container", stamp.Add(time.Second))
	add(production.ID, core.DeployFailed, core.InstanceHealthy, "failed-container", stamp.Add(2*time.Second))
	var preview string
	for _, env := range doc.Service.Environments {
		if env.Kind == core.EnvPreview {
			preview = env.EnvironmentID
		}
	}
	add(preview, core.DeployLive, core.InstanceHealthy, "preview-container", stamp.Add(3*time.Second))
	agent := &workerInvoker{}
	h.s.d.DatabaseAgent = agent
	request := map[string]string{"environment_id": production.ID, "method": "GET", "path": "/"}
	c.must(200, "POST", root+"/invoke", request, nil)
	if agent.request == nil || agent.request.ExpectedContainerId != selected.ContainerID {
		t.Fatalf("tester selected non-live or wrong environment: %+v", agent.request)
	}
	selected.State = core.InstanceDraining
	must(t, scoped.UpdateInstance(ctx, selected))
	agent.request = nil
	c.must(503, "POST", root+"/invoke", request, nil)
	if agent.request != nil {
		t.Fatal("tester fell back to an unpublished or draining process")
	}
	c.must(200, "POST", root+"/invoke", map[string]string{"environment_id": preview, "method": "GET", "path": "/"}, nil)
	if agent.request.ExpectedContainerId != "preview-container" {
		t.Fatal("preview invocation used production")
	}
}

// Optional trusted fixture: Node's Fetch responses enforce immutable headers,
// unlike some Bun versions. This verifies the starter preserves redirect/body data.
func TestWorkerStarterHandlesImmutableResponseHeaders(t *testing.T) {
	if os.Getenv("BERTH_TEST_NODE") == "" {
		t.Skip("set BERTH_TEST_NODE=1 to verify the trusted TypeScript starter with Node")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, file := range starterWorker("none").Files {
		if file.Path == "__interceptor__.ts" {
			must(t, os.WriteFile(filepath.Join(dir, "interceptor.ts"), []byte(file.Content), 0600))
		}
	}
	source := `import interceptor, {onStart} from './interceptor.ts';
const runtime={state:new Map(),startedAt:new Date()};onStart(runtime);
for(const original of [Response.redirect('https://example.test/destination',307),await fetch('data:text/plain,upstream-body')]){
 let immutable=false;try{original.headers.set('x-probe','x')}catch{immutable=true}
 if(!immutable)throw new Error('fixture headers were mutable');
 const output=await interceptor({runtime},async()=>original);
 if(output.status!==original.status||output.statusText!==original.statusText||!output.headers.get('x-request-id')||original.headers.has('x-request-id'))throw new Error('response metadata changed');
 if(output.status===307&&output.headers.get('location')!=='https://example.test/destination')throw new Error('redirect lost');
 if(output.status===200&&await output.text()!=='upstream-body')throw new Error('body lost');
}
console.log(JSON.stringify({immutableResponses:2,requests:runtime.state.get('requests')}));`
	must(t, os.WriteFile(filepath.Join(dir, "check.mts"), []byte(source), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, node, "--experimental-strip-types", filepath.Join(dir, "check.mts"))
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("starter: %v\n%s", err, out)
	}
	var result struct {
		ImmutableResponses int `json:"immutableResponses"`
		Requests           int `json:"requests"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.ImmutableResponses != 2 || result.Requests != 2 {
		t.Fatalf("starter output: %s (%v)", out, err)
	}
}
