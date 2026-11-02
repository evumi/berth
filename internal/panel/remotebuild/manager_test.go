package remotebuild

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ghoidc"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/go-jose/go-jose/v4/jwt"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"
const trusted = "evumi/berth/.github/workflows/build.yml@refs/tags/v1"

type fakeGitHub struct {
	calls, cancels int
	inputs         map[string]string
	run            *github.WorkflowRun
	dispatchErr    error
	beforeReturn   func()
}

func (f *fakeGitHub) FindRepo(context.Context, store.OrgStore, int64) (*github.Repo, error) {
	return &github.Repo{ID: 1, InstallationID: 2}, nil
}
func (f *fakeGitHub) GetRepository(context.Context, int64, int64) (*github.ActionsRepository, error) {
	r := &github.ActionsRepository{ID: 1, FullName: "owner/repo", DefaultBranch: "main"}
	r.Owner.ID = 3
	return r, nil
}
func (f *fakeGitHub) DispatchWorkflow(_ context.Context, _, _ int64, _, _ string, in map[string]string) (*github.WorkflowDispatchResult, error) {
	f.calls++
	f.inputs = in
	f.run = &github.WorkflowRun{ID: 42, RunAttempt: 1, Status: "queued", Event: "workflow_dispatch", Path: ".github/workflows/build.yml", DisplayTitle: "berth " + in["berth_build_id"]}
	f.run.Repository.ID = 1
	if f.beforeReturn != nil {
		f.beforeReturn()
	}
	return &github.WorkflowDispatchResult{WorkflowRunID: 42}, f.dispatchErr
}
func (f *fakeGitHub) GetWorkflowRun(context.Context, int64, int64, int64) (*github.WorkflowRun, error) {
	if f.run == nil {
		return nil, github.ErrWorkflowRunNotFound
	}
	copy := *f.run
	return &copy, nil
}
func (f *fakeGitHub) FindWorkflowRun(context.Context, int64, int64, string, string) (*github.WorkflowRun, error) {
	return f.GetWorkflowRun(context.Background(), 0, 0, 0)
}
func (f *fakeGitHub) CancelWorkflowRun(context.Context, int64, int64, int64) error {
	f.cancels++
	return nil
}

type heads struct{}

func (heads) BranchHead(context.Context, store.OrgStore, *core.Service) (string, error) {
	return testSHA, nil
}

type verifier struct {
	c   *ghoidc.Claims
	err error
}

func (v *verifier) Verify(context.Context, string, string) (*ghoidc.Claims, error) { return v.c, v.err }

