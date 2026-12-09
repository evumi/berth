package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/github"
)

func actionsApp(t *testing.T, handler http.HandlerFunc) *github.App {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/7/access_tokens" {
			if r.Method != "POST" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				t.Error("missing app authentication")
			}
			var body struct {
				RepositoryIDs []int64           `json:"repository_ids"`
				Permissions   map[string]string `json:"permissions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if !reflect.DeepEqual(body.RepositoryIDs, []int64{11}) || !reflect.DeepEqual(body.Permissions, map[string]string{"actions": "write"}) {
				t.Errorf("wrong scope: %+v", body)
			}
			fmt.Fprint(w, `{"token":"private-installation-token"}`)
			return
		}
		if r.Header.Get("Authorization") != "token private-installation-token" || r.Header.Get("X-GitHub-Api-Version") == "" {
			t.Error("missing installation authentication/API version")
		}
		if r.URL.Path == "/repositories/11" {
			fmt.Fprint(w, `{"id":11,"full_name":"owner/repo","default_branch":"main","owner":{"id":8}}`)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return github.New(github.Config{AppID: 1, PrivateKey: key, WebhookSecret: "secret", APIURL: server.URL, Sleep: func(context.Context, time.Duration) error { return nil }})
}

func TestActionsOperations(t *testing.T) {
	calls := map[string]int{}
	app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
		calls[r.Method+" "+r.URL.EscapedPath()]++
		switch r.URL.EscapedPath() {
		case "/repos/owner/repo/actions/workflows/build%20test.yml/dispatches":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["return_run_details"] != true || body["ref"] != "main" || !reflect.DeepEqual(body["inputs"], map[string]any{"build_id": "build-1"}) {
				t.Errorf("dispatch body: %+v", body)
			}
			fmt.Fprint(w, `{"workflow_run_id":22,"html_url":"https://github.com/owner/repo/actions/runs/22"}`)
		case "/repos/owner/repo/actions/runs/22":
			fmt.Fprint(w, `{"id":22,"status":"completed","conclusion":"success","run_attempt":2,"event":"workflow_dispatch","path":".github/workflows/build.yml@main","head_sha":"abc","repository":{"id":11}}`)
		case "/repos/owner/repo/actions/runs/22/cancel":
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected URL: %s", r.URL)
			w.WriteHeader(404)
		}
	})
	ctx := context.Background()
	repo, err := app.GetRepository(ctx, 7, 11)
	if err != nil || repo.FullName != "owner/repo" || repo.Owner.ID != 8 || repo.DefaultBranch != "main" {
		t.Fatalf("repository: %+v %v", repo, err)
	}
	result, err := app.DispatchWorkflow(ctx, 7, 11, ".github/workflows/build test.yml", "main", map[string]string{"build_id": "build-1"})
	if err != nil || result.WorkflowRunID != 22 || result.HTMLURL == "" {
		t.Fatalf("dispatch: %+v %v", result, err)
	}
	run, err := app.GetWorkflowRun(ctx, 7, 11, 22)
	if err != nil || run.Status != "completed" || run.Conclusion != "success" || run.RunAttempt != 2 || run.Event != "workflow_dispatch" || run.Path != ".github/workflows/build.yml@main" || run.HeadSHA != "abc" || run.Repository.ID != 11 {
		t.Fatalf("run: %+v %v", run, err)
	}
	if err := app.CancelWorkflowRun(ctx, 7, 11, 22); err != nil {
		t.Fatal(err)
	}
	if calls["POST /repos/owner/repo/actions/runs/22/cancel"] != 1 {
		t.Fatal(calls)
	}
}

func TestDispatchDoesNotRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		ambiguous bool
	}{
		{"server error", 500, `{"message":"unavailable"}`, true},
		{"rejected", 422, `{"message":"invalid ref"}`, false},
		{"rate limit", 429, `{"message":"slow down"}`, false},
		{"legacy", 204, "", true},
		{"malformed", 200, `{`, true},
		{"missing URL", 200, `{"workflow_run_id":22}`, true},
		{"redirect", 307, "", true},
		{"connection lost", 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/duplicate")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			_, err := app.DispatchWorkflow(context.Background(), 7, 11, "build.yml", "main", nil)
			var ambiguous *github.DispatchAmbiguousError
			if err == nil || errors.As(err, &ambiguous) != tc.ambiguous || calls.Load() != 1 {
				t.Fatalf("err=%v calls=%d", err, calls.Load())
			}
			if tc.status >= 400 {
				var api *github.APIError
				if !errors.As(err, &api) || api.Status != tc.status {
					t.Fatalf("lost API error: %v", err)
				}
			}
			if strings.Contains(err.Error(), "private-installation-token") {
				t.Fatal("token leaked")
			}
		})
	}
}

func TestWorkflowRunIdentityAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"wrong repository", `{"id":22,"repository":{"id":99}}`, 200},
		{"wrong run", `{"id":23,"repository":{"id":11}}`, 200},
		{"not found", `{"message":"Not Found"}`, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); fmt.Fprint(w, tc.body) })
			_, err := app.GetWorkflowRun(context.Background(), 7, 11, 22)
			if err == nil {
				t.Fatal("accepted invalid run")
			}
			if tc.status == 404 && !github.IsNotFound(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestFindWorkflowRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		matches int
		want    error
	}{
		{"absent", 0, github.ErrWorkflowRunNotFound}, {"unique", 1, nil}, {"conflict", 2, github.ErrWorkflowRunConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/repos/owner/repo/actions/workflows/build.yml" {
					fmt.Fprint(w, `{"path":".github/workflows/build.yml"}`)
					return
				}
				if r.URL.Query().Get("event") != "workflow_dispatch" || r.URL.Query().Get("per_page") != "100" {
					t.Errorf("query %s", r.URL)
				}
				runs := []map[string]any{}
				add := func(id int, title, event, path string, repo int) {
					runs = append(runs, map[string]any{"id": id, "display_title": title, "event": event, "path": path, "repository": map[string]int{"id": repo}})
				}
				add(1, "berth build-1-extra", "workflow_dispatch", ".github/workflows/build.yml", 11)
				add(2, "berth build-1", "push", ".github/workflows/build.yml", 11)
				add(3, "berth build-1", "workflow_dispatch", ".github/workflows/other.yml", 11)
				add(4, "berth build-1", "workflow_dispatch", ".github/workflows/build.yml", 12)
				for i := 0; i < tc.matches; i++ {
					add(22+i, "berth build-1", "workflow_dispatch", ".github/workflows/build.yml@main", 11)
				}
				json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs})
			})
			run, err := app.FindWorkflowRun(context.Background(), 7, 11, ".github/workflows/build.yml", "build-1")
			if !errors.Is(err, tc.want) {
				t.Fatalf("run=%+v err=%v want=%v", run, err, tc.want)
			}
			if tc.want == nil && run.ID != 22 {
				t.Fatalf("run=%+v", run)
			}
		})
	}
}

func TestFindWorkflowRunPagination(t *testing.T) {
	pages := 0
	app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/runs") {
			fmt.Fprint(w, `{"path":".github/workflows/build.yml"}`)
			return
		}
		pages++
		if r.URL.Query().Get("page") == "1" {
			runs := make([]map[string]any, 100)
			for i := range runs {
				runs[i] = map[string]any{"id": i + 1}
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "workflow_runs": runs})
			return
		}
		fmt.Fprint(w, `{"total_count":101,"workflow_runs":[{"id":222,"display_title":"berth b","event":"workflow_dispatch","path":".github/workflows/build.yml","repository":{"id":11}}]}`)
	})
	run, err := app.FindWorkflowRun(context.Background(), 7, 11, "build.yml", "b")
	if err != nil || run.ID != 222 || pages != 2 {
		t.Fatalf("run=%+v err=%v pages=%d", run, err, pages)
	}
}

func TestActionsReadRetriesAndCancelErrors(t *testing.T) {
	calls := 0
	app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"message":"Run already completed"}`)
			return
		}
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"id":22,"repository":{"id":11}}`)
	})
	if _, err := app.GetWorkflowRun(context.Background(), 7, 11, 22); err != nil || calls != 2 {
		t.Fatalf("read retries: calls=%d err=%v", calls, err)
	}
	err := app.CancelWorkflowRun(context.Background(), 7, 11, 22)
	var api *github.APIError
	if !errors.As(err, &api) || api.Status != http.StatusConflict {
		t.Fatalf("cancel: %v", err)
	}
}

func TestFindWorkflowRunRefusesTruncatedSearch(t *testing.T) {
	app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/runs") {
			fmt.Fprint(w, `{"path":".github/workflows/build.yml"}`)
			return
		}
		fmt.Fprint(w, `{"total_count":1000,"workflow_runs":[]}`)
	})
	_, err := app.FindWorkflowRun(context.Background(), 7, 11, "build.yml", "b")
	if err == nil || errors.Is(err, github.ErrWorkflowRunNotFound) {
		t.Fatalf("unsafe absence result: %v", err)
	}
}

func TestDispatchCancelledBeforeSend(t *testing.T) {
	calls := 0
	app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) { calls++; t.Errorf("unexpected dispatch: %s", r.URL) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := app.DispatchWorkflow(ctx, 7, 11, "build.yml", "main", nil)
	var ambiguous *github.DispatchAmbiguousError
	if !errors.Is(err, context.Canceled) || errors.As(err, &ambiguous) || calls != 0 {
		t.Fatalf("cancel: %v calls=%d", err, calls)
	}
}

func TestWorkflowRunOriginFailClosed(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantFork bool
		wantPR   bool
	}{
		{
			name:     "same-repo push",
			body:     `{"event":"push","repository":{"id":11},"head_repository":{"id":11},"pull_requests":[]}`,
			wantFork: false, wantPR: false,
		},
		{
			name:     "same-repo pull_request",
			body:     `{"event":"pull_request","repository":{"id":11},"head_repository":{"id":11},"pull_requests":[{"head":{"repo":{"id":11}}}]}`,
			wantFork: false, wantPR: true,
		},
		{
			name:     "fork pull_request",
			body:     `{"event":"pull_request","repository":{"id":11},"head_repository":{"id":99},"pull_requests":[{"head":{"repo":{"id":99}}}]}`,
			wantFork: true, wantPR: true,
		},
		{
			name:     "deleted fork null head_repository fails closed",
			body:     `{"event":"pull_request","repository":{"id":11},"head_repository":null,"pull_requests":[]}`,
			wantFork: true, wantPR: true,
		},
		{
			name:     "pull_request_target fails closed even when head_repository matches base",
			body:     `{"event":"pull_request_target","repository":{"id":11},"head_repository":{"id":11},"pull_requests":[]}`,
			wantFork: true, wantPR: true,
		},
		{
			name:     "pull_request with empty pull_requests array fails closed",
			body:     `{"event":"pull_request","repository":{"id":11},"head_repository":{"id":11},"pull_requests":[]}`,
			wantFork: true, wantPR: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := actionsApp(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.body)
			})
			got, err := app.WorkflowRunOrigin(context.Background(), 7, 11, 55)
			if err != nil {
				t.Fatalf("WorkflowRunOrigin: %v", err)
			}
			if got.IsFork != tc.wantFork || got.IsPR != tc.wantPR {
				t.Fatalf("got %+v, want fork=%v pr=%v", got, tc.wantFork, tc.wantPR)
			}
		})
	}
}
