package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestHooks(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	var mu sync.Mutex
	var prepared []string
	finished := make(chan string, 4)
	e.hooks = Hooks{
		Prepare: func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) error {
			mu.Lock()
			defer mu.Unlock()
			prepared = append(prepared, svc.ID+"@"+env.ID)
			if svc.ID == "svc_bad" {
				return errors.New("no credentials")
			}
			return nil
		},
		Finished: func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus, msg string) {
			finished <- orgID + " " + svc.ID + " " + string(st) + " " + msg
		},
	}
	e.start()
	e.service("svc_db", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17.11-alpine"}
		s.Public, s.Stateful, s.Strategy, s.Port = false, true, core.StrategyRecreate, 5432
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql/data"}}
	})
	d := e.queue("svc_db", nil)
	e.wait(d.ID, core.DeployLive)
	select {
	case got := <-finished:
		if !strings.HasPrefix(got, "org1 svc_db live") {
			t.Fatalf("finished = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no finished hook")
	}
	pulls := e.agents.cmds("pull")
	if len(pulls) == 0 || pulls[0].msg.GetPull().GetImage() != "postgres:17.11-alpine" {
		t.Fatalf("database image not pulled: %v", e.agents.kinds())
	}
	var run *agentpb.RunContainer
	if runs := e.agents.cmds("run"); len(runs) > 0 {
		run = runs[0].msg.GetRun()
	}
	if run == nil || run.Volumes[0].Name != dockerVolumeName(e.org, "svc_db", e.env, "data") {
		t.Fatalf("run = %v", run)
	}

	e.service("svc_bad", nil)
	d2 := e.queue("svc_bad", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "ould not prepare") {
		t.Fatalf("error = %q", got.Error)
	}
	select {
	case f := <-finished:
		if !strings.Contains(f, "svc_bad failed") {
			t.Fatalf("finished = %q", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no finished hook for the failure")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prepared) != 2 || prepared[0] != "svc_db@"+e.env {
		t.Fatalf("prepared = %v", prepared)
	}
}

func TestVolumeNamesDoNotCollide(t *testing.T) {
	a := dockerVolumeName("org_a", "svc_x", "env_a", "data")
	for _, other := range []string{
		dockerVolumeName("org_b", "svc_x", "env_a", "data"),
		dockerVolumeName("org_a", "svc_y", "env_a", "data"),
		dockerVolumeName("org_a", "svc_x", "env_b", "data"),
		"data",
	} {
		if a == other {
			t.Fatalf("%s collides", a)
		}
	}
}

// Two orgs whose services both use a volume called "data" must get different Docker volumes.
func TestTwoOrgsSameVolumeName(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	if err := e.st.System().CreateOrg(ctx, &core.Org{ID: "org2"}, "usr2", nil); err != nil {
		t.Fatal(err)
	}
	env2, err := e.st.Org("org2").CreateProject(ctx, &core.Project{ID: "prj2"})
	if err != nil {
		t.Fatal(err)
	}
	vol := []core.Volume{{Name: "data", MountPath: "/data"}}
	e.service("svc_a", func(s *core.Service) { s.Volumes, s.Stateful = vol, true })
	b := &core.Service{ID: "svc_b", ProjectID: "prj2", Slug: "a", Port: 8080, Stateful: true, Volumes: vol,
		Source: core.Source{Type: core.SourceImage, Image: "nginx:1.27"}}
	if err := e.st.Org("org2").CreateService(ctx, b); err != nil {
		t.Fatal(err)
	}
	da := e.queue("svc_a", nil)
	e.wait(da.ID, core.DeployLive)
	db := &core.Deployment{ID: "dep_org2", OrgID: "org2", ProjectID: "prj2", ServiceID: "svc_b", EnvironmentID: env2.ID,
		Status: core.DeployQueued, Trigger: "manual", CreatedAt: time.Now()}
	if err := e.st.Org("org2").CreateDeployment(ctx, db); err != nil {
		t.Fatal(err)
	}
	e.o.Kick()
	deadline := time.Now().Add(10 * time.Second)
	for {
		d, err := e.st.Org("org2").Deployment(ctx, db.ID)
		if err == nil && d.Status == core.DeployLive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("org2 deployment: %+v %v", d, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	names := map[string]string{}
	for _, c := range e.agents.cmds("run") {
		rc := c.msg.GetRun()
		names[rc.GetLabels()["berth.org"]] = rc.GetVolumes()[0].GetName()
	}
	if len(names) != 2 || names["org1"] == names["org2"] || !strings.Contains(names["org2"], "org2") || names["org1"] == "data" {
		t.Fatalf("volumes per org: %v", names)
	}
}