type fixture struct {
	m   *Manager
	db  store.Store
	os  store.OrgStore
	g   *fakeGitHub
	v   *verifier
	d   *core.Deployment
	s   *core.Service
	env *core.Environment
	now time.Time
}

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	db, e := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	must(t, e)
	t.Cleanup(func() { db.Close() })
	u := &core.User{Email: "a@example.com", Name: "a", PasswordHash: "x"}
	must(t, db.System().CreateUser(ctx, u))
	o := &core.Org{Slug: "org", Name: "org"}
	must(t, db.System().CreateOrg(ctx, o, u.ID, &core.OrgKey{WrappedDEK: []byte("key"), KEKVersion: 1}))
	os := db.Org(o.ID)
	p := &core.Project{Slug: "app", Name: "app"}
	env, e := os.CreateProject(ctx, p)
	must(t, e)
	s := &core.Service{ProjectID: p.ID, Slug: "web", Name: "web", Source: core.Source{Type: core.SourceGit, GitHubRepoID: 1, Branch: "main"}, Build: core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{Trigger: "dispatch", Workflow: ".github/workflows/build.yml", RunsOn: core.RunsOn{Labels: []string{"ubuntu-latest"}}}}}
	s.Defaults()
	must(t, os.CreateService(ctx, s))
	d := &core.Deployment{ServiceID: s.ID, EnvironmentID: env.ID, Trigger: "push"}
	must(t, os.CreateDeployment(ctx, d))
	f := &fixture{db: db, os: os, g: &fakeGitHub{}, v: &verifier{}, d: d, s: s, env: env, now: time.Now().UTC()}
	f.m, e = New(Config{Store: db, GitHub: f.g, Branches: heads{}, Verifier: f.v, PanelURL: "https://berth.example", Audience: "berth:test", AllowedReusableRefs: []string{trusted}, Now: func() time.Time { return f.now }})
	must(t, e)
	return f
}
func (f *fixture) ensure(t *testing.T) *core.RemoteBuild {
	t.Helper()
	b, e := f.m.Ensure(context.Background(), f.os, f.d, f.s, f.env, "linux/arm64")
	must(t, e)
	return b
}
func (f *fixture) callback(b *core.RemoteBuild) (*ghoidc.Claims, Report) {
	c := &ghoidc.Claims{Claims: jwt.Claims{ID: "jti-1", Expiry: jwt.NewNumericDate(f.now.Add(5 * time.Minute))}, RepositoryID: "1", RepositoryOwnerID: "3", WorkflowRef: "owner/repo/.github/workflows/build.yml@refs/heads/main", JobWorkflowRef: trusted, EventName: "workflow_dispatch", Ref: "refs/heads/main", RunID: "42", RunAttempt: "1", RunnerEnvironment: "github-hosted"}
	r := Report{BuildID: b.ID, RunID: 42, RunAttempt: 1, Status: "succeeded", Image: b.ImageRepo, Digest: "sha256:" + strings.Repeat("a", 64), BuiltSHA: testSHA}
	return c, r
}
func TestEnsurePersistsBeforeDispatchAndPins(t *testing.T) {
	f := setup(t)
	f.g.beforeReturn = func() {
		b, e := f.os.RemoteBuildForDeployment(context.Background(), f.d.ID)
		must(t, e)
		if b.Status != core.RemoteDispatching {
			t.Fatal(b.Status)
		}
	}
	b := f.ensure(t)
	if b.Status != core.RemoteQueued || b.RunID != 42 {
		t.Fatalf("%+v", b)
	}
	d, e := f.os.Deployment(context.Background(), f.d.ID)
	must(t, e)
	if d.CommitSHA != testSHA {
		t.Fatal(d.CommitSHA)
	}
	for k, want := range map[string]string{"sha": testSHA, "runs_on": "ubuntu-latest", "builder": "auto", "platform": "linux/arm64", "cache": "write"} {
		var config map[string]any
		must(t, json.Unmarshal([]byte(f.g.inputs["config"]), &config))
		if config[k] != want {
			t.Fatalf("%s=%q", k, config[k])
		}
	}
	var metadata struct {
		BuildEnv map[string]string `json:"build_env"`
	}
	must(t, json.Unmarshal([]byte(f.g.inputs["config"]), &metadata))
	for key, want := range map[string]string{"BERTH": "1", "BERTH_DEPLOYMENT_ID": f.d.ID, "BERTH_PROJECT_ID": f.s.ProjectID, "BERTH_ENV": "production", "BERTH_GIT_COMMIT_SHA": testSHA} {
		if metadata.BuildEnv[key] != want {
			t.Fatalf("%s = %q, want %q", key, metadata.BuildEnv[key], want)
		}
	}
	f.ensure(t)
	if f.g.calls != 1 {
		t.Fatal("redispatch")
	}
}
func TestRestartNeverRedispatchesIntent(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	b.RunID = 0
	b.Status = core.RemoteDispatching
	must(t, f.os.UpdateRemoteBuild(context.Background(), b, core.RemoteQueued))
	f.g.run = nil
	m, e := New(f.m.cfg)
	must(t, e)
	f.m = m
	b = f.ensure(t)
	if f.g.calls != 1 || b.Status != core.RemoteDispatching {
		t.Fatalf("calls=%d status=%s", f.g.calls, b.Status)
	}
}
func TestAmbiguousDispatchFindsRun(t *testing.T) {
	f := setup(t)
	f.g.dispatchErr = &github.DispatchAmbiguousError{Err: errors.New("network")}
	b := f.ensure(t)
	if b.RunID != 42 || f.g.calls != 1 {
		t.Fatalf("%+v", b)
	}
}
func TestCallbackBindings(t *testing.T) {
	tests := map[string]func(*ghoidc.Claims, *Report){"repository": func(c *ghoidc.Claims, r *Report) { c.RepositoryID = "99" }, "owner": func(c *ghoidc.Claims, r *Report) { c.RepositoryOwnerID = "99" }, "workflow": func(c *ghoidc.Claims, r *Report) { c.WorkflowRef = "evil" }, "reusable": func(c *ghoidc.Claims, r *Report) { c.JobWorkflowRef = "evil" }, "event": func(c *ghoidc.Claims, r *Report) { c.EventName = "push" }, "ref": func(c *ghoidc.Claims, r *Report) { c.Ref = "refs/heads/evil" }, "claim run": func(c *ghoidc.Claims, r *Report) { c.RunID = "43" }, "body run": func(c *ghoidc.Claims, r *Report) { r.RunID = 43 }, "attempt": func(c *ghoidc.Claims, r *Report) { c.RunAttempt = "2" }, "image": func(c *ghoidc.Claims, r *Report) { r.Image = "ghcr.io/evil/image" }, "sha": func(c *ghoidc.Claims, r *Report) { r.BuiltSHA = strings.Repeat("b", 40) }, "digest": func(c *ghoidc.Claims, r *Report) { r.Digest = "sha256:bad" }, "runner": func(c *ghoidc.Claims, r *Report) { c.RunnerEnvironment = "" }, "jti": func(c *ghoidc.Claims, r *Report) { c.ID = "" }}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			b := f.ensure(t)
			c, r := f.callback(b)
			mutate(c, &r)
			if e := f.m.accept(context.Background(), c, r); e == nil {
				t.Fatal("accepted invalid binding")
			}
			got, e := f.os.RemoteBuild(context.Background(), b.ID)
			must(t, e)
			if got.Status != core.RemoteQueued {
				t.Fatal(got.Status)
			}
		})
	}
}
func TestCallbackIdempotentAndAttempts(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	c, r := f.callback(b)
	c.RunAttempt = "2"
	r.RunAttempt = 2
	must(t, f.m.accept(context.Background(), c, r))
	must(t, f.m.accept(context.Background(), c, r))
	got, e := f.os.RemoteBuild(context.Background(), b.ID)
	must(t, e)
	if got.Status != core.RemoteReady || got.RunAttempt != 2 {
		t.Fatalf("%+v", got)
	}
	c.ID = "jti-2"
	c.RunAttempt = "1"
	r.RunAttempt = 1
	if !errors.Is(f.m.accept(context.Background(), c, r), core.ErrConflict) {
		t.Fatal("stale accepted")
	}
	c.RunAttempt = "2"
	r.RunAttempt = 2
	r.Digest = "sha256:" + strings.Repeat("b", 64)
	if !errors.Is(f.m.accept(context.Background(), c, r), core.ErrConflict) {
		t.Fatal("replacement digest accepted")
	}
}
func TestPollCannotOverwriteNewerAttempt(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	b.RunAttempt = 3
	must(t, f.os.UpdateRemoteBuild(context.Background(), b, b.Status))
	f.g.run.RunAttempt = 2
	f.g.run.Status = "completed"
	f.g.run.Conclusion = "failure"
	got, e := f.m.Poll(context.Background(), f.os, b.ID)
	must(t, e)
	if got.RunAttempt != 3 || got.Status != core.RemoteQueued {
		t.Fatalf("%+v", got)
	}
}
func TestCancellationTimeoutAndFailure(t *testing.T) {
	for _, kind := range []string{"cancel", "timeout", "failure", "deployment cancelled"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			b := f.ensure(t)
			switch kind {
			case "cancel":
				must(t, f.m.Cancel(context.Background(), f.os, b.ID, core.RemoteCancelled))
			case "timeout":
				f.now = f.now.Add(2 * time.Hour)
			case "failure":
				f.g.run.Status = "completed"
				f.g.run.Conclusion = "failure"
			case "deployment cancelled":
				must(t, f.os.UpdateDeploymentStatus(context.Background(), f.d.ID, core.DeployQueued, core.DeployCancelled, "", f.now))
			}
			got, e := f.m.Poll(context.Background(), f.os, b.ID)
			must(t, e)
			if !got.Status.Terminal() {
				t.Fatal(got.Status)
			}
			c, r := f.callback(b)
			if e = f.m.accept(context.Background(), c, r); e == nil {
				t.Fatal("terminal callback accepted")
			}
			if kind != "failure" && f.g.cancels == 0 {
				t.Fatal("run not cancelled")
			}
		})
	}
}
func TestCallbackHTTP(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	c, report := f.callback(b)
	f.v.c = c
	body, _ := json.Marshal(report)
	handler := f.m.Handler()
	for _, test := range []struct {
		name, body, auth string
		status           int
	}{{"missing token", string(body), "", 401}, {"oversize", strings.Repeat("x", 65537), "Bearer token", 413}, {"valid", string(body), "Bearer token", 200}} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/builds/callback", strings.NewReader(test.body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", test.auth)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
}
func TestForkPolicyAndPreviewInvalidation(t *testing.T) {
	f := setup(t)
	f.env = &core.Environment{ProjectID: f.s.ProjectID, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, PRRepoID: 1, FromFork: true, HeadSHA: testSHA}
	must(t, f.os.CreateEnvironment(context.Background(), f.env))
	f.d = &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "pr"}
	must(t, f.os.CreateDeployment(context.Background(), f.d))
	f.s.Build.Actions.RunsOn = core.RunsOn{Labels: []string{"custom-runner"}}
	must(t, f.os.UpdateService(context.Background(), f.s))
	if _, e := f.m.Ensure(context.Background(), f.os, f.d, f.s, f.env, ""); e == nil {
		t.Fatal("fork custom runner accepted")
	}
	f.s.Build.Actions.RunsOn = core.RunsOn{Labels: []string{"ubuntu-latest"}}
	must(t, f.os.UpdateService(context.Background(), f.s))
	b := f.ensure(t)
	var config map[string]any
	must(t, json.Unmarshal([]byte(f.g.inputs["config"]), &config))
	if config["cache"] != "none" || config["preview"] != true {
		t.Fatal("preview cache enabled")
	}
	c, r := f.callback(b)
	c.RunnerEnvironment = "self-hosted"
	if e := f.m.accept(context.Background(), c, r); e == nil {
		t.Fatal("fork runner mismatch accepted")
	}
	c.RunnerEnvironment = "github-hosted"
	f.env.HeadSHA = strings.Repeat("b", 40)
	must(t, f.os.UpdateEnvironment(context.Background(), f.env))
	if e := f.m.accept(context.Background(), c, r); e == nil {
		t.Fatal("changed fork head accepted")
	}
}

