package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Draining a cordoned node moves stateless services off it and leaves services whose data is
// on the node there, reporting them.
func TestDrainNode(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	e.service("svc_api", func(s *core.Service) { s.Replicas = 2 })
	e.service("svc_up", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/uploads"}}
	})
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	v := e.queue("svc_up", nil)
	e.wait(v.ID, core.DeployLive)
	e.settle()
	home := e.instances(v.ID)[0].NodeID
	other := "node1"
	if home == other {
		other = "node2"
	}

	if err := e.st.System().SetNodeScheduling(ctx, home, store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	rep, err := e.o.DrainNode(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Moved) != 1 || rep.Moved[0].ServiceID != "svc_api" {
		t.Fatalf("moved %+v", rep.Moved)
	}
	if len(rep.Blocked) != 1 || rep.Blocked[0].ServiceID != "svc_up" || rep.Blocked[0].Reason != DrainVolumes {
		t.Fatalf("blocked %+v", rep.Blocked)
	}
	var moved *core.Deployment
	deadline := time.Now().Add(5 * time.Second)
	for moved == nil && time.Now().Before(deadline) {
		ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_api", e.env, 20)
		for i := range ds {
			if ds[i].ID != d.ID {
				moved = &ds[i]
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if moved == nil {
		t.Fatal("no move deployment")
	}
	e.wait(moved.ID, core.DeployLive)
	if !strings.Contains(e.events(moved.ID), "being drained") {
		t.Fatalf("events:\n%s", e.events(moved.ID))
	}
	for _, i := range e.instances(moved.ID) {
		if i.NodeID != other {
			t.Fatalf("instance on cordoned node %s", i.NodeID)
		}
	}

	// A redeploy of the volume service still lands on its cordoned data node.
	v2 := e.queue("svc_up", nil)
	e.wait(v2.ID, core.DeployLive)
	if got := e.instances(v2.ID)[0].NodeID; got != home {
		t.Fatalf("volume service placed on %s, data is on %s", got, home)
	}
}
