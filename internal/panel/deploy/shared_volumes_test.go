package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func sharingOwner(s *core.Service) {
	s.Name, s.Stateful, s.Strategy = "web", true, core.StrategyRecreate
	s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/app/uploads"}}
}

func sharingFollower(s *core.Service) {
	s.Name, s.Stateful, s.Strategy, s.Port, s.Public = "worker", true, core.StrategyRecreate, 0, false
	s.Kind = core.ServiceBackground
	s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/srv/uploads", FromService: "svc_web"}}
}

// serviceRuns are the RunContainer commands of a service's instances (by the berth.service label).
func serviceRuns(e *tenv, svcID string) []sent {
	var out []sent
	for _, s := range e.agents.cmds("run") {
		if s.msg.GetRun().GetLabels()["berth.service"] == svcID {
			out = append(out, s)
		}
	}
	return out
}

// The follower runs on the owner's node even where the scheduler would pick another one, and
// its container mounts the owner's engine volume in this environment, marked with the owner.
func TestSharedVolumeFollowerOnOwnerNodeMountsOwnerVolume(t *testing.T) {
	e := newTestEnv(t, 3)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	d1 := e.queue("svc_web", nil)
	e.wait(d1.ID, core.DeployLive)
	home := e.instances(d1.ID)[0].NodeID
	shrinkNode(t, e, home, func(n *core.Node) { n.MemoryMB = 100 }) // unpinned, the follower would go elsewhere
	d2 := e.queue("svc_worker", nil)
	e.wait(d2.ID, core.DeployLive)
	if got := e.instances(d2.ID)[0].NodeID; got != home {
		t.Fatalf("follower placed on %s, the owner's volume is on %s", got, home)
	}
	runs := serviceRuns(e, "svc_worker")
	if len(runs) != 1 || runs[0].node != home {
		t.Fatalf("follower runs %+v", runs)
	}
	vols := runs[0].msg.GetRun().GetVolumes()
	want := DockerVolumeName(e.org, "svc_web", e.env, "uploads")
	if len(vols) != 1 || vols[0].GetName() != want || vols[0].GetMountPath() != "/srv/uploads" || vols[0].GetFromService() != "svc_web" {
		t.Fatalf("follower mounts %+v, want %s at /srv/uploads from svc_web", vols, want)
	}
	// The owner's own mount is unchanged and carries no from_service.
	if ov := serviceRuns(e, "svc_web")[0].msg.GetRun().GetVolumes(); len(ov) != 1 || ov[0].GetName() != want || ov[0].GetFromService() != "" {
		t.Fatalf("owner mounts %+v", ov)
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), "svc_worker", e.env); pin != "" {
		t.Fatalf("pure follower recorded a volume pin %q, want empty", pin)
	}
}

// A restored generation of the owner's volume is what the follower mounts on its next run.
func TestSharedVolumeFollowerMountsOwnerGeneration(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	e.wait(e.queue("svc_web", nil).ID, core.DeployLive)
	if err := e.st.Org(e.org).SetVolumeGeneration(context.Background(), "svc_web", e.env, 2); err != nil {
		t.Fatal(err)
	}
	e.wait(e.queue("svc_worker", nil).ID, core.DeployLive)
	vols := serviceRuns(e, "svc_worker")[0].msg.GetRun().GetVolumes()
	if want := DockerVolumeNameGen(e.org, "svc_web", e.env, "uploads", 2); vols[0].GetName() != want {
		t.Fatalf("follower mounts %s, want the owner's generation %s", vols[0].GetName(), want)
	}
}

// Deployed together, the follower waits for the owner to create the volume (like a linked
// database), then starts next to it.
func TestSharedVolumeFollowerWaitsForOwner(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			select { // the owner's pull: hold it until the follower waits
			case <-release:
			case <-time.After(10 * time.Second):
			}
		}
		return nil, nil, false
	})
	dw := e.queue("svc_web", nil)
	df := e.queue("svc_worker", nil)
	waitEvent(t, e, df.ID, "Waiting for web to create volume uploads")
	close(release)
	e.wait(dw.ID, core.DeployLive)
	e.wait(df.ID, core.DeployLive)
	if !strings.Contains(e.events(df.ID), "Done waiting for web") {
		t.Fatalf("events:\n%s", e.events(df.ID))
	}
	if a, b := e.instances(dw.ID)[0].NodeID, e.instances(df.ID)[0].NodeID; a != b {
		t.Fatalf("owner on %s, follower on %s", a, b)
	}
}

