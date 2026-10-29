package api

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestNormalizeBuild(t *testing.T) {
	git := func(b core.Build) *core.Service {
		return &core.Service{Slug: "web", Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/VirgoOne/Rolling-Whoami",
			GitHubRepoID: 7}, Build: b}
	}
	actions := func(a *core.ActionsBuild) core.Build {
		return core.Build{Executor: core.BuildExecutorActions, Actions: a}
	}
	labels := func(n int) []string {
		l := make([]string, n)
		for i := range l {
			l[i] = "l"
		}
		return l
	}
	for _, c := range []struct {
		name  string
		svc   *core.Service
		field string // "" = valid
		check func(*testing.T, *core.Service)
	}{
		{name: "default stays berth", svc: git(core.Build{}), check: func(t *testing.T, s *core.Service) {
			if s.Build.Remote() || s.ProductionDeploy != core.ProductionDeployAuto {
				t.Fatalf("%+v %q", s.Build, s.ProductionDeploy)
			}
		}},
		{name: "berth drops actions", svc: git(core.Build{Executor: core.BuildExecutorBerth, Actions: &core.ActionsBuild{}}),
			check: func(t *testing.T, s *core.Service) {
				if s.Build.Actions != nil {
					t.Fatal("kept actions")
				}
			}},
		{name: "actions defaults", svc: git(actions(nil)), check: func(t *testing.T, s *core.Service) {
			a := s.Build.Actions
			if a.Trigger != core.ActionsTriggerDispatch || a.Workflow != ".github/workflows/berth-build.yml" ||
				a.ImageRepository != "ghcr.io/virgoone/rolling-whoami/web" || a.TimeoutMinutes != 60 ||
				len(a.RunsOn.Labels) != 1 || a.RunsOn.Labels[0] != "ubuntu-latest" {
				t.Fatalf("%+v", a)
			}
		}},
		{name: "fork on self-hosted only means something on self-hosted", svc: git(actions(&core.ActionsBuild{AllowForkOnSelfHosted: true})),
			check: func(t *testing.T, s *core.Service) {
				if s.Build.Actions.AllowForkOnSelfHosted {
					t.Fatal("kept for github-hosted")
				}
			}},
		{name: "self-hosted group", svc: git(actions(&core.ActionsBuild{RunsOn: core.RunsOn{Group: "berth-builders", Labels: []string{"linux"}},
			AllowForkOnSelfHosted: true})), check: func(t *testing.T, s *core.Service) {
			if !s.Build.Actions.AllowForkOnSelfHosted {
				t.Fatal("dropped for self-hosted")
			}
		}},
		{name: "custom runner preserves fork opt-in", svc: git(actions(&core.ActionsBuild{RunsOn: core.RunsOn{Labels: []string{"my-builder"}}, AllowForkOnSelfHosted: true})), check: func(t *testing.T, s *core.Service) {
			if !s.Build.Actions.AllowForkOnSelfHosted {
				t.Fatal("custom runner lost opt-in")
			}
		}},
		{name: "OCI separators", svc: git(actions(&core.ActionsBuild{ImageRepository: "ghcr.io/owner/my__app--image"}))},
		{name: "manual production", svc: &core.Service{Source: core.Source{Type: core.SourceGit}, ProductionDeploy: "manual"}},
		{name: "unknown production mode", svc: &core.Service{ProductionDeploy: "sometimes"}, field: "production_deploy"},
		{name: "unknown executor", svc: git(core.Build{Executor: "jenkins"}), field: "build.executor"},
		{name: "image service", svc: &core.Service{Source: core.Source{Type: core.SourceImage, Image: "nginx"}, Build: actions(nil)}, field: "build.executor"},
		{name: "git without app", svc: &core.Service{Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/o/r"}, Build: actions(nil)},
			field: "build.executor"},
		{name: "external not yet", svc: git(actions(&core.ActionsBuild{Trigger: core.ActionsTriggerExternal})), field: "build.actions.trigger"},
		{name: "workflow outside workflows", svc: git(actions(&core.ActionsBuild{Workflow: "build.yml"})), field: "build.actions.workflow"},
		{name: "workflow traversal", svc: git(actions(&core.ActionsBuild{Workflow: ".github/workflows/../../x.yml"})), field: "build.actions.workflow"},
		{name: "label with spaces", svc: git(actions(&core.ActionsBuild{RunsOn: core.RunsOn{Labels: []string{"a b"}}})), field: "build.actions.runs_on"},
		{name: "label expression", svc: git(actions(&core.ActionsBuild{RunsOn: core.RunsOn{Labels: []string{"${{ secrets.X }}"}}})), field: "build.actions.runs_on"},
		{name: "too many labels", svc: git(actions(&core.ActionsBuild{RunsOn: core.RunsOn{Labels: labels(11)}})), field: "build.actions.runs_on"},
		{name: "bad group", svc: git(actions(&core.ActionsBuild{RunsOn: core.RunsOn{Group: "a/b"}})), field: "build.actions.runs_on"},
		{name: "image with tag", svc: git(actions(&core.ActionsBuild{ImageRepository: "ghcr.io/o/r:latest"})), field: "build.actions.image_repository"},
		{name: "image with digest", svc: git(actions(&core.ActionsBuild{ImageRepository: "ghcr.io/o/r@sha256:" + strings.Repeat("a", 64)})),
			field: "build.actions.image_repository"},
		{name: "image uppercase", svc: git(actions(&core.ActionsBuild{ImageRepository: "ghcr.io/O/r"})), field: "build.actions.image_repository"},
		{name: "image without registry", svc: git(actions(&core.ActionsBuild{ImageRepository: "library/app"})), field: "build.actions.image_repository"},
		{name: "timeout too short", svc: git(actions(&core.ActionsBuild{TimeoutMinutes: 2})), field: "build.actions.timeout_minutes"},
		{name: "timeout too long", svc: git(actions(&core.ActionsBuild{TimeoutMinutes: 361})), field: "build.actions.timeout_minutes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := normalizeBuild(c.svc)
			if c.field == "" {
				if err != nil {
					t.Fatal(err)
				}
				if c.check != nil {
					c.check(t, c.svc)
				}
				return
			}
			e, ok := err.(*Error)
			if !ok || e.Field != c.field {
				t.Fatalf("want invalid %s, got %v", c.field, err)
			}
		})
	}
}

// normalizeBuild never writes through the pointer it was given (PATCH decodes into a copy of
// the stored service).
func TestNormalizeBuildCopies(t *testing.T) {
	a := &core.ActionsBuild{RunsOn: core.RunsOn{Labels: []string{"x"}}}
	s := &core.Service{Slug: "web", Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/o/r", GitHubRepoID: 1},
		Build: core.Build{Executor: core.BuildExecutorActions, Actions: a}}
	if err := normalizeBuild(s); err != nil {
		t.Fatal(err)
	}
	if a.Workflow != "" || a.TimeoutMinutes != 0 || s.Build.Actions == a {
		t.Fatalf("mutated the input %+v", a)
	}
}
