package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// A stateless service whose image was built on the node (no registry) is rebuilt from source
// at the live commit on another worker; the node's instance keeps serving until it is live.
func TestOfflineRebuildsALocallyBuiltStatelessServiceElsewhere(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	if err := e.st.System().SetNodeScheduling(ctx, "node2", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	s := e.service("svc_web", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://example.org/r.git", Branch: "main"}
	})
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if got := e.instances(d.ID)[0].NodeID; got != "node1" {
		t.Fatalf("fixture: running on %s", got)
	}
	if err := e.st.System().SetNodeScheduling(ctx, "node2", store.NodeScheduling{Worker: true}); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	if err := e.o.TakeNodeOffline(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, "node1")
	if r.State != core.NodeOfflineDone || len(r.Items) != 1 || r.Items[0].Status != OfflineMoved {
		t.Fatalf("%+v", r)
	}
	builds := e.agents.cmds("build")
	if len(builds) != 1 || builds[0].node != "node2" {
		t.Fatalf("builds %+v", builds)
	}
	live, err := e.st.Org(e.org).LiveDeployment(ctx, s.ID, e.env)
	if err != nil || live.ID == d.ID || live.CommitSHA != "0123456789abcdef" {
		t.Fatalf("live %+v %v", live, err)
	}
	for _, i := range e.instances(live.ID) {
		if i.State == core.InstanceHealthy && i.NodeID != "node2" {
			t.Fatalf("replacement on %s", i.NodeID)
		}
	}
}

// An image-source service whose live image is local-only has nothing to rebuild: it keeps
// failing, and the reason says why.
func TestOfflineLocalOnlyImageWithoutSourceStillFails(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_img", nil)
	d := e.queue(s.ID, func(d *core.Deployment) {})
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if err := e.st.Org(e.org).SetDeploymentImage(context.Background(), d.ID, "berth/svc_img:1", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.o.TakeNodeOffline(context.Background(), "node1"); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, "node1")
	if r.State != core.NodeOfflineFailed || len(r.Items) != 1 || !strings.Contains(r.Items[0].Reason, "cannot be rebuilt") {
		t.Fatalf("%+v", r)
	}
}

func TestOfflineFailureReasonTellsToWidenRegions(t *testing.T) {
	svc := &core.Service{DeploymentRegions: []string{"us"}}
	got := offlineFailureReason(svc, errNoRegionDestination)
	if !strings.Contains(got, "deployment regions us") || !strings.Contains(got, "widen the service's deployment regions") {
		t.Fatal(got)
	}
	if got := offlineFailureReason(&core.Service{}, errNoRegionDestination); strings.Contains(got, "widen") {
		t.Fatal(got)
	}
}
