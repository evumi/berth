package core

import "testing"

func TestDeploymentVariables(t *testing.T) {
	d := &Deployment{ID: "dep_new", OrgID: "org_a", CommitSHA: "actual-commit"}
	s := &Service{ID: "svc_web", ProjectID: "project_a", Slug: "web", Public: true, Source: Source{Type: SourceGit}}
	e := &Environment{ID: "env_a", Name: "pr-42", Kind: EnvPreview, PRNumber: 42}
	domains := []Domain{
		{ServiceID: "other", EnvironmentID: e.ID, Hostname: "other.example.com"},
		{ServiceID: s.ID, EnvironmentID: "production", Hostname: "production.example.com"},
		{ServiceID: s.ID, EnvironmentID: e.ID, Hostname: "preview.example.com", Generated: true},
		{ServiceID: s.ID, EnvironmentID: e.ID, Hostname: "custom.example.com"},
		{ServiceID: s.ID, EnvironmentID: e.ID, Hostname: "second.example.com"},
	}
	got := DeploymentVariables(d, s, e, domains)
	for key, want := range map[string]string{
		"BERTH": "1", "BERTH_ENV": "preview", "BERTH_ENVIRONMENT": "pr-42",
		"BERTH_DEPLOYMENT_ID": d.ID, "BERTH_PROJECT_ID": s.ProjectID, "BERTH_ORG_ID": d.OrgID,
		"BERTH_SERVICE_ID": s.ID, "BERTH_SERVICE": "web", "BERTH_ENVIRONMENT_ID": e.ID,
		"BERTH_GIT_COMMIT_SHA": d.CommitSHA, "BERTH_PR_NUMBER": "42", "PR_NUMBER": "42",
		"BERTH_PUBLIC_URL": "https://custom.example.com", "BERTH_PREVIEW_URL": "https://preview.example.com", "PREVIEW_URL": "https://preview.example.com",
	} {
		if got[key] != want || !DeploymentVariable(key) {
			t.Errorf("%s = %q, want %q", key, got[key], want)
		}
	}
	for _, key := range []string{"NODE_ENV", "CI", "VERCEL_ENV", "BERTH_CONFIG_TOKEN", "BERTH_KV_URL", "BERTH_SIGNING_SECRET", "BERTH_S3_SECRET_ACCESS_KEY"} {
		if _, ok := got[key]; ok || DeploymentVariable(key) {
			t.Errorf("unexpected public metadata: %s", key)
		}
	}
	s.Public = false
	for key := range DeploymentVariables(d, s, e, domains) {
		if key == "BERTH_PUBLIC_URL" || key == "BERTH_PREVIEW_URL" || key == "PREVIEW_URL" {
			t.Errorf("private service exposes %s", key)
		}
	}
	e.Kind, e.Name = EnvProduction, "production"
	for _, source := range []Source{{Type: SourceImage}, {Type: SourceDatabase}, {Type: SourceWorker}} {
		s.Source = source
		got = DeploymentVariables(d, s, e, domains)
		if got["BERTH_ENV"] != "production" {
			t.Fatal(got)
		}
		for _, key := range []string{"BERTH_GIT_COMMIT_SHA", "BERTH_PR_NUMBER", "PR_NUMBER", "PREVIEW_URL", "BERTH_PREVIEW_URL"} {
			if _, ok := got[key]; ok {
				t.Errorf("%s: unexpected %s", source.Type, key)
			}
		}
	}
	s.Source = Source{Type: SourceWorker, RepoURL: "https://github.com/acme/app"}
	if got := DeploymentVariables(d, s, e, nil)["BERTH_GIT_COMMIT_SHA"]; got != d.CommitSHA {
		t.Fatal(got)
	}
}