// Without the owner's volume the follower fails with what to do, and never starts a container
// (which would create an empty volume of the owner's name). Messages are matched without their
// first letter: a deployment's error is capitalized.
func TestSharedVolumeFollowerFailsClearly(t *testing.T) {
	t.Run("owner never deployed", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.service("svc_web", sharingOwner)
		e.service("svc_worker", sharingFollower)
		d := e.wait(e.queue("svc_worker", nil).ID, core.DeployFailed)
		if !strings.Contains(d.Error, "olume uploads is shared from web, which has not run in this environment") || !strings.Contains(d.Error, "deploy web first") {
			t.Fatalf("error %q", d.Error)
		}
		if len(e.agents.cmds("run")) != 0 {
			t.Fatal("a container started without the owner's volume")
		}
	})
	t.Run("owner failed", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.service("svc_web", sharingOwner)
		e.service("svc_worker", sharingFollower)
		e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
			if m.GetPull() != nil {
				return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "manifest unknown"}, nil, true
			}
			return nil, nil, false
		})
		e.wait(e.queue("svc_web", nil).ID, core.DeployFailed)
		d := e.wait(e.queue("svc_worker", nil).ID, core.DeployFailed)
		if !strings.Contains(d.Error, "whose newest deployment in this environment") || !strings.Contains(d.Error, "failed before it created the volume") {
			t.Fatalf("error %q", d.Error)
		}
	})
	t.Run("owner's node cannot run it", func(t *testing.T) {
		e := newTestEnv(t, 2)
		e.service("svc_web", sharingOwner)
		e.service("svc_worker", sharingFollower)
		dw := e.queue("svc_web", nil)
		e.wait(dw.ID, core.DeployLive)
		home := e.instances(dw.ID)[0].NodeID
		shrinkNode(t, e, home, func(n *core.Node) { n.Status = core.NodeOffline })
		d := e.wait(e.queue("svc_worker", nil).ID, core.DeployFailed)
		if !strings.Contains(d.Error, "olume uploads is shared from another service and is on node "+home+", which cannot run this service now") {
			t.Fatalf("error %q", d.Error)
		}
		if len(serviceRuns(e, "svc_worker")) != 0 {
			t.Fatal("the follower started elsewhere")
		}
	})
	t.Run("owner changed since", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.service("svc_web", sharingOwner)
		e.service("svc_worker", sharingFollower)
		e.wait(e.queue("svc_web", nil).ID, core.DeployLive)
		// A write the API's check would refuse (the owner dropped the volume) is caught at run time.
		web, _ := e.st.Org(e.org).Service(context.Background(), "svc_web")
		web.Volumes = []core.Volume{{Name: "other", MountPath: "/other"}}
		if err := e.st.Org(e.org).UpdateService(context.Background(), web); err != nil {
			t.Fatal(err)
		}
		d := e.wait(e.queue("svc_worker", nil).ID, core.DeployFailed)
		if !strings.Contains(d.Error, "has no volume named uploads") {
			t.Fatalf("error %q", d.Error)
		}
	})
}

// Rule 7: in a preview the follower mounts the owner's volume of that preview, never
// production's, and waits for the owner there even though production's volume exists.
func TestSharedVolumePreviewGetsItsOwnPair(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	e.wait(e.queue("svc_web", nil).ID, core.DeployLive) // production's volume exists
	prev := e.openPreview("env_pr1")
	d := e.wait(e.queueIn("svc_worker", prev).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "has not run in this environment") {
		t.Fatalf("preview follower without a preview owner: %q", d.Error)
	}
	if len(serviceRuns(e, "svc_worker")) != 0 {
		t.Fatal("the preview follower started on production's volume")
	}
	e.wait(e.queueIn("svc_web", prev).ID, core.DeployLive)
	e.wait(e.queueIn("svc_worker", prev).ID, core.DeployLive)
	runs := serviceRuns(e, "svc_worker")
	vols := runs[len(runs)-1].msg.GetRun().GetVolumes()
	if want := DockerVolumeName(e.org, "svc_web", prev, "uploads"); vols[0].GetName() != want {
		t.Fatalf("preview follower mounts %s, want %s", vols[0].GetName(), want)
	}
	if strings.Contains(vols[0].GetName(), e.env) {
		t.Fatal("preview mounts a production volume")
	}
}

