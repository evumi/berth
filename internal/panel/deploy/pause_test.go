package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// pausedPage is what a paused service's router rewrites to.
var pausedPage = errorpage.Path(errorpage.ServicePaused)

// lastRoutes is the newest Traefik document pushed to the ingress.
func (e *tenv) lastRoutes() string {
	e.t.Helper()
	routes := e.agents.cmds("routes")
	if len(routes) == 0 {
		e.t.Fatal("no routes pushed")
	}
	return string(routes[len(routes)-1].msg.GetRoutes().TraefikYaml)
}

func (e *tenv) svcRow(id string) *core.Service {
	e.t.Helper()
	s, err := e.st.Org(e.org).Service(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// resumed waits for the deployments a resume queued and returns them live.
func (e *tenv) resumed(ds []core.Deployment) []*core.Deployment {
	e.t.Helper()
	var out []*core.Deployment
	for _, d := range ds {
		out = append(out, e.wait(d.ID, core.DeployLive))
	}
	e.settle()
	return out
}

func TestPauseServiceStopsAndKeepsEverything(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	pr := e.openPreview("env_pr1")
	e.service("svc_app", func(s *core.Service) { s.Replicas = 2 })
	e.service("svc_db", withVolumes)
	live := map[string]string{}
	for _, env := range []string{e.env, pr} {
		for _, svc := range []string{"svc_app", "svc_db"} {
			live[svc+"|"+env] = e.wait(e.queueIn(svc, env).ID, core.DeployLive).ID
		}
	}
	e.settle()
	// Held before it is queued: queue kicks the dispatcher, which could otherwise start it
	// before the hold and the pause would then fail it instead of cancelling it.
	e.o.mu.Lock()
	e.o.held["svc_db|"]++
	e.o.mu.Unlock()
	queued := e.queue("svc_db", nil) // still queued when the pause starts
	e.agents.reset()

	svc, rep, err := e.o.PauseService(ctx, e.org, "svc_db")
	if err != nil {
		t.Fatal(err)
	}
	e.o.mu.Lock()
	delete(e.o.held, "svc_db|")
	e.o.mu.Unlock()
	if !svc.Paused || svc.PausedAt.IsZero() {
		t.Fatalf("service not marked paused: %+v", svc)
	}
	if rep.ContainersStopped != 2 || rep.ContainersQueued != 0 || rep.DeploymentsCancelled != 1 {
		t.Fatalf("report %+v", rep)
	}
	// Nothing of it is deleted: rows, the live deployments and the volumes stay.
	if e.dep(queued.ID).Status != core.DeployCancelled {
		t.Fatalf("queued deployment is %s", e.dep(queued.ID).Status)
	}
	for _, env := range []string{e.env, pr} {
		if d, err := os.LiveDeployment(ctx, "svc_db", env); err != nil || d.ID != live["svc_db|"+env] {
			t.Fatalf("live deployment in %s: %v %v", env, d, err)
		}
	}
	if n := len(e.agents.cmds("removevolumes")); n != 0 {
		t.Fatalf("a pause removed volumes: %v", e.agents.kinds())
	}
	if len(e.removals()) != 0 {
		t.Fatalf("a pause queued data removals: %v", e.removals())
	}
	// Its hostname answers with the paused page; the app is untouched.
	y := e.lastRoutes()
	if !strings.Contains(y, pausedPage) || !strings.Contains(y, "app.example.org") {
		t.Fatal(y)
	}
	for _, c := range e.runningContainers() {
		if i, err := os.Instance(ctx, strings.TrimPrefix(c, "ctr-")); err != nil || i.ServiceID != "svc_app" {
			t.Fatalf("container %s of a paused service still runs", c)
		}
	}
	if len(e.runningContainers()) != 4 {
		t.Fatalf("the app lost containers: %v", e.runningContainers())
	}
	// Nothing starts it: not a deployment, not a scale, not a move off its node.
	err = os.CreateDeployment(ctx, &core.Deployment{ID: "dep_late", ServiceID: "svc_db", EnvironmentID: e.env, Status: core.DeployQueued})
	if !errors.Is(err, core.ErrServicePaused) || !errors.Is(err, core.ErrConflict) {
		t.Fatalf("deployment of a paused service: %v", err)
	}
	e.o.moveOff(ctx, "node1", "which is tested")
	if ds, _ := os.Deployments(ctx, "svc_db", e.env, 10); len(ds) != 2 {
		t.Fatalf("a node move queued a deployment of a paused service: %+v", ds)
	}
	// Pausing again is a no-op, and another org cannot pause it.
	if _, rep, err := e.o.PauseService(ctx, e.org, "svc_db"); err != nil || rep.ContainersStopped != 0 {
		t.Fatalf("second pause: %+v %v", rep, err)
	}
	if _, _, err := e.o.PauseService(ctx, "org_other", "svc_app"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org pause: %v", err)
	}
	if _, _, err := e.o.ResumeService(ctx, "org_other", "svc_db", "usr1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org resume: %v", err)
	}
}

func TestResumeServiceStartsTheLastLiveImage(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	pr := e.openPreview("env_pr1")
	asleep := e.openPreview("env_pr2")
	e.service("svc_git", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://example.com/r.git", Branch: "main"}
	})
	before := map[string]*core.Deployment{}
	for _, env := range []string{e.env, pr, asleep} {
		d := e.queue("svc_git", func(d *core.Deployment) {
			d.EnvironmentID, d.CommitSHA = env, strings.Repeat("a", 40) // a preview builds a named commit only
		})
		before[env] = e.wait(d.ID, core.DeployLive)
	}
	e.settle()
	if _, _, err := e.o.ResumeService(ctx, e.org, "svc_git", "usr1"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("resume of a running service: %v", err)
	}
	if _, _, err := e.o.PauseService(ctx, e.org, "svc_git"); err != nil {
		t.Fatal(err)
	}
	if r := e.runningContainers(); len(r) != 0 {
		t.Fatalf("containers left: %v", r)
	}
	e.setEnvStatus(asleep, core.EnvSleeping)
	e.agents.reset()

	svc, ds, err := e.o.ResumeService(ctx, e.org, "svc_git", "usr1")
	if err != nil {
		t.Fatal(err)
	}
	if svc.Paused || !svc.PausedAt.IsZero() {
		t.Fatalf("still paused: %+v", svc)
	}
	// Production and the active preview start again; the sleeping preview waits for its wake.
	if len(ds) != 2 {
		t.Fatalf("queued %+v", ds)
	}
	for _, d := range e.resumed(ds) {
		src := before[d.EnvironmentID]
		if d.Trigger != core.TriggerResume || d.RollbackOf != src.ID || d.Image != src.Image || d.Image == "" || d.CreatedBy != "usr1" {
			t.Fatalf("resume deployment %+v, source %+v", d, src)
		}
		if d.IsRelease() {
			t.Fatal("a resume is not a release")
		}
		if !strings.Contains(e.events(d.ID), "Starting again from the image of deployment "+src.ID) {
			t.Fatalf("events:\n%s", e.events(d.ID))
		}
	}
	if n := len(e.agents.cmds("build")); n != 0 {
		t.Fatalf("a resume rebuilt the service %d time(s)", n)
	}
	if r := e.runningContainers(); len(r) != 2 {
		t.Fatalf("containers after the resume: %v", r)
	}
	if y := e.lastRoutes(); strings.Contains(y, pausedPage) {
		t.Fatal(y)
	}
	if ds, _ := os.Deployments(ctx, "svc_git", asleep, 10); len(ds) != 1 {
		t.Fatalf("a sleeping preview got a deployment: %+v", ds)
	}
}