// failUpdateStore exercises rollback after the replay token insert, using real SQLite.
type failUpdateStore struct {
	store.Store
	fail bool
}
type failUpdateOrg struct {
	store.OrgStore
	fail bool
}

func (s *failUpdateStore) Org(id string) store.OrgStore {
	return &failUpdateOrg{s.Store.Org(id), s.fail}
}
func (s *failUpdateStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(tx store.Store) error { return fn(&failUpdateStore{tx, s.fail}) })
}
func (s *failUpdateOrg) UpdateRemoteBuild(ctx context.Context, b *core.RemoteBuild, from core.RemoteBuildStatus) error {
	if s.fail {
		return errors.New("injected write failure")
	}
	return s.OrgStore.UpdateRemoteBuild(ctx, b, from)
}
func TestReplayTokenAndArtifactAreAtomic(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	c, r := f.callback(b)
	wrapped := &failUpdateStore{f.db, true}
	f.m.cfg.Store = wrapped
	if e := f.m.accept(context.Background(), c, r); e == nil {
		t.Fatal("write should fail")
	}
	wrapped.fail = false
	must(t, f.m.accept(context.Background(), c, r))
	if e := f.db.System().UseBuildToken(context.Background(), c.ID, f.now.Add(time.Hour), f.now); !errors.Is(e, core.ErrConflict) {
		t.Fatalf("token not committed: %v", e)
	}
}
func TestReplayCannotBindAnotherBuild(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	c, r := f.callback(b)
	must(t, f.m.accept(context.Background(), c, r))
	d := &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "manual", CommitSHA: testSHA}
	must(t, f.os.CreateDeployment(context.Background(), d))
	f.d = d
	b = f.ensure(t)
	_, r = f.callback(b)
	if !errors.Is(f.m.accept(context.Background(), c, r), core.ErrConflict) {
		t.Fatal("jti reused for another build")
	}
}
func TestPreviewPendingAndClosedRefuseCallback(t *testing.T) {
	for _, status := range []core.EnvStatus{core.EnvPending, core.EnvDeleted, core.EnvArchiving, core.EnvArchived} {
		t.Run(string(status), func(t *testing.T) {
			f := setup(t)
			b := f.ensure(t)
			f.env.Status = status
			must(t, f.os.UpdateEnvironment(context.Background(), f.env))
			c, r := f.callback(b)
			if e := f.m.accept(context.Background(), c, r); e == nil {
				t.Fatal("inactive environment accepted")
			}
		})
	}
}
func TestConsumedAndNoopDoNotWake(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	count := 0
	f.m.cfg.Wake = func() { count++ }
	_, e := f.m.Poll(context.Background(), f.os, b.ID)
	must(t, e)
	if count != 0 {
		t.Fatal("no-op poll wakes orchestrator")
	}
	c, r := f.callback(b)
	must(t, f.m.accept(context.Background(), c, r))
	got, e := f.m.Consume(context.Background(), f.os, b.ID)
	must(t, e)
	if got.Status != core.RemoteConsumed {
		t.Fatal(got.Status)
	}
	must(t, f.m.accept(context.Background(), c, r))
}