// Deleting a follower removes only the volumes named for it: the owner's volume stays and the
// owner keeps running. Deleting an owner with followers is refused before anything happens.
func TestSharedVolumeTeardown(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	dw := e.queue("svc_web", nil)
	e.wait(dw.ID, core.DeployLive)
	e.wait(e.queue("svc_worker", nil).ID, core.DeployLive)
	e.settle()
	ctx := context.Background()

	if _, err := e.o.DeleteService(ctx, e.org, "svc_web"); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "web shares its volumes with worker") {
		t.Fatalf("delete owner: %v", err)
	}
	if web, err := e.st.Org(e.org).Service(ctx, "svc_web"); err != nil || web.Deleting {
		t.Fatalf("refused delete touched the owner: %+v %v", web, err)
	}

	e.agents.reset()
	rep, err := e.o.DeleteService(ctx, e.org, "svc_worker")
	if err != nil {
		t.Fatal(err)
	}
	if cmds := e.agents.cmds("removevolumes"); len(cmds) != 0 {
		t.Fatalf("pure follower delete emitted removevolumes commands: %+v", cmds)
	}
	for _, v := range rep.VolumesRemoved {
		if strings.Contains(v, "svc_web") {
			t.Fatalf("owner's volume removed: %v", rep.VolumesRemoved)
		}
	}
	if got := e.instances(dw.ID)[0]; got.State != core.InstanceHealthy {
		t.Fatalf("owner instance %s after its follower was deleted", got.State)
	}
	// Now the owner can go.
	if _, err := e.o.DeleteService(ctx, e.org, "svc_web"); err != nil {
		t.Fatal(err)
	}
}

// A node move copies one service's volumes and stops only its writers, so services that share
// a volume are not moved (single migration and taking a node offline share offlineBlocker).
func TestSharedVolumeMovesRefused(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	dw := e.queue("svc_web", nil)
	e.wait(dw.ID, core.DeployLive)
	e.wait(e.queue("svc_worker", nil).ID, core.DeployLive)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	ctx := context.Background()
	home := e.instances(dw.ID)[0].NodeID
	to := "node1"
	if home == to {
		to = "node2"
	}
	for svc, want := range map[string]string{"svc_web": "its volumes are shared with worker", "svc_worker": "it mounts volume uploads of web"} {
		_, err := e.o.MigrateService(ctx, e.org, svc, e.env, to, "")
		if !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), want) {
			t.Fatalf("migrate %s: %v", svc, err)
		}
	}
	svc, _ := e.st.Org(e.org).Service(ctx, "svc_web")
	if reason, err := e.o.offlineBlocker(ctx, &offlineJob{org: e.org, env: e.env, svc: svc}); err != nil || !strings.Contains(reason, "not moved yet") {
		t.Fatalf("offline blocker %q %v", reason, err)
	}
}

// A quiesced backup of the owner stops the services that write to its volume too, and resume
// starts them again.
func TestSharedVolumeQuiesceHoldsFollowers(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", sharingFollower)
	e.wait(e.queue("svc_web", nil).ID, core.DeployLive)
	e.wait(e.queue("svc_worker", nil).ID, core.DeployLive)
	ctx := context.Background()
	resume, err := e.o.HoldQuiesce(ctx, e.org, "svc_web", e.env, "quiesced backup")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"svc_web", "svc_worker"} {
		insts, _ := e.st.Org(e.org).ServiceInstances(ctx, id, e.env)
		for _, i := range insts {
			if liveInstance(i.State) {
				t.Fatalf("%s instance %s still %s while the owner's volume is quiesced", id, i.ID, i.State)
			}
		}
	}
	if err := resume(ctx); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_worker", e.env, 10)
		if len(ds) >= 2 && ds[0].Status == core.DeployLive {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("follower not restarted after resume: %+v", ds)
		}
	}
}

// Without a cluster registry, a Git-built follower waits for the owner before building so its
// local image is built on the owner's pinned node rather than an arbitrary build node.
func TestSharedVolumeGitFollowerBuildsOnOwnerNodeWithoutRegistry(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_web", sharingOwner)
	e.service("svc_worker", func(s *core.Service) {
		sharingFollower(s)
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://example.com/app.git", Branch: "main"}
	})
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
		}
		return nil, nil, false
	})
	dw := e.queue("svc_web", nil)
	df := e.queue("svc_worker", nil)
	waitEvent(t, e, df.ID, "Waiting for web to create volume uploads")
	close(release)
	e.wait(dw.ID, core.DeployLive)
	e.wait(df.ID, core.DeployLive)
	home := e.instances(dw.ID)[0].NodeID
	builds := e.agents.cmds("build")
	if len(builds) != 1 || builds[0].node != home {
		t.Fatalf("follower built on %+v, owner pinned on %s", builds, home)
	}
	if got := e.instances(df.ID)[0].NodeID; got != home {
		t.Fatalf("follower placed on %s, want %s", got, home)
	}
}