// A service that was never deployed pauses and resumes without queueing anything.
func TestPauseResumeNeverDeployed(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_new", nil)
	if _, rep, err := e.o.PauseService(ctx, e.org, "svc_new"); err != nil || rep.ContainersStopped != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if y := e.lastRoutes(); !strings.Contains(y, pausedPage) {
		t.Fatal(y)
	}
	svc, ds, err := e.o.ResumeService(ctx, e.org, "svc_new", "usr1")
	if err != nil || len(ds) != 0 || svc.Paused {
		t.Fatalf("%+v %+v %v", svc, ds, err)
	}
	e.wait(e.queue("svc_new", nil).ID, core.DeployLive)
}

// A pause while the deployment is building or starting: the run is cancelled and waited for,
// its container is removed, and nothing starts afterwards.
func TestPauseDuringDeployment(t *testing.T) {
	for _, block := range []string{"pull", "run"} {
		t.Run(block, func(t *testing.T) {
			e := newTestEnv(t, 1)
			ctx := context.Background()
			e.service("svc_x", withVolumes)
			entered := make(chan struct{})
			e.agents.setHook(wrapUntilCancelled(e, block, entered))
			d := e.queue("svc_x", nil)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("never reached %s", block)
			}
			_, rep, err := e.o.PauseService(ctx, e.org, "svc_x")
			if err != nil {
				t.Fatal(err)
			}
			if rep.DeploymentsCancelled != 1 {
				t.Fatalf("report %+v", rep)
			}
			if got := e.dep(d.ID); got.Status != core.DeployFailed || !strings.Contains(got.Error, "paused") {
				t.Fatalf("deployment %s: %q", got.Status, got.Error)
			}
			if r := e.runningContainers(); len(r) != 0 {
				t.Fatalf("containers left: %v (commands %v)", r, e.agents.kinds())
			}
			n := len(e.agents.cmds("run"))
			time.Sleep(100 * time.Millisecond)
			if len(e.agents.cmds("run")) != n {
				t.Fatal("a container was started after the pause")
			}
		})
	}
}