func TestDispatchResponseAfterCancelStillCancelsRun(t *testing.T) {
	f := setup(t)
	f.g.beforeReturn = func() {
		b, e := f.os.RemoteBuildForDeployment(context.Background(), f.d.ID)
		must(t, e)
		must(t, f.m.Cancel(context.Background(), f.os, b.ID, core.RemoteCancelled))
	}
	b := f.ensure(t)
	if b.Status != core.RemoteCancelled || b.RunID != 42 || f.g.cancels != 1 {
		t.Fatalf("build=%+v cancels=%d", b, f.g.cancels)
	}
}
func TestLiveConsumedDuplicate(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	c, r := f.callback(b)
	must(t, f.m.accept(context.Background(), c, r))
	must(t, f.os.UpdateDeploymentStatus(context.Background(), f.d.ID, core.DeployQueued, core.DeployLive, "", f.now))
	got, e := f.m.Poll(context.Background(), f.os, b.ID)
	must(t, e)
	if got.Status != core.RemoteConsumed {
		t.Fatal(got.Status)
	}
	must(t, f.m.accept(context.Background(), c, r))
}
func TestWorkflowRunScopedLookup(t *testing.T) {
	f := setup(t)
	b := f.ensure(t)
	if e := f.m.WorkflowRun(context.Background(), "other-org", b.RepoID, b.RunID); !errors.Is(e, core.ErrNotFound) {
		t.Fatal(e)
	}
	f.g.run.Status = "in_progress"
	must(t, f.m.WorkflowRun(context.Background(), b.OrgID, b.RepoID, b.RunID))
	got, e := f.os.RemoteBuild(context.Background(), b.ID)
	must(t, e)
	if got.Status != core.RemoteInProgress {
		t.Fatal(got.Status)
	}
}

