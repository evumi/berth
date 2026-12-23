package deploy

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// A registry that has no address yet (Headscale down at panel start) leaves the image on the
// build node, so a builder-only node must not build it: no worker could run or fetch it.
func TestBuildWithoutRegistryAddressUsesAWorker(t *testing.T) {
	e := newTestEnv(t, 3)
	e.stop()
	e.reg = &fakeRegistry{ready: false}
	e.start()
	ctx := context.Background()
	shrinkNode(t, e, "node3", func(n *core.Node) { n.Worker = false })
	if err := e.st.System().SetNodeScheduling(ctx, "node3", store.NodeScheduling{Builder: true}); err != nil {
		t.Fatal(err)
	}
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
	})

	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	b := e.agents.cmds("build")[0]
	if b.node == "node3" || b.msg.GetBuild().GetPush() != nil {
		t.Fatalf("local image built on %s (push %v)", b.node, b.msg.GetBuild().GetPush())
	}
}
