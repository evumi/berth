package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type fakeRegistry struct{ ready bool }

func (r *fakeRegistry) ImageRef(org, svc, dep string) string {
	if !r.ready {
		return ""
	}
	return "100.64.0.1:5000/" + org + "/" + svc + ":" + dep
}
func (r *fakeRegistry) Auth() *agentpb.RegistryAuth {
	return &agentpb.RegistryAuth{Server: "100.64.0.1:5000", Username: "berth", Password: "reg-pass"}
}
func (r *fakeRegistry) Owns(image string) bool { return strings.HasPrefix(image, "100.64.0.1:5000/") }

func TestRedeployLocalImageStaysOnItsNode(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_local", gitService(0))
	first := e.queue("svc_local", nil)
	live := e.wait(first.ID, core.DeployLive)
	e.settle()
	home := e.instances(first.ID)[0].NodeID
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil && node != home {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "image is not on this node"}, nil, true
		}
		return nil, nil, false
	})
	redeploy := e.queue("svc_local", func(d *core.Deployment) {
		d.Image, d.CommitSHA = live.Image, live.CommitSHA
	})
	e.wait(redeploy.ID, core.DeployLive)
	if len(e.agents.cmds("build")) != 0 || len(e.agents.cmds("pull")) != 0 {
		t.Fatal("redeploy must reuse the local image")
	}
	for _, i := range e.instances(redeploy.ID) {
		if i.NodeID != home {
			t.Fatalf("local image placed on %s, stored on %s", i.NodeID, home)
		}
	}
}

func TestRegistryBuildRunsAnywhere(t *testing.T) {
	e := newTestEnv(t, 2)
	reg := &fakeRegistry{ready: true}
	e.stop()
	e.reg = reg
	e.start()
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
		s.Replicas = 2
	})
	d := e.queue("svc_app", nil)
	got := e.wait(d.ID, core.DeployLive)
	want := "100.64.0.1:5000/org1/svc_app:" + d.ID
	b := e.agents.cmds("build")[0].msg.GetBuild()
	if b.Image != want || b.Push.GetPassword() != "reg-pass" || got.Image != want {
		t.Fatalf("build image %q push %v, deployment image %q", b.Image, b.Push, got.Image)
	}
	nodes := map[string]bool{}
	for _, i := range e.instances(d.ID) {
		nodes[i.NodeID] = true
	}
	if len(nodes) != 2 {
		t.Fatalf("replicas on %v: a pushed image must not be pinned to the build node", nodes)
	}
	pulls := e.agents.cmds("pull")
	if len(pulls) != 2 {
		t.Fatalf("pulls = %d", len(pulls))
	}
	for _, p := range pulls {
		if p.msg.GetPull().GetAuth().GetUsername() != "berth" || p.msg.GetPull().GetImage() != want {
			t.Fatalf("pull = %v", p.msg.GetPull())
		}
	}
	for _, r := range e.agents.cmds("run") {
		if r.msg.GetRun().GetRegistryAuth().GetServer() != "100.64.0.1:5000" {
			t.Fatalf("run without registry auth: %v", r.msg.GetRun())
		}
	}

	// External images get no registry credentials.
	e.agents.reset()
	e.service("svc_web", nil)
	d2 := e.queue("svc_web", nil)
	e.wait(d2.ID, core.DeployLive)
	for _, p := range e.agents.cmds("pull") {
		if p.msg.GetPull().GetAuth() != nil {
			t.Fatal("registry credentials sent for a public image")
		}
	}

	// Registry not ready yet: P0 behaviour (local image, pinned to the build node).
	reg.ready = false
	e.agents.reset()
	d3 := e.queue("svc_app", nil)
	e.wait(d3.ID, core.DeployLive)
	b3 := e.agents.cmds("build")[0]
	if b3.msg.GetBuild().GetPush() != nil || !strings.HasPrefix(b3.msg.GetBuild().GetImage(), "berth/") {
		t.Fatalf("build = %v", b3.msg.GetBuild())
	}
	for _, i := range e.instances(d3.ID) {
		if i.NodeID != b3.node {
			t.Fatal("local image placed off the build node")
		}
	}
}

func TestOfflineNodeFailover(t *testing.T) {
	e := newTestEnv(t, 2, func(c *Config) { c.OfflineGrace = 30 * time.Millisecond })
	e.service("svc_api", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	ctx := context.Background()
	count := func() int {
		ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_api", e.env, 20)
		return len(ds)
	}

	// Back within the grace period: nothing moves.
	e.o.NodeDisconnected("node2")
	e.o.OnHello(ctx, core.Node{ID: "node2"}, &agentpb.Hello{})
	time.Sleep(100 * time.Millisecond)
	if count() != 1 {
		t.Fatal("redeployed although the node came back")
	}

	// Offline past the grace period: the service is redeployed on the remaining node with the
	// image that was live, and the dead instance is left for cleanup on reconnect.
	_ = e.st.System().SetNodeStatus(ctx, "node2", core.NodeOffline, time.Now())
	e.agents.mu.Lock()
	e.agents.offline["node2"] = true
	e.agents.mu.Unlock()
	e.o.NodeDisconnected("node2")
	var moved *core.Deployment
	deadline := time.Now().Add(5 * time.Second)
	for moved == nil && time.Now().Before(deadline) {
		ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_api", e.env, 20)
		for i := range ds {
			if ds[i].ID != d.ID && ds[i].Trigger == "config" {
				moved = &ds[i]
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if moved == nil {
		t.Fatal("no failover deployment")
	}
	live := e.wait(moved.ID, core.DeployLive)
	if live.Image != "nginx:1.27" {
		t.Fatalf("image %q", live.Image)
	}
	if !strings.Contains(e.events(moved.ID), "offline for more than") {
		t.Fatalf("events:\n%s", e.events(moved.ID))
	}
	for _, i := range e.instances(moved.ID) {
		if i.NodeID != "node1" {
			t.Fatalf("instance placed on %s", i.NodeID)
		}
	}
	e.settle()
	if got := e.routed("svc_api"); got[moved.ID] != 2 || got[d.ID] != 0 {
		t.Fatalf("routed = %v", got)
	}

	// No other worker online: nothing is queued.
	_ = e.st.System().SetNodeStatus(ctx, "node1", core.NodeOffline, time.Now())
	n := count()
	e.o.NodeDisconnected("node1")
	time.Sleep(100 * time.Millisecond)
	if count() != n {
		t.Fatal("failover queued without any worker online")
	}
}
