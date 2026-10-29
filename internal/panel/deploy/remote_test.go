package deploy

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

type readyRemote struct{}

func (readyRemote) Consume(context.Context, store.OrgStore, string) (*core.RemoteBuild, error) {
	return nil, nil
}
func (readyRemote) Ensure(_ context.Context, _ store.OrgStore, d *core.Deployment, _ *core.Service, _ *core.Environment, _ string) (*core.RemoteBuild, error) {
	return &core.RemoteBuild{ID: "rb_test", Status: core.RemoteReady, SourceSHA: d.CommitSHA, ImageRepo: "ghcr.io/test/web", ImageDigest: "sha256:" + strings.Repeat("a", 64)}, nil
}
func (readyRemote) Poll(context.Context, store.OrgStore, string) (*core.RemoteBuild, error) {
	panic("ready build should not poll")
}
func (readyRemote) Cancel(context.Context, store.OrgStore, string, core.RemoteBuildStatus) error {
	return nil
}

func TestRemoteBuildNeverCallsAgentBuild(t *testing.T) {
	e := newTestEnv(t, 1)
	// Set before queueing any deployment, so no worker can observe the assignment in flight.
	e.o.remote = readyRemote{}
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if p := m.GetPull(); p != nil {
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Pull{Pull: &agentpb.PullImageResult{VerifiedRevision: p.ExpectedRevision}}}, nil, true
		}
		return nil, nil, false
	})
	e.service("svc_remote", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/test/web", GitHubRepoID: 1}
		s.Build = core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{}}
	})
	d := e.queue("svc_remote", func(d *core.Deployment) { d.CommitSHA = strings.Repeat("b", 40) })
	e.wait(d.ID, core.DeployLive)
	if got := e.agents.cmds("build"); len(got) != 0 {
		t.Fatal("remote executor sent an agent Build")
	}
	got := e.dep(d.ID)
	if got.Image != "ghcr.io/test/web@sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("image=%q", got.Image)
	}
}

func TestRemoteUnavailableDoesNotFallback(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_remote", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit}
		s.Build = core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{}}
	})
	d := e.queue("svc_remote", nil)
	e.wait(d.ID, core.DeployFailed)
	if len(e.agents.cmds("build")) != 0 {
		t.Fatal("unavailable remote executor fell back to agent")
	}
}

type pendingRemote struct{ readyRemote }

func (pendingRemote) Ensure(_ context.Context, _ store.OrgStore, d *core.Deployment, _ *core.Service, _ *core.Environment, _ string) (*core.RemoteBuild, error) {
	return &core.RemoteBuild{ID: "rb_pending", DeploymentID: d.ID, Status: core.RemoteQueued}, nil
}
func (pendingRemote) Poll(context.Context, store.OrgStore, string) (*core.RemoteBuild, error) {
	return &core.RemoteBuild{ID: "rb_pending", Status: core.RemoteQueued}, nil
}
func remoteService(s *core.Service) {
	s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/test/web", GitHubRepoID: 1}
	s.Build = core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{}}
}
func remoteRevision(d *core.Deployment) { d.CommitSHA = strings.Repeat("b", 40) }

func TestRemotePendingReleasesWorkerAndCancellationNeverBuilds(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.Concurrency = 1 })
	e.o.remote = pendingRemote{}
	e.service("svc_remote", remoteService)
	e.service("svc_other", nil)
	d := e.queue("svc_remote", remoteRevision)
	e.wait(d.ID, core.DeployWaitingRunner)
	other := e.queue("svc_other", nil)
	e.wait(other.ID, core.DeployLive)
	if e.dep(d.ID).Status != core.DeployWaitingRunner {
		t.Fatal("remote did not remain pending")
	}
	if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d.ID, core.DeployWaitingRunner, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.Kick()
	e.settle()
	if e.dep(d.ID).Status != core.DeployCancelled {
		t.Fatal("cancelled remote changed status")
	}
	if len(e.agents.cmds("build")) != 0 {
		t.Fatal("cancelled remote fell back to agent build")
	}
	if len(e.instances(d.ID)) != 0 {
		t.Fatal("cancelled remote started an instance")
	}
}

