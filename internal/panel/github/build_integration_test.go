package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/github"
)

func TestBuildIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, events, content string
		status                int
		actions               bool
		subscription          *bool
	}{
		{"ready", `{"events":["workflow_run"]}`, "jobs:\n  build:\n    uses: owner/trusted/.github/workflows/build.yml@deadbeef\n", 200, true, new(true)},
		{"missing subscription", `{"events":["push"]}`, "jobs: {}", 200, false, new(false)},
		{"unknown subscription", `{}`, "jobs: {}", 200, true, nil},
		{"missing workflow", `{}`, "", 404, false, nil},
		{"invalid YAML", `{}`, "jobs: [", 200, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := memstore.New()
			org := &core.Org{ID: "org", Slug: "org"}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(st.System().CreateOrg(ctx, org, "user", &core.OrgKey{}))
			os := st.Org(org.ID)
			p := &core.Project{Slug: "p"}
			_, err := os.CreateProject(ctx, p)
			must(err)
			svc := &core.Service{ProjectID: p.ID, Slug: "web", Source: core.Source{GitHubRepoID: 11}, Build: core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{Workflow: ".github/workflows/build.yml"}}}
			must(os.CreateService(ctx, svc))
			must(os.AddInstallation(ctx, &core.GitHubInstallation{InstallationID: 7, AccountLogin: "owner"}))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app/installations/7/access_tokens":
					var body struct {
						Permissions   map[string]string `json:"permissions"`
						RepositoryIDs []int64           `json:"repository_ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Permissions["contents"] == "read" && (len(body.RepositoryIDs) != 1 || body.RepositoryIDs[0] != 11) {
						t.Errorf("unscoped contents: %+v", body)
					}
					if body.Permissions["actions"] != "" {
						t.Error("readiness requires write token")
					}
					fmt.Fprint(w, `{"token":"read-token"}`)
				case "/installation/repositories":
					fmt.Fprint(w, `{"repositories":[{"id":11,"full_name":"owner/repo","default_branch":"stale"}]}`)
				case "/app/installations/7":
					permission := "read"
					if tc.actions {
						permission = "write"
					}
					fmt.Fprintf(w, `{"id":7,"app_id":1,"permissions":{"actions":%q,"deployments":"write"},"account":{"login":"owner","type":"Organization"}}`, permission)
				case "/app":
					fmt.Fprint(w, tc.events)
				case "/repositories/11":
					fmt.Fprint(w, `{"id":11,"default_branch":"release/main"}`)
				case "/repos/owner/repo/contents/.github/workflows/build.yml":
					if r.URL.Query().Get("ref") != "release/main" || r.Header.Get("Authorization") != "token read-token" {
						t.Errorf("contents request %v", r)
					}
					w.WriteHeader(tc.status)
					json.NewEncoder(w).Encode(map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(tc.content))})
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			must(err)
			app := github.New(github.Config{AppID: 1, PrivateKey: key, WebhookSecret: "s", APIURL: server.URL, Sleep: func(context.Context, time.Duration) error { return nil }})
			got, err := app.BuildIntegration(ctx, os, svc)
			must(err)
			if got.ActionsWrite != tc.actions || !got.DeploymentsWrite || got.WorkflowExists != (tc.status == 200) || got.DefaultBranch != "release/main" || got.InstallationURL != "https://github.com/organizations/owner/settings/installations/7" {
				t.Fatalf("integration %+v", got)
			}
			if (got.WorkflowRun == nil) != (tc.subscription == nil) || (got.WorkflowRun != nil && *got.WorkflowRun != *tc.subscription) {
				t.Fatalf("subscription %+v", got)
			}
			if tc.name == "ready" && (len(got.ReusableWorkflows) != 1 || got.ReusableWorkflows[0] != "owner/trusted/.github/workflows/build.yml@deadbeef" || got.WorkflowContent != tc.content) {
				t.Fatal(got)
			}
			if tc.name == "invalid YAML" && got.WorkflowParseError == "" {
				t.Fatal(got)
			}
			// A foreign service cannot select this organization's installation, even when supplied directly.
			_, err = app.BuildIntegration(ctx, st.Org("other"), svc)
			if !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("cross tenant: %v", err)
			}
		})
	}
}

//go:fix inline
func boolPtr(v bool) *bool { return new(v) }
