package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestDeploymentFeedbackMappingAndRecovery(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint("lost=", lost), func(t *testing.T) {
			ctx := context.Background()
			st := memstore.New()
			org := &core.Org{ID: "org", Slug: "org"}
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(st.System().CreateOrg(ctx, org, "user", &core.OrgKey{}))
			os := st.Org(org.ID)
			project := &core.Project{Slug: "p"}
			env, err := os.CreateProject(ctx, project)
			check(err)
			svc := &core.Service{ProjectID: project.ID, Slug: "web"}
			check(os.CreateService(ctx, svc))
			dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, CommitSHA: "abc"}
			check(os.CreateDeployment(ctx, dep))
			check(os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "live.example.com"}))
			creates, lists := 0, 0
			var statuses []map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app/installations/7/access_tokens":
					fmt.Fprint(w, `{"token":"deployment-token"}`)
				case "/repos/owner/repo/deployments":
					if r.Method == "GET" {
						lists++
						json.NewEncoder(w).Encode([]any{map[string]any{"id": 22, "payload": map[string]string{"berth_deployment_id": dep.ID}}})
						return
					}
					creates++
					var body map[string]any
					check(json.NewDecoder(r.Body).Decode(&body))
					if body["auto_merge"] != false || body["ref"] != "abc" || body["environment"] != "p/"+env.Name {
						t.Error(body)
					}
					if lost {
						w.WriteHeader(502)
						return
					}
					fmt.Fprint(w, `{"id":22}`)
				case "/repos/owner/repo/deployments/22/statuses":
					var body map[string]any
					check(json.NewDecoder(r.Body).Decode(&body))
					if body["log_url"] != "https://panel.example.com/o/"+org.ID+"/services/"+svc.ID+"/deployments/"+dep.ID {
						t.Error(body)
					}
					statuses = append(statuses, body)
					w.WriteHeader(201)
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			check(err)
			app := New(Config{AppID: 1, PrivateKey: key, WebhookSecret: "s", APIURL: server.URL, PanelURL: "https://panel.example.com", Sleep: func(context.Context, time.Duration) error { return nil }})
			f := NewFeedback(app, st, nil)
			dep.Status = core.DeployDispatching
			err = f.reportGitHubDeployment(ctx, os, dep, env, 7, 11, "owner/repo")
			if lost {
				if err == nil {
					t.Fatal("missing error")
				}
				f = NewFeedback(app, st, nil)
				err = f.reportGitHubDeployment(ctx, os, dep, env, 7, 11, "owner/repo")
			}
			check(err)
			dep.Status = core.DeployLive
			check(f.reportGitHubDeployment(ctx, os, dep, env, 7, 11, "owner/repo"))
			dep.Status = core.DeployFailed
			check(f.reportGitHubDeployment(ctx, os, dep, env, 7, 11, "owner/repo"))
			if creates != 1 || len(statuses) != 3 || statuses[0]["state"] != "queued" || statuses[0]["environment_url"] != "" || statuses[1]["environment_url"] != "https://live.example.com" || statuses[2]["environment_url"] != "" {
				t.Fatalf("creates=%d statuses=%v", creates, statuses)
			}
			if lost && lists != 1 {
				t.Fatal(lists)
			}
			mapping, err := os.GitHubDeployment(ctx, dep.ID)
			check(err)
			if mapping.GitHubID != 22 {
				t.Fatal(mapping)
			}
			// Recovery of an already-persisted notification uses a new Feedback instance.
			check(os.EnqueueGitHubTask(ctx, &store.GitHubTask{Key: "dep", Kind: "deployment", TargetID: dep.ID}))
			f = NewFeedback(app, st, nil)
			f.drain(ctx)
			f.Wait()
			rows, err := st.System().DueGitHubTasks(ctx, time.Now(), 100)
			check(err)
			if len(rows) != 0 {
				t.Fatal(rows)
			}
		})
	}
}
