package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// A builder-only arm64 node (a Mac mini) cross-builds for amd64 workers; on a mixed cluster it
// builds natively and the image runs only on workers of its architecture.
func TestArchAwareBuildAndPlacement(t *testing.T) {
	e := newTestEnv(t, 3)
	e.stop()
	e.reg = &fakeRegistry{ready: true}
	e.start()
	ctx := context.Background()
	for _, id := range []string{"node1", "node2"} {
		shrinkNode(t, e, id, func(n *core.Node) { n.Arch = "amd64" })
	}
	shrinkNode(t, e, "node3", func(n *core.Node) { n.Arch = "arm64" })
	if err := e.st.System().SetNodeScheduling(ctx, "node3", store.NodeScheduling{Builder: true}); err != nil {
		t.Fatal(err)
	}
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
		s.Replicas = 2
	})

	d := e.queue("svc_app", nil)
	got := e.wait(d.ID, core.DeployLive)
	b := e.agents.cmds("build")[0]
	if b.node != "node3" || b.msg.GetBuild().GetPlatform() != "linux/amd64" || got.ImageArch != "amd64" {
		t.Fatalf("build on %s for %q, arch %q", b.node, b.msg.GetBuild().GetPlatform(), got.ImageArch)
	}
	for _, i := range e.instances(d.ID) {
		if i.NodeID == "node3" {
			t.Fatal("instance on the builder-only node")
		}
	}

	// Mixed workers: native arm64 build, placed on the arm64 worker only.
	shrinkNode(t, e, "node2", func(n *core.Node) { n.Arch = "arm64" })
	e.settle()
	e.agents.reset()
	d2 := e.queue("svc_app", nil)
	got = e.wait(d2.ID, core.DeployLive)
	if p := e.agents.cmds("build")[0].msg.GetBuild().GetPlatform(); p != "" || got.ImageArch != "arm64" {
		t.Fatalf("platform %q arch %q", p, got.ImageArch)
	}
	for _, i := range e.instances(d2.ID) {
		if i.NodeID != "node2" {
			t.Fatalf("arm64 image placed on %s", i.NodeID)
		}
	}

	// An agent that ignores the platform is caught instead of shipping a wrong-arch image.
	shrinkNode(t, e, "node2", func(n *core.Node) { n.Arch = "amd64" })
	e.settle()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if b := m.GetBuild(); b != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_Build{Build: &agentpb.BuildResult{Image: b.Image}}}, nil, true
		}
		return nil, nil, false
	})
	f := e.wait(e.queue("svc_app", nil).ID, core.DeployFailed)
	if !strings.Contains(f.Error, "update its agent") {
		t.Fatalf("error %q", f.Error)
	}
}
