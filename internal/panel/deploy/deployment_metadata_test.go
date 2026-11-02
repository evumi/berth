package deploy

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type metadataCollisionSecrets struct{ fakeSecrets }

func (metadataCollisionSecrets) Resolve(context.Context, store.OrgStore, string, string) (map[string]string, []string, error) {
	return map[string]string{"BERTH_PROJECT_PRODUCTION_URL": "spoof", "BERTH": "spoof", "BERTH_ENV": "spoof", "BERTH_DEPLOYMENT_ID": "spoof", "BERTH_PREVIEW_URL": "spoof", "BERTH_PR_NUMBER": "spoof", "CUSTOM": "private"}, []string{"spoof", "private"}, nil
}

func (metadataCollisionSecrets) ResolveBuild(ctx context.Context, os store.OrgStore, env, svc string) (map[string]string, []string, error) {
	return metadataCollisionSecrets{}.Resolve(ctx, os, env, svc)
}

func TestPlatformMetadataOverridesUserVariables(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = metadataCollisionSecrets{}
	e.start()
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	b := e.agents.cmds("build")[0].msg.GetBuild()
	for key := range b.BuildSecrets {
		if core.DeploymentVariable(key) {
			t.Fatalf("reserved key retained as secret: %s", key)
		}
	}
	if b.BuildSecrets["CUSTOM"] != "private" || b.BuildEnv["CUSTOM"] != "" || !contains(b.Redact, "spoof") {
		t.Fatal("secret isolation changed")
	}
	env := e.agents.cmds("run")[0].msg.GetRun().Env
	for _, vars := range []map[string]string{b.BuildEnv, env} {
		if vars["BERTH"] != "1" || vars["BERTH_ENV"] != "production" || vars["BERTH_DEPLOYMENT_ID"] != d.ID || vars["BERTH_PROJECT_PRODUCTION_URL"] != "https://app.example.org" {
			t.Fatal("platform metadata overridden")
		}
		for _, key := range []string{"BERTH_PREVIEW_URL", "BERTH_PR_NUMBER"} {
			if _, ok := vars[key]; ok {
				t.Errorf("inapplicable platform key retained: %s", key)
			}
		}
	}
}

func TestPreviewProductionURLBuildRunAndJob(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
	})
	preview := &core.Environment{ID: "env_preview", ProjectID: e.proj, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ID: "preview_domain", ServiceID: "svc_app", EnvironmentID: preview.ID, Hostname: "pr.example.org", Generated: true}); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = preview.ID; d.CommitSHA = "approved-commit" })
	e.wait(d.ID, core.DeployLive)
	job, err := e.o.JobContainer(ctx, e.org, "svc_app", preview.ID, []string{"true"})
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []map[string]string{e.agents.cmds("build")[0].msg.GetBuild().BuildEnv, e.agents.cmds("run")[0].msg.GetRun().Env, job.Container.Env} {
		if env["BERTH_ENV"] != "preview" || env["BERTH_PROJECT_PRODUCTION_URL"] != "https://app.example.org" || env["BERTH_PUBLIC_URL"] != "https://pr.example.org" {
			t.Fatalf("incorrect preview metadata: %v", env)
		}
	}
}