func TestRemoteMissingRevisionProofFails(t *testing.T) {
	for _, proof := range []string{"", "wrong-revision"} {
		t.Run("proof="+proof, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.o.remote = readyRemote{}
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if m.GetPull() != nil {
					result := &agentpb.CommandResult{Ok: true}
					if proof != "" {
						result.Result = &agentpb.CommandResult_Pull{Pull: &agentpb.PullImageResult{VerifiedRevision: proof}}
					}
					return result, nil, true
				}
				return nil, nil, false
			})
			e.service("svc_remote", remoteService)
			d := e.queue("svc_remote", remoteRevision)
			got := e.wait(d.ID, core.DeployFailed)
			if !strings.Contains(got.Error, "verify the image revision") {
				t.Fatalf("error=%q", got.Error)
			}
			if len(e.agents.cmds("build")) != 0 || len(e.agents.cmds("run")) != 0 {
				t.Fatal("unverified remote artifact built or started")
			}
		})
	}
}

func TestRemoteRestartRecoversQueuedBuildWithoutAgentBuild(t *testing.T) {
	e := newTestEnv(t, 1)
	e.o.remote = pendingRemote{}
	e.service("svc_remote", remoteService)
	d := e.queue("svc_remote", remoteRevision)
	e.wait(d.ID, core.DeployWaitingRunner)
	e.stop()
	if got := e.dep(d.ID); got.Status != core.DeployWaitingRunner {
		t.Fatalf("shutdown status=%s error=%s", got.Status, got.Error)
	}
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if p := m.GetPull(); p != nil {
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Pull{Pull: &agentpb.PullImageResult{VerifiedRevision: p.ExpectedRevision}}}, nil, true
		}
		return nil, nil, false
	})
	sched := scheduler.New(e.st.System(), nil)
	router := routing.NewRefresher(e.st, e.agents, sched, e.secrets, routing.Options{}, nil)
	o, err := New(Config{DataDir: e.dir, PollInterval: 20 * time.Millisecond, CancelPoll: 10 * time.Millisecond, RouteRetry: 10 * time.Millisecond}, Deps{Store: e.st, Agents: e.agents, Placer: sched, Router: router, Secrets: e.secrets, Remote: readyRemote{}, GitTokens: StaticGitToken("ghp_tokenvalue123")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.o, e.cancel, e.done = o, cancel, done
	go func() { _ = o.Run(ctx); close(done) }()
	<-o.Loaded()
	e.wait(d.ID, core.DeployLive)
	if len(e.agents.cmds("build")) != 0 {
		t.Fatal("recovered remote used agent build")
	}
}

type gatedReadyRemote struct {
	readyRemote
	entered chan struct{}
	ready   chan struct{}
}

func (g gatedReadyRemote) Ensure(ctx context.Context, os store.OrgStore, d *core.Deployment, s *core.Service, v *core.Environment, platform string) (*core.RemoteBuild, error) {
	close(g.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-g.ready:
	}
	return g.readyRemote.Ensure(ctx, os, d, s, v, platform)
}

func TestRemoteReadyReacquiresWorkerCapacity(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.Concurrency = 1 })
	remote := gatedReadyRemote{entered: make(chan struct{}), ready: make(chan struct{})}
	e.o.remote = remote
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	pulled := make(chan struct{}, 1)
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if p := m.GetPull(); p != nil && p.ExpectedRevision != "" {
			pulled <- struct{}{}
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Pull{Pull: &agentpb.PullImageResult{VerifiedRevision: p.ExpectedRevision}}}, nil, true
		}
		if m.GetRun() != nil && m.GetRun().Image == "nginx:1.27" {
			close(started)
			<-release
		}
		return nil, nil, false
	})
	e.service("svc_remote", remoteService)
	e.service("svc_other", nil)
	d := e.queue("svc_remote", remoteRevision)
	select {
	case <-remote.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("remote did not start")
	}
	other := e.queue("svc_other", nil)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("second service did not acquire released slot")
	}
	close(remote.ready)
	select {
	case <-pulled:
		t.Fatal("ready remote exceeded worker concurrency")
	case <-time.After(200 * time.Millisecond):
	}
	once.Do(func() { close(release) })
	e.wait(other.ID, core.DeployLive)
	e.wait(d.ID, core.DeployLive)
	select {
	case <-pulled:
	default:
		t.Fatal("remote never resumed")
	}
}

func TestRemotePollRetryClassification(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{&github.APIError{Status: 503}, true},
		{&github.APIError{Status: 429}, true},
		{&github.APIError{Status: 403}, false},
		{&github.APIError{Status: 404}, false},
		{core.ErrConflict, false},
		{&net.DNSError{Err: "temporary failure", IsTemporary: true}, true},
	} {
		if got := retryRemotePoll(tt.err); got != tt.want {
			t.Errorf("retry(%v)=%v want %v", tt.err, got, tt.want)
		}
	}
}