func TestNewerDeploymentRefusesCallbackAndConsume(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(map[bool]string{false: "callback", true: "consume"}[ready], func(t *testing.T) {
			f := setup(t)
			b := f.ensure(t)
			c, r := f.callback(b)
			if ready {
				must(t, f.m.accept(context.Background(), c, r))
			}
			d := &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "manual", CommitSHA: testSHA}
			must(t, f.os.CreateDeployment(context.Background(), d))
			var e error
			if ready {
				_, e = f.m.Consume(context.Background(), f.os, b.ID)
			} else {
				e = f.m.accept(context.Background(), c, r)
			}
			if !errors.Is(e, core.ErrConflict) {
				t.Fatalf("newer deployment not respected: %v", e)
			}
		})
	}
}
func TestSameRepoPreviewHeadChangeRefused(t *testing.T) {
	f := setup(t)
	f.env = &core.Environment{ProjectID: f.s.ProjectID, Kind: core.EnvPreview, Name: "pr-2", PRNumber: 2, PRRepoID: 1, HeadSHA: testSHA}
	must(t, f.os.CreateEnvironment(context.Background(), f.env))
	f.d = &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "pr"}
	must(t, f.os.CreateDeployment(context.Background(), f.d))
	b := f.ensure(t)
	f.env.HeadSHA = strings.Repeat("b", 40)
	must(t, f.os.UpdateEnvironment(context.Background(), f.env))
	c, r := f.callback(b)
	if e := f.m.accept(context.Background(), c, r); !errors.Is(e, core.ErrConflict) {
		t.Fatal(e)
	}
}

func TestSelfHostedForkUsesHostedPublisher(t *testing.T) {
	f := setup(t)
	f.env = &core.Environment{ProjectID: f.s.ProjectID, Kind: core.EnvPreview, Name: "pr-3", PRNumber: 3, PRRepoID: 1, FromFork: true, HeadSHA: testSHA}
	must(t, f.os.CreateEnvironment(context.Background(), f.env))
	f.d = &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "pr"}
	must(t, f.os.CreateDeployment(context.Background(), f.d))
	f.s.Build.Actions.RunsOn = core.RunsOn{Labels: []string{"self-hosted", "linux"}}
	f.s.Build.Actions.AllowForkOnSelfHosted = true
	f.s.Build.Actions.TimeoutMinutes = 90
	must(t, f.os.UpdateService(context.Background(), f.s))
	b := f.ensure(t)
	var config map[string]any
	must(t, json.Unmarshal([]byte(f.g.inputs["config"]), &config))
	if config["timeout_minutes"] != float64(90) {
		t.Fatal(config)
	}
	c, r := f.callback(b)
	must(t, f.m.accept(context.Background(), c, r))
}

