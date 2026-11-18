package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

// Progress reports a run's start once and its cancellation, for in-place notification cards.
func TestProgressHook(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	progress := make(chan string, 8)
	e.hooks = Hooks{Progress: func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus) {
		progress <- d.ID + " " + string(st)
	}}
	e.start()
	e.service("svc_x", nil)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	next := func() string {
		select {
		case p := <-progress:
			return p
		case <-time.After(5 * time.Second):
			return "none"
		}
	}
	if got := next(); got != d1.ID+" starting" {
		t.Fatalf("progress = %q", got)
	}
	inHealth := make(chan struct{}, 1)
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
	if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d2.ID, core.DeployStarting, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.Kick()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.events(d2.ID), "cancelled") && time.Now().Before(deadline) {
		select {
		case block <- struct{}{}:
		case <-time.After(10 * time.Millisecond):
		}
	}
	if a, b := next(), next(); a != d2.ID+" starting" || b != d2.ID+" cancelled" {
		t.Fatalf("progress = %q, %q", a, b)
	}
	select {
	case p := <-progress:
		t.Fatalf("unexpected progress %q", p)
	case <-time.After(100 * time.Millisecond):
	}
}

// Restart recovery fails an interrupted deployment and reports it through Progress, so its
// notification card does not keep saying "Deploying".
func TestProgressOnRestartRecovery(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_rp", nil)
	e.stop()
	progress := make(chan string, 4)
	e.hooks = Hooks{Progress: func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus) {
		progress <- d.ID + " " + string(st) + " " + svc.ID + " " + env.ID
	}}
	d := &core.Deployment{ID: "dep_interrupted", ProjectID: e.proj, ServiceID: "svc_rp", EnvironmentID: e.env, Status: core.DeployStarting, CreatedAt: time.Now()}
	if err := e.st.Org(e.org).CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]journalEntry{{OrgID: e.org, DeploymentID: d.ID, ServiceID: "svc_rp", EnvID: e.env}})
	if err := os.WriteFile(filepath.Join(e.dir, "deploy-journal.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.wait(d.ID, core.DeployFailed)
	select {
	case got := <-progress:
		if got != d.ID+" failed svc_rp "+e.env {
			t.Fatalf("progress = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not report the failure")
	}
}

// A failure that loses the status update to a concurrent cancel reports the cancel.
func TestProgressWhenFailureLosesToCancel(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_lc", nil)
	e.stop()
	progress := make(chan string, 4)
	e.hooks = Hooks{Progress: func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus) {
		progress <- d.ID + " " + string(st)
	}}
	e.start()
	os_ := e.st.Org(e.org)
	d := &core.Deployment{ID: "dep_lost", ProjectID: e.proj, ServiceID: "svc_lc", EnvironmentID: e.env, Status: core.DeployCancelled, CreatedAt: time.Now()}
	if err := os_.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	svc, err := os_.Service(ctx, "svc_lc")
	if err != nil {
		t.Fatal(err)
	}
	env, err := os_.Environment(ctx, e.env)
	if err != nil {
		t.Fatal(err)
	}
	// The run last set "starting"; the API has since moved it to cancelled.
	r := &run{o: e.o, os: os_, dep: d, svc: svc, env: env, status: core.DeployStarting, red: NewRedactor(), stopped: map[string]bool{},
		prepared: map[string]bool{}, wrote: map[string]core.InstanceState{}, serving: map[string]bool{}}
	r.fail(errors.New("health check failed"))
	select {
	case got := <-progress:
		if got != "dep_lost cancelled" {
			t.Fatalf("progress = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no progress for the lost failure")
	}
}

// A scale changes no version and posts no card, so Progress is never told about one:
// not when it starts, not when it is cancelled mid-run, not when restart recovery fails it.
func TestProgressIsNeverCalledForAScale(t *testing.T) {
	t.Run("cancelled while running", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.deployLive("svc_web", nil)
		rec := hooked(e)
		inHealth := make(chan struct{}, 1)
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
		sc, err := e.queueScale("svc_web", 3)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-inHealth:
		case <-time.After(5 * time.Second):
			t.Fatal("the scale never reached its health check")
		}
		if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), sc.ID, core.DeployStarting, core.DeployCancelled, "", time.Now()); err != nil {
			t.Fatal(err)
		}
		e.o.Kick()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(e.events(sc.ID), "cancelled") && time.Now().Before(deadline) {
			select {
			case block <- struct{}{}:
			case <-time.After(10 * time.Millisecond):
			}
		}
		waitEvent(t, e, sc.ID, "Deployment cancelled")
		e.settle()
		if e.dep(sc.ID).Status != core.DeployCancelled {
			t.Fatalf("status %s", e.dep(sc.ID).Status)
		}
		if rec.seen(&rec.progressed, sc.ID) {
			t.Fatalf("Progress was called for a cancelled scale: %v", rec.progressed)
		}
		// Control: the same hooks are told about an ordinary deployment.
		d := e.queue("svc_web", nil)
		e.agents.setHook(nil)
		e.wait(d.ID, core.DeployLive)
		if !rec.seen(&rec.progressed, d.ID) {
			t.Fatalf("control: Progress not called for a normal deployment: %v", rec.progressed)
		}
	})

	t.Run("interrupted by a panel restart", func(t *testing.T) {
		e := newTestEnv(t, 1)
		ctx := context.Background()
		e.service("svc_rs", nil)
		e.stop()
		progress := make(chan string, 8)
		e.hooks = Hooks{Progress: func(_ string, d core.Deployment, _ core.Service, _ core.Environment, st core.DeployStatus) {
			progress <- d.ID + " " + string(st)
		}}
		// The scale comes first in the journal; the ordinary deployment after it is the control.
		var entries []journalEntry
		for _, c := range []struct{ id, trigger string }{{"dep_scale_cut", core.TriggerScale}, {"dep_plain_cut", "manual"}} {
			d := &core.Deployment{ID: c.id, ProjectID: e.proj, ServiceID: "svc_rs", EnvironmentID: e.env, Status: core.DeployStarting, Trigger: c.trigger, CreatedAt: time.Now()}
			if err := e.st.Org(e.org).CreateDeployment(ctx, d); err != nil {
				t.Fatal(err)
			}
			entries = append(entries, journalEntry{OrgID: e.org, DeploymentID: d.ID, ServiceID: "svc_rs", EnvID: e.env})
		}
		b, _ := json.Marshal(entries)
		if err := os.WriteFile(filepath.Join(e.dir, "deploy-journal.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		e.start()
		e.wait("dep_scale_cut", core.DeployFailed)
		e.wait("dep_plain_cut", core.DeployFailed)
		var got []string
		timeout := time.After(5 * time.Second)
	collect:
		for {
			select {
			case p := <-progress:
				got = append(got, p)
				if p == "dep_plain_cut failed" {
					break collect
				}
			case <-timeout:
				t.Fatalf("recovery did not report the ordinary deployment: %v", got)
			}
		}
		// Anything about the scale would have arrived before or right after the control.
		select {
		case p := <-progress:
			got = append(got, p)
		case <-time.After(100 * time.Millisecond):
		}
		for _, p := range got {
			if strings.HasPrefix(p, "dep_scale_cut") {
				t.Fatalf("Progress was called for a scale failed by recovery: %v", got)
			}
		}
	})
}
