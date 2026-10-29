package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestPreviewBuildDetailsAndInactive(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	org := &core.Org{ID: "org", Slug: "org"}
	check(st.System().CreateOrg(ctx, org, "user", &core.OrgKey{}))
	os := st.Org(org.ID)
	project := &core.Project{ID: "p", Slug: "p"}
	_, err := os.CreateProject(ctx, project)
	check(err)
	env := &core.Environment{ID: "preview", ProjectID: project.ID, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1}
	check(os.CreateEnvironment(ctx, env))
	svc := &core.Service{ID: "web", ProjectID: project.ID, Slug: "web", Name: "Web", Source: core.Source{Type: core.SourceGit}, Build: core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{Workflow: ".github/workflows/build.yml"}}}
	check(os.CreateService(ctx, svc))
	dep := &core.Deployment{ID: "dep", Status: core.DeployQueued, ServiceID: svc.ID, EnvironmentID: env.ID, BuildExecutor: core.BuildExecutorActions}
	check(os.CreateDeployment(ctx, dep))
	check(os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployQueued, core.DeployBuilding, "", time.Now()))
	rb := &core.RemoteBuild{DeploymentID: dep.ID, RepoID: 11, Repo: "owner/repo", WorkflowPath: ".github/workflows/build.yml", SourceSHA: "abc", ImageRepo: "example/image", Status: core.RemoteQueued, DeadlineAt: time.Now().Add(time.Hour), RunID: 22, RunURL: "https://evil.test/)[bad](javascript:alert(1))"}
	check(os.CreateRemoteBuild(ctx, rb))
	app := New(Config{PanelURL: "https://panel.test"})
	f := NewFeedback(app, st, nil)
	body, err := f.commentBody(ctx, os, env)
	check(err)
	for _, want := range []string{"| Service | Build | Status | Preview | Deployment |", "[Actions](https://github.com/owner/repo/actions/runs/22)", "Building on GitHub Actions", "[Deployment](https://panel.test/o/" + org.ID + "/services/" + svc.ID + "/deployments/" + dep.ID + ")"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %s", want, body)
		}
	}
	if strings.Contains(body, "evil.test") {
		t.Fatal(body)
	}
	check(os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployBuilding, core.DeploySuperseded, "", time.Now()))
	body, err = f.commentBody(ctx, os, env)
	check(err)
	if !strings.Contains(body, "Superseded") || strings.Contains(body, "Ready") {
		t.Fatal(body)
	}
	// A local build still names Berth and has its own detail link.
	local := &core.Service{ID: "local", ProjectID: project.ID, Slug: "local", Name: "Local"}
	check(os.CreateService(ctx, local))
	ld := &core.Deployment{ID: "localdep", Status: core.DeployQueued, ServiceID: local.ID, EnvironmentID: env.ID}
	check(os.CreateDeployment(ctx, ld))
	body, err = f.commentBody(ctx, os, env)
	check(err)
	if !strings.Contains(body, "| Local | Berth | Waiting to deploy |") {
		t.Fatal(body)
	}
	check(os.PutGitHubDeployment(ctx, &store.GitHubDeployment{DeploymentID: dep.ID, InstallationID: 7, RepoID: 11, Repo: "owner/repo", GitHubID: 44}))
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			fmt.Fprint(w, `{"token":"t"}`)
			return
		}
		if r.URL.Path != "/repos/owner/repo/deployments/44/statuses" {
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["state"] != "inactive" || body["environment_url"] != "" {
			t.Error(body)
		}
		calls++
		w.WriteHeader(201)
	}))
	defer server.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	check(err)
	f = NewFeedback(New(Config{AppID: 1, PrivateKey: key, WebhookSecret: "s", APIURL: server.URL}), st, nil)
	env.Status = core.EnvDeleted
	check(f.deactivatePreview(ctx, os, env))
	if calls != 1 {
		t.Fatal(calls)
	}
}
func TestSafeRunURL(t *testing.T) {
	f := NewFeedback(New(Config{}), nil, nil)
	for _, b := range []*core.RemoteBuild{{Repo: "owner/repo", RunID: 0}, {Repo: "owner/repo)[x]", RunID: 1}, {Repo: "../x", RunID: 1}} {
		if u := f.safeRunURL(b); u != "" {
			t.Fatal(u)
		}
	}
}

func TestClosedCommentSurvivesMissingDeploymentsPermission(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	org := &core.Org{ID: "org", Slug: "org"}
	check(st.System().CreateOrg(ctx, org, "user", &core.OrgKey{}))
	os := st.Org(org.ID)
	p := &core.Project{ID: "p", Slug: "p"}
	_, err := os.CreateProject(ctx, p)
	check(err)
	env := &core.Environment{ID: "preview", ProjectID: p.ID, Kind: core.EnvPreview, Status: core.EnvDeleted, PRNumber: 1}
	check(os.CreateEnvironment(ctx, env))
	svc := &core.Service{ID: "svc", ProjectID: p.ID}
	check(os.CreateService(ctx, svc))
	dep := &core.Deployment{ID: "dep", ServiceID: svc.ID, EnvironmentID: env.ID}
	check(os.CreateDeployment(ctx, dep))
	check(os.SetPreviewLink(ctx, &store.PreviewLink{EnvironmentID: env.ID, InstallationID: 7, RepoID: 11, RepoFullName: "owner/repo", CommentID: 123}))
	check(os.PutGitHubDeployment(ctx, &store.GitHubDeployment{DeploymentID: dep.ID, InstallationID: 7, RepoID: 11, Repo: "owner/repo", GitHubID: 44}))
	commentSent := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			var body struct {
				Permissions map[string]string `json:"permissions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Permissions["deployments"] != "" {
				if !commentSent {
					t.Error("deployment attempted before comment")
				}
				w.WriteHeader(403)
				return
			}
			fmt.Fprint(w, `{"token":"comment-token"}`)
			return
		}
		if r.URL.Path == "/repos/owner/repo/issues/comments/123" {
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if !strings.Contains(body["body"], "preview removed") {
				t.Error(body)
			}
			commentSent = true
			fmt.Fprint(w, `{"id":123}`)
			return
		}
		t.Errorf("unexpected %s", r.URL)
		w.WriteHeader(404)
	}))
	defer server.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	check(err)
	f := NewFeedback(New(Config{AppID: 1, PrivateKey: key, WebhookSecret: "s", APIURL: server.URL}), st, nil)
	err = f.reportPreview(ctx, org.ID, env.ID)
	if err == nil || !commentSent {
		t.Fatalf("commentSent=%v err=%v", commentSent, err)
	}
}