func TestManagerRejectsUnsupportedImageRepository(t *testing.T) {
	for _, image := range []string{"docker.io/o/r", "ghcr.io/o/r:tag", "ghcr.io/o/r@sha256:bad"} {
		t.Run(image, func(t *testing.T) {
			f := setup(t)
			f.s.Build.Actions.ImageRepository = image
			must(t, f.os.UpdateService(context.Background(), f.s))
			if _, e := f.m.Ensure(context.Background(), f.os, f.d, f.s, f.env, ""); !errors.Is(e, core.ErrInvalid) {
				t.Fatal(e)
			}
			if f.g.calls != 0 {
				t.Fatal("invalid image dispatched")
			}
		})
	}
}

func TestConsumedArtifactRechecksAuthority(t *testing.T) {
	for _, scenario := range []string{"new deployment", "changed preview head"} {
		t.Run(scenario, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			if scenario == "changed preview head" {
				f.env = &core.Environment{ProjectID: f.s.ProjectID, Kind: core.EnvPreview, Name: "pr-recovery", PRNumber: 1, PRRepoID: f.s.Source.GitHubRepoID, HeadSHA: testSHA}
				must(t, f.os.CreateEnvironment(ctx, f.env))
				f.d = &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "pr"}
				must(t, f.os.CreateDeployment(ctx, f.d))
			}
			b := f.ensure(t)
			c, r := f.callback(b)
			must(t, f.m.accept(ctx, c, r))
			_, err := f.m.Consume(ctx, f.os, b.ID)
			must(t, err)
			if scenario == "new deployment" {
				must(t, f.os.CreateDeployment(ctx, &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Trigger: "manual", CreatedAt: f.now.Add(time.Minute)}))
			} else {
				f.env.HeadSHA = strings.Repeat("b", 40)
				must(t, f.os.UpdateEnvironment(ctx, f.env))
			}
			if _, err := f.m.Consume(ctx, f.os, b.ID); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("stale consumed artifact accepted: %v", err)
			}
		})
	}
}

func TestEnsureAcceptsOCISeparators(t *testing.T) {
	f := setup(t)
	f.s.Build.Actions.ImageRepository = "ghcr.io/owner/my__app--image"
	must(t, f.os.UpdateService(context.Background(), f.s))
	b := f.ensure(t)
	if b.ImageRepo != f.s.Build.Actions.ImageRepository {
		t.Fatal(b.ImageRepo)
	}
}

func TestPreviewBuildProductionURL(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.s.Public = true
	must(t, f.os.UpdateService(ctx, f.s))
	must(t, f.os.CreateDomain(ctx, &core.Domain{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Hostname: "prod.example.com"}))
	f.env = &core.Environment{ProjectID: f.s.ProjectID, Kind: core.EnvPreview, Name: "pr-production-url", PRNumber: 42, PRRepoID: f.s.Source.GitHubRepoID, HeadSHA: testSHA, Status: core.EnvActive}
	must(t, f.os.CreateEnvironment(ctx, f.env))
	must(t, f.os.CreateDomain(ctx, &core.Domain{ServiceID: f.s.ID, EnvironmentID: f.env.ID, Hostname: "pr.example.com", Generated: true}))
	f.d = &core.Deployment{ServiceID: f.s.ID, EnvironmentID: f.env.ID, CommitSHA: testSHA, Trigger: "pr"}
	must(t, f.os.CreateDeployment(ctx, f.d))
	f.ensure(t)
	var config struct {
		BuildEnv map[string]string `json:"build_env"`
	}
	must(t, json.Unmarshal([]byte(f.g.inputs["config"]), &config))
	if config.BuildEnv["BERTH_PROJECT_PRODUCTION_URL"] != "https://prod.example.com" || config.BuildEnv["BERTH_PUBLIC_URL"] != "https://pr.example.com" {
		t.Fatal(config.BuildEnv)
	}
}