// A crash between the mark and the stop leaves a paused service with containers; the startup
// sweep stops them. A deployment the crash left queued is refused when it runs.
func TestPausedServiceIsStoppedAfterACrash(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	e.service("svc_app", nil)
	e.service("svc_other", nil)
	e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
	e.wait(e.queue("svc_other", nil).ID, core.DeployLive)
	e.settle()
	e.o.mu.Lock()
	e.o.held["svc_app|"]++
	e.o.mu.Unlock()
	stale := e.queue("svc_app", nil)
	if err := os.SetServicePaused(ctx, "svc_app", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.mu.Lock()
	delete(e.o.held, "svc_app|")
	e.o.mu.Unlock()
	e.o.Kick()
	if got := e.wait(stale.ID, core.DeployFailed); !strings.Contains(got.Error, "paused") {
		t.Fatalf("stale deployment: %q", got.Error)
	}

	e.o.recoverTeardowns(ctx)
	for _, c := range e.runningContainers() {
		if i, err := os.Instance(ctx, strings.TrimPrefix(c, "ctr-")); err != nil || i.ServiceID != "svc_other" {
			t.Fatalf("container %s of a paused service still runs", c)
		}
	}
	if len(e.runningContainers()) != 1 {
		t.Fatalf("containers: %v", e.runningContainers())
	}
}

func TestPausePlatformServiceRefused(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_kv", func(s *core.Service) { s.Platform = core.PlatformValkey })
	if _, _, err := e.o.PauseService(context.Background(), e.org, "svc_kv"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("pause of a platform service: %v", err)
	}
	if e.svcRow("svc_kv").Paused {
		t.Fatal("platform service marked paused")
	}
}

// A database cluster pauses whole (members and proxies, no promotion, no data removal) and
// resumes with the same primary on the same volumes.
func TestPauseResumeDatabaseCluster(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	pgCluster(e, "svc_pg", 3)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	volumes := func() map[string]string {
		out := map[string]string{}
		for _, s := range e.agents.cmds("run") {
			r := s.msg.GetRun()
			if m, ok := r.GetEnv()[databases.EnvMember]; ok && len(r.GetVolumes()) > 0 {
				out[m] = r.GetVolumes()[0].GetName() + "@" + s.node
			}
		}
		return out
	}
	was := volumes()
	if len(was) != 3 {
		t.Fatalf("member volumes %v", was)
	}
	e.agents.reset()

	_, rep, err := e.o.PauseService(ctx, e.org, "svc_pg")
	if err != nil {
		t.Fatal(err)
	}
	if rep.ContainersStopped != 6 { // 3 members, 3 proxies
		t.Fatalf("report %+v", rep)
	}
	if r := e.runningContainers(); len(r) != 0 {
		t.Fatalf("containers left: %v", r)
	}
	if c := e.controls(); len(c) != 0 {
		t.Fatalf("a pause ran database control operations: %v", c)
	}
	if n := len(e.agents.cmds("removevolumes")); n != 0 {
		t.Fatalf("a pause removed volumes: %v", e.agents.kinds())
	}
	if ms := e.members("svc_pg"); len(ms) != 3 || e.primaryOf("svc_pg") != 0 {
		t.Fatalf("members after the pause: %+v", ms)
	}
	e.agents.reset()

	_, ds, err := e.o.ResumeService(ctx, e.org, "svc_pg", "usr1")
	if err != nil || len(ds) != 1 {
		t.Fatalf("%+v %v", ds, err)
	}
	e.resumed(ds)
	live := e.live("svc_pg")
	if len(live[0]) != 1 || len(live[1]) != 1 || len(live[2]) != 1 || len(live[databases.ProxyMember]) != 3 {
		t.Fatalf("instances after the resume: %+v", live)
	}
	if e.primaryOf("svc_pg") != 0 {
		t.Fatalf("primary moved to %d", e.primaryOf("svc_pg"))
	}
	now := volumes()
	for m, v := range was {
		if now[m] != v {
			t.Fatalf("member %s restarted on %s, was %s", m, now[m], v)
		}
	}
	for _, s := range e.agents.cmds("run") {
		if s.msg.GetRun().GetEnv()[databases.EnvReseed] == "1" {
			t.Fatalf("member %s was reseeded on resume", s.msg.GetRun().GetEnv()[databases.EnvMember])
		}
	}
}

// A resume that cannot queue anything leaves the service paused instead of resumed and stopped;
// one that can start somewhere resumes and reports what it queued.
func TestResumeThatQueuesNothingStaysPaused(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	pr := e.openPreview("env_pr1")
	e.service("svc_app", nil)
	e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
	e.settle()
	_, _, err := e.o.PauseService(ctx, e.org, "svc_app")
	if err != nil {
		t.Fatal(err)
	}
	was := e.svcRow("svc_app").PausedAt
	// An editor Worker deploys a stored revision; the live deployment names none, so the store
	// refuses the resume deployment.
	broken := e.svcRow("svc_app")
	image := broken.Source
	broken.Source = core.Source{Type: core.SourceWorker}
	if err := os.UpdateService(ctx, broken); err != nil {
		t.Fatal(err)
	}
	if _, ds, err := e.o.ResumeService(ctx, e.org, "svc_app", "usr1"); err == nil || len(ds) != 0 {
		t.Fatalf("resume: %+v %v", ds, err)
	}
	if got := e.svcRow("svc_app"); !got.Paused || !got.PausedAt.Equal(was) {
		t.Fatalf("after a resume that queued nothing: %+v", got)
	}
	if ds, _ := os.Deployments(ctx, "svc_app", e.env, 10); len(ds) != 1 {
		t.Fatalf("deployments: %+v", ds)
	}

	// With the source back it resumes; the preview, where it never ran, gets nothing.
	broken = e.svcRow("svc_app")
	broken.Source = image
	if err := os.UpdateService(ctx, broken); err != nil {
		t.Fatal(err)
	}
	svc, ds, err := e.o.ResumeService(ctx, e.org, "svc_app", "usr1")
	if err != nil || len(ds) != 1 || svc.Paused {
		t.Fatalf("resume: %+v %+v %v", svc, ds, err)
	}
	e.resumed(ds)
	if ds, _ := os.Deployments(ctx, "svc_app", pr, 10); len(ds) != 0 {
		t.Fatalf("preview deployments: %+v", ds)
	}
}

// Pause, resume and the paused sweep of one service take turns: a resume that arrives while
// a pause still stops containers is refused, and the sweep never cancels what a resume queued.
func TestPauseAndResumeTakeTurns(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_app", nil)
	e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
	e.settle()

	done, ok := e.o.pauseExclusive("svc_app")
	if !ok {
		t.Fatal("first turn refused")
	}
	if _, _, err := e.o.PauseService(ctx, e.org, "svc_app"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("pause during another turn = %v, want conflict", err)
	}
	// Another organization learns nothing about the service, busy or not.
	if _, _, err := e.o.PauseService(ctx, "org_other", "svc_app"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org pause during a turn = %v, want not found", err)
	}
	if e.svcRow("svc_app").Paused {
		t.Fatal("a refused pause marked the service")
	}
	done()
	if _, _, err := e.o.PauseService(ctx, e.org, "svc_app"); err != nil {
		t.Fatal(err)
	}

	done, _ = e.o.pauseExclusive("svc_app")
	if _, _, err := e.o.ResumeService(ctx, e.org, "svc_app", "usr1"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("resume during another turn = %v, want conflict", err)
	}
	if _, _, err := e.o.ResumeService(ctx, "org_other", "svc_app", "usr1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org resume during a turn = %v, want not found", err)
	}
	if !e.svcRow("svc_app").Paused {
		t.Fatal("a refused resume cleared the pause")
	}
	done()

	// The sweep had the service on its list as paused; by its turn the resume is done.
	_, ds, err := e.o.ResumeService(ctx, e.org, "svc_app", "usr1")
	if err != nil || len(ds) != 1 {
		t.Fatalf("resume: %+v %v", ds, err)
	}
	e.o.sweepPausedService(ctx, e.org, "svc_app")
	e.resumed(ds)
	if len(e.runningContainers()) != 1 {
		t.Fatalf("containers after the resume: %v", e.runningContainers())
	}
}

