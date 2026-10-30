package deploy

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Rule 7 regression tests: nothing is built or started in a preview waiting for approval, and
// a preview build never takes its commit from the environment at build time.

const (
	approvedSHA   = "1111111111111111111111111111111111111111"
	unapprovedSHA = "6666666666666666666666666666666666666666"
)

func (e *tenv) preview(id string, status core.EnvStatus, repoID int64) *core.Environment {
	e.t.Helper()
	env := &core.Environment{ID: id, ProjectID: e.proj, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, PRRepoID: repoID,
		Status: status, HeadSHA: unapprovedSHA, FromFork: true}
	if err := e.st.Org(e.org).CreateEnvironment(context.Background(), env); err != nil {
		e.t.Fatal(err)
	}
	return env
}

func (e *tenv) setEnvStatus(id string, st core.EnvStatus) {
	e.t.Helper()
	os := e.st.Org(e.org)
	env, err := os.Environment(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	env.Status = st
	if err := os.UpdateEnvironment(context.Background(), env); err != nil {
		e.t.Fatal(err)
	}
}

func gitService(repoID int64) func(*core.Service) {
	return func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main", GitHubRepoID: repoID}
	}
}

func TestPreviewPendingOrDeletedRefusesToRun(t *testing.T) {
	for _, st := range []core.EnvStatus{core.EnvPending, core.EnvDeleted} {
		t.Run(string(st), func(t *testing.T) {
			e := newTestEnv(t, 1)
			env := e.preview("env_pr1", st, 42)
			e.service("svc_app", gitService(42))
			d := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID; d.CommitSHA = approvedSHA })
			f := e.wait(d.ID, core.DeployFailed)
			if !strings.Contains(f.Error, "nothing is built or started") {
				t.Fatalf("error = %q", f.Error)
			}
			if n := len(e.agents.cmds("build")) + len(e.agents.cmds("run")); n != 0 {
				t.Fatalf("%d build/run commands sent: %v", n, e.agents.kinds())
			}
		})
	}
}

// The environment goes back to pending (a fork push) while the build runs: no instance starts.
func TestPreviewPendingAfterBuildStopsBeforeStart(t *testing.T) {
	e := newTestEnv(t, 1)
	env := e.preview("env_pr1", core.EnvActive, 42)
	e.service("svc_app", gitService(42))
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetBuild() != nil {
			e.setEnvStatus(env.ID, core.EnvPending)
		}
		return nil, nil, false
	})
	d := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID; d.CommitSHA = approvedSHA })
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "waiting for a member to approve") {
		t.Fatalf("error = %q", f.Error)
	}
	if len(e.agents.cmds("build")) != 1 || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("commands %v", e.agents.kinds())
	}
}

func TestPreviewBuildNeverUsesEnvironmentHead(t *testing.T) {
	e := newTestEnv(t, 1)
	env := e.preview("env_pr1", core.EnvActive, 42)
	e.service("svc_app", gitService(42))
	e.service("svc_other", gitService(77)) // another repository of the project

	// No commit named: refused, never the environment's head.
	d := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID })
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "names no commit") {
		t.Fatalf("error = %q", f.Error)
	}
	for _, b := range e.agents.cmds("build") {
		if b.msg.GetBuild().Ref == unapprovedSHA {
			t.Fatal("built the environment's (unapproved) head")
		}
	}
	// The commit pinned at queue time is what is built.
	d2 := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID; d.CommitSHA = approvedSHA })
	live := e.wait(d2.ID, core.DeployLive)
	builds := e.agents.cmds("build")
	if ref := builds[len(builds)-1].msg.GetBuild().Ref; ref != approvedSHA {
		t.Fatalf("ref = %q", ref)
	}
	// A rebuild without a commit (failover of a local image) builds the commit live there (as
	// the agent reported it).
	d3 := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID; d.Trigger = "config" })
	e.wait(d3.ID, core.DeployLive)
	builds = e.agents.cmds("build")
	if ref := builds[len(builds)-1].msg.GetBuild().Ref; ref != live.CommitSHA || ref == unapprovedSHA {
		t.Fatalf("failover ref = %q", ref)
	}
	// Services of other repositories build their branch.
	d4 := e.queue("svc_other", func(d *core.Deployment) { d.EnvironmentID = env.ID })
	e.wait(d4.ID, core.DeployLive)
	builds = e.agents.cmds("build")
	if ref := builds[len(builds)-1].msg.GetBuild().Ref; ref != "main" {
		t.Fatalf("other repository ref = %q", ref)
	}
}

type cloneSource struct{}

func (cloneSource) GitToken(context.Context, *core.Service) (string, error) {
	return "", nil
}
func (cloneSource) GitClone(context.Context, *core.Service) (string, string, error) {
	return "https://github.com/acme/real.git", "ghs_installation", nil
}

// A GitHub App service clones the URL its token source names, not the stored repo_url.
func TestBuildUsesTokenSourceCloneURL(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.tokens = cloneSource{}
	e.start()
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://attacker.example/x.git", Branch: "main", GitHubRepoID: 42}
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	b := e.agents.cmds("build")[0].msg.GetBuild()
	if b.RepoUrl != "https://github.com/acme/real.git" || b.GitToken != "ghs_installation" {
		t.Fatalf("build repo %q token %q", b.RepoUrl, b.GitToken)
	}
}

// A preview build is marked as such, so the agent runs it on the org's preview buildkitd with
// environment-scoped caches; a production build is not.
func TestPreviewBuildIsolatedFromProductionCache(t *testing.T) {
	e := newTestEnv(t, 1)
	env := e.preview("env_pr1", core.EnvActive, 42)
	e.service("svc_app", gitService(42))

	prod := e.queue("svc_app", nil)
	e.wait(prod.ID, core.DeployLive)
	pr := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID; d.CommitSHA = approvedSHA })
	e.wait(pr.ID, core.DeployLive)

	builds := e.agents.cmds("build")
	if len(builds) != 2 {
		t.Fatalf("builds = %d", len(builds))
	}
	if b := builds[0].msg.GetBuild(); b.GetPreview() {
		t.Fatalf("production build marked preview: %v", b)
	}
	if b := builds[1].msg.GetBuild(); !b.GetPreview() || b.GetEnvironmentId() != env.ID {
		t.Fatalf("preview build not isolated: preview=%v env=%q", b.GetPreview(), b.GetEnvironmentId())
	}
}

func TestPreviewBuildLegacyFleetAndPinnedNode(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprintf("pinned=%v", pinned), func(t *testing.T) {
			e := newTestEnv(t, 2)
			env := e.preview("env_pr1", core.EnvActive, 42)
			e.agents.mu.Lock()
			e.agents.legacyBuild = map[string]bool{"node1": true, "node2": !pinned}
			e.agents.mu.Unlock()
			e.service("svc_app", func(s *core.Service) {
				gitService(42)(s)
				if pinned {
					s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
				}
			})
			if pinned {
				if err := e.st.Org(e.org).SetVolumeNode(context.Background(), "svc_app", env.ID, "node1"); err != nil {
					t.Fatal(err)
				}
			}
			d := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID; d.CommitSHA = approvedSHA })
			failed := e.wait(d.ID, core.DeployFailed)
			if !strings.Contains(failed.Error, "upgrade") || len(e.agents.cmds("build")) != 0 {
				t.Fatalf("preview dispatched: %s", failed.Error)
			}
		})
	}
}