// When the owner's pinned node has been removed, a follower waits if the owner is actively
// redeploying onto a live node, and fails with a removed-node error if the owner is not.
func TestSharedVolumeFollowerHandlesRemovedOwnerNode(t *testing.T) {
	t.Run("waits for redeploying owner to re-pin on a live node", func(t *testing.T) {
		e := newTestEnv(t, 2)
		e.service("svc_web", sharingOwner)
		e.service("svc_worker", sharingFollower)
		ctx := context.Background()
		if err := e.st.Org(e.org).SetVolumeNode(ctx, "svc_web", e.env, "node_gone"); err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
			if m.GetPull() != nil && m.GetPull().GetImage() == "nginx:1.27" {
				select {
				case <-release:
				case <-time.After(10 * time.Second):
				}
			}
			return nil, nil, false
		})
		dw := e.queue("svc_web", nil)
		df := e.queue("svc_worker", nil)
		waitEvent(t, e, df.ID, "Waiting for web to create volume uploads")
		close(release)
		e.wait(dw.ID, core.DeployLive)
		e.wait(df.ID, core.DeployLive)
		home := e.instances(dw.ID)[0].NodeID
		if got := e.instances(df.ID)[0].NodeID; got != home {
			t.Fatalf("follower placed on %s, owner re-pinned on %s", got, home)
		}
	})
	t.Run("fails clearly when owner is not deploying", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.service("svc_web", sharingOwner)
		e.service("svc_worker", sharingFollower)
		if err := e.st.Org(e.org).SetVolumeNode(context.Background(), "svc_web", e.env, "node_gone"); err != nil {
			t.Fatal(err)
		}
		d := e.wait(e.queue("svc_worker", nil).ID, core.DeployFailed)
		if !strings.Contains(d.Error, "node node_gone, which has been removed") {
			t.Fatalf("error = %q", d.Error)
		}
	})
}

// On a gVisor node file locks stay inside each service's sandbox, so a deployment warns, once,
// naming the services that hold the volume in this environment: the owner's first deployment
// has none yet, a follower names the owner and the followers already running. A node without
// gVisor shares the host's locks and says nothing, and so does a pair that shares no volume.
func TestSharedVolumeLockNotice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gv    bool
		share bool
	}{
		{"gVisor node, shared", true, true},
		{"no gVisor, shared", false, true},
		{"gVisor node, not shared", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 2)
			// node1 has gVisor, node2 does not: leave room on one of them only.
			full := "node2"
			if !tc.gv {
				full = "node1"
			}
			shrinkNode(t, e, full, func(n *core.Node) { n.MemoryMB = 100 })
			follower := func(name string) func(*core.Service) {
				return func(s *core.Service) {
					sharingFollower(s)
					s.Name = name
					if !tc.share {
						s.Volumes = nil
					}
				}
			}
			e.service("svc_web", sharingOwner)
			e.service("svc_worker", follower("worker"))
			e.service("svc_cron", follower("cron"))
			var deps []string
			for _, svc := range []string{"svc_web", "svc_worker", "svc_cron", "svc_web"} {
				d := e.queue(svc, nil)
				e.wait(d.ID, core.DeployLive)
				deps = append(deps, d.ID)
			}
			if got := e.instances(deps[0])[0].NodeID; (got == "node1") != tc.gv {
				t.Fatalf("owner placed on %s", got)
			}
			// Per deployment: the services named, "" for no warning.
			for i, with := range []string{"", "web", "web, worker", "cron, worker"} {
				if !tc.gv || !tc.share {
					with = ""
				}
				evs := e.events(deps[i])
				line := "Warning: volume uploads is shared with " + with + "; " + core.SharedVolumeLocks + "."
				if n := strings.Count(evs, "file locks"); with == "" && n != 0 || with != "" && (n != 1 || !strings.Contains(evs, line)) {
					t.Fatalf("deployment %d: want shared with %q, %d lock warnings:\n%s", i, with, n, evs)
				}
			}
		})
	}
}