// refusingStore fails CreateDeployment in one environment.
type refusingStore struct {
	store.Store
	env string
}
type refusingOrg struct {
	store.OrgStore
	env string
}

func (s *refusingStore) Org(id string) store.OrgStore {
	return &refusingOrg{OrgStore: s.Store.Org(id), env: s.env}
}
func (o *refusingOrg) CreateDeployment(ctx context.Context, d *core.Deployment) error {
	if d.EnvironmentID == o.env {
		return errors.New("no space left on device")
	}
	return o.OrgStore.CreateDeployment(ctx, d)
}

// A resume that starts some environments and not others says which stayed stopped.
func TestResumeReportsEnvironmentsItCouldNotStart(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	pr := e.openPreview("env_pr1")
	e.service("svc_app", nil)
	e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
	e.wait(e.queueIn("svc_app", pr).ID, core.DeployLive)
	e.settle()
	if _, _, err := e.o.PauseService(ctx, e.org, "svc_app"); err != nil {
		t.Fatal(err)
	}
	e.stop()
	e.st = &refusingStore{Store: e.st, env: e.env}
	e.start()

	svc, ds, err := e.o.ResumeService(ctx, e.org, "svc_app", "usr1")
	var incomplete *ResumeIncomplete
	if !errors.As(err, &incomplete) {
		t.Fatalf("resume = %v, want *ResumeIncomplete", err)
	}
	if len(incomplete.Environments) != 1 || incomplete.Environments[0].EnvironmentID != e.env || incomplete.Environments[0].Name == "" {
		t.Fatalf("not started: %+v", incomplete.Environments)
	}
	if svc == nil || svc.Paused || len(ds) != 1 || ds[0].EnvironmentID != pr {
		t.Fatalf("resume: %+v %+v", svc, ds)
	}
	e.resumed(ds)
}
