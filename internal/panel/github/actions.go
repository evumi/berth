package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// ActionsRepository is repository metadata resolved under an installation's access.
type ActionsRepository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Owner         struct {
		ID int64 `json:"id"`
	} `json:"owner"`
}

// WorkflowDispatchResult identifies the run created by a dispatch.
type WorkflowDispatchResult struct {
	WorkflowRunID int64  `json:"workflow_run_id"`
	HTMLURL       string `json:"html_url"`
}

// WorkflowRun contains the identity and execution state used to reconcile a build.
type WorkflowRun struct {
	ID           int64  `json:"id"`
	HTMLURL      string `json:"html_url"`
	DisplayTitle string `json:"display_title"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	RunAttempt   int    `json:"run_attempt"`
	Event        string `json:"event"`
	Path         string `json:"path"`
	HeadSHA      string `json:"head_sha"`
	Repository   struct {
		ID int64 `json:"id"`
	} `json:"repository"`
}

// DispatchAmbiguousError means GitHub may have accepted the dispatch. The caller must
// reconcile it before dispatching again; repeating the request can create another run.
// Unwrap preserves APIError and context cancellation for errors.As/errors.Is.
type DispatchAmbiguousError struct{ Err error }

func (e *DispatchAmbiguousError) Error() string {
	return "github: workflow dispatch outcome is unknown; do not redispatch without reconciliation: " + e.Err.Error()
}
func (e *DispatchAmbiguousError) Unwrap() error { return e.Err }

func (a *App) actionsToken(ctx context.Context, installationID, repoID int64) (string, error) {
	if installationID <= 0 || repoID <= 0 {
		return "", errors.New("github: installation and repository IDs must be positive")
	}
	return a.InstallationToken(ctx, installationID, []int64{repoID}, map[string]string{"actions": "write"})
}

// GetRepository resolves a numeric repository ID with a repository-scoped installation
// token. Callers must establish that the installation belongs to their organization.
func (a *App) GetRepository(ctx context.Context, installationID, repoID int64) (*ActionsRepository, error) {
	tok, err := a.actionsToken(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	var repo ActionsRepository
	if err := a.do(ctx, http.MethodGet, "/repositories/"+strconv.FormatInt(repoID, 10), "token "+tok, nil, &repo); err != nil {
		return nil, err
	}
	if repo.ID != repoID || !ValidRepoName(repo.FullName) || repo.Owner.ID <= 0 || repo.DefaultBranch == "" {
		return nil, errors.New("github: invalid repository metadata")
	}
	return &repo, nil
}

func (a *App) actionsRoute(ctx context.Context, installationID, repoID int64) (string, string, error) {
	repo, err := a.GetRepository(ctx, installationID, repoID)
	if err != nil {
		return "", "", err
	}
	tok, err := a.actionsToken(ctx, installationID, repoID)
	return "/repos/" + repo.FullName + "/actions", tok, err
}

// DispatchWorkflow requests run details, requiring a GitHub version supporting
// return_run_details. A legacy 204 is ambiguous, not permission to dispatch again.
// workflow is a workflow ID or file name/path and is escaped as one URL segment.
func (a *App) DispatchWorkflow(ctx context.Context, installationID, repoID int64, workflow, ref string, inputs map[string]string) (*WorkflowDispatchResult, error) {
	if workflow == "" || workflow == "." || workflow == ".." || ref == "" {
		return nil, errors.New("github: workflow and ref are required")
	}
	route, tok, err := a.actionsRoute(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body := struct {
		Ref              string            `json:"ref"`
		Inputs           map[string]string `json:"inputs,omitempty"`
		ReturnRunDetails bool              `json:"return_run_details"`
	}{ref, inputs, true}
	// Reuse do's headers, decoding and APIError without its POST retry policy.
	// Copy only configuration: App itself contains mutexes and atomic credentials.
	cfg := a.cfg
	cfg.MaxAttempts = 1
	client := *cfg.HTTPClient
	// A 307/308 redirect would replay the POST even with MaxAttempts = 1.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.HTTPClient = &client
	once := &App{cfg: cfg}
	var result WorkflowDispatchResult
	err = once.do(ctx, http.MethodPost, route+"/workflows/"+url.PathEscape(path.Base(workflow))+"/dispatches", "token "+tok, body, &result)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
			return nil, err
		}
		return nil, &DispatchAmbiguousError{Err: err}
	}
	if result.WorkflowRunID <= 0 || result.HTMLURL == "" {
		return nil, &DispatchAmbiguousError{Err: errors.New("GitHub returned no workflow run details")}
	}
	return &result, nil
}

func (a *App) GetWorkflowRun(ctx context.Context, installationID, repoID, runID int64) (*WorkflowRun, error) {
	if runID <= 0 {
		return nil, errors.New("github: workflow run ID must be positive")
	}
	route, tok, err := a.actionsRoute(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	var run WorkflowRun
	if err := a.do(ctx, http.MethodGet, fmt.Sprintf("%s/runs/%d", route, runID), "token "+tok, nil, &run); err != nil {
		return nil, err
	}
	if run.ID != runID || run.Repository.ID != repoID {
		return nil, errors.New("github: workflow run identity does not match requested repository and run")
	}
	return &run, nil
}

// CancelWorkflowRun requests cancellation; completion is observed with GetWorkflowRun.
func (a *App) CancelWorkflowRun(ctx context.Context, installationID, repoID, runID int64) error {
	if runID <= 0 {
		return errors.New("github: workflow run ID must be positive")
	}
	route, tok, err := a.actionsRoute(ctx, installationID, repoID)
	if err != nil {
		return err
	}
	return a.do(ctx, http.MethodPost, fmt.Sprintf("%s/runs/%d/cancel", route, runID), "token "+tok, nil, nil)
}

var (
	ErrWorkflowRunNotFound = errors.New("github: matching workflow run not found")
	ErrWorkflowRunConflict = errors.New("github: multiple matching workflow runs")
)

// FindWorkflowRun reconciles a dispatch whose response was lost using the workflow's
// run-name contract: "berth "+buildID. Not found is not evidence that redispatch is safe:
// GitHub may not have made the run visible yet. All pages must succeed before absence
// or uniqueness is reported. GitHub caps filtered run listings at 1,000 results; hitting
// that cap is an error rather than a potentially false not-found/unique result.
func (a *App) FindWorkflowRun(ctx context.Context, installationID, repoID int64, workflow, buildID string) (*WorkflowRun, error) {
	if workflow == "" || workflow == "." || workflow == ".." || buildID == "" {
		return nil, errors.New("github: workflow and build ID are required")
	}
	route, tok, err := a.actionsRoute(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	workflowRoute := route + "/workflows/" + url.PathEscape(path.Base(workflow))
	var definition struct {
		Path string `json:"path"`
	}
	if err := a.do(ctx, http.MethodGet, workflowRoute, "token "+tok, nil, &definition); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(definition.Path, ".github/workflows/") {
		return nil, errors.New("github: invalid workflow path")
	}
	var match *WorkflowRun
	seen := map[int64]bool{}
	for page := 1; page <= 10; page++ {
		var result struct {
			TotalCount   int           `json:"total_count"`
			WorkflowRuns []WorkflowRun `json:"workflow_runs"`
		}
		path := fmt.Sprintf("%s/runs?event=workflow_dispatch&per_page=100&page=%d", workflowRoute, page)
		if err := a.do(ctx, http.MethodGet, path, "token "+tok, nil, &result); err != nil {
			return nil, err
		}
		for _, run := range result.WorkflowRuns {
			runPath, _, _ := strings.Cut(run.Path, "@")
			if run.ID <= 0 || run.DisplayTitle != "berth "+buildID || run.Event != "workflow_dispatch" || run.Repository.ID != repoID || runPath != definition.Path || seen[run.ID] {
				continue
			}
			seen[run.ID] = true
			if match != nil {
				return nil, ErrWorkflowRunConflict
			}
			copy := run
			match = &copy
		}
		if result.TotalCount >= 1000 {
			return nil, errors.New("github: workflow run search exceeds GitHub's 1000-result limit")
		}
		if len(result.WorkflowRuns) < 100 {
			if match == nil {
				return nil, ErrWorkflowRunNotFound
			}
			return match, nil
		}
	}
	return nil, errors.New("github: workflow run search pagination limit reached")
}

// JITRunnerConfig holds the single-use encoded JIT configuration returned by GitHub.
// EncodedJITConfig is a secret credential and must never be logged.
type JITRunnerConfig struct {
	Runner struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"runner"`
	EncodedJITConfig string `json:"encoded_jit_config"`
}

// WorkflowJobDetails is the live status of a single GitHub Actions job for reconciliation.
type WorkflowJobDetails struct {
	ID         int64    `json:"id"`
	RunID      int64    `json:"run_id"`
	Status     string   `json:"status"`
	Conclusion string   `json:"conclusion"`
	Labels     []string `json:"labels"`
	HeadSHA    string   `json:"head_sha"`
	RunnerName string   `json:"runner_name"` // empty until a runner has the job
}

// GenerateRepoJITConfig mints a single-use, job-scoped ephemeral runner JIT configuration for a repository.
// Requires the GitHub App installation to hold repository administration:write permission.
func (a *App) GenerateRepoJITConfig(ctx context.Context, installationID, repoID int64, name string, labels []string) (*JITRunnerConfig, error) {
	if installationID <= 0 || repoID <= 0 || strings.TrimSpace(name) == "" {
		return nil, errors.New("github: installation_id, repo_id and runner name are required")
	}
	repo, err := a.GetRepository(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	tok, err := a.InstallationToken(ctx, installationID, []int64{repoID}, map[string]string{"administration": "write"})
	if err != nil {
		return nil, err
	}
	if len(labels) == 0 {
		labels = []string{"self-hosted", "berth"}
	}
	body := map[string]any{
		"name":            name,
		"runner_group_id": 1,
		"labels":          labels,
		"work_folder":     "_work",
	}
	var out JITRunnerConfig
	if err := a.do(ctx, http.MethodPost, "/repos/"+repo.FullName+"/actions/runners/generate-jitconfig", "token "+tok, body, &out); err != nil {
		return nil, err
	}
	if out.EncodedJITConfig == "" {
		return nil, errors.New("github: empty encoded_jit_config response")
	}
	return &out, nil
}

// GenerateOrgJITConfig mints a single-use ephemeral runner JIT configuration at the GitHub organization level.
// Requires organization_self_hosted_runners:write permission.
func (a *App) GenerateOrgJITConfig(ctx context.Context, installationID int64, orgLogin, name string, runnerGroupID int64, labels []string) (*JITRunnerConfig, error) {
	if installationID <= 0 || strings.TrimSpace(orgLogin) == "" || strings.TrimSpace(name) == "" {
		return nil, errors.New("github: installation_id, org login and runner name are required")
	}
	tok, err := a.InstallationToken(ctx, installationID, nil, map[string]string{"organization_self_hosted_runners": "write"})
	if err != nil {
		return nil, err
	}
	if runnerGroupID <= 0 {
		runnerGroupID = 1
	}
	if len(labels) == 0 {
		labels = []string{"self-hosted", "berth"}
	}
	body := map[string]any{
		"name":            name,
		"runner_group_id": runnerGroupID,
		"labels":          labels,
		"work_folder":     "_work",
	}
	var out JITRunnerConfig
	if err := a.do(ctx, http.MethodPost, "/orgs/"+url.PathEscape(orgLogin)+"/actions/runners/generate-jitconfig", "token "+tok, body, &out); err != nil {
		return nil, err
	}
	if out.EncodedJITConfig == "" {
		return nil, errors.New("github: empty encoded_jit_config response")
	}
	return &out, nil
}

// GetWorkflowJob fetches one GitHub Actions workflow job for reconciliation.
func (a *App) GetWorkflowJob(ctx context.Context, installationID, repoID, jobID int64) (*WorkflowJobDetails, error) {
	if jobID <= 0 {
		return nil, errors.New("github: workflow job ID must be positive")
	}
	route, tok, err := a.actionsRoute(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	var out WorkflowJobDetails
	if err := a.do(ctx, http.MethodGet, fmt.Sprintf("%s/jobs/%d", route, jobID), "token "+tok, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WorkflowRunOrigin summarizes the event and fork status of a GitHub Actions workflow run.
type WorkflowRunOrigin struct {
	Event  string
	IsFork bool
	IsPR   bool
}

// WorkflowRunOrigin fetches a GitHub Actions workflow run and classifies whether it is a PR
// and/or originated from a fork. Always fails closed (IsFork=true, IsPR=true) on ambiguous or
// missing repository metadata (Hard Rule 7).
func (a *App) WorkflowRunOrigin(ctx context.Context, installationID, repoID, runID int64) (WorkflowRunOrigin, error) {
	closed := WorkflowRunOrigin{IsFork: true, IsPR: true}
	if runID <= 0 {
		return closed, errors.New("github: run_id must be positive")
	}
	route, tok, err := a.actionsRoute(ctx, installationID, repoID)
	if err != nil {
		return closed, err
	}
	var raw struct {
		Event          string `json:"event"`
		HeadRepository *struct {
			ID int64 `json:"id"`
		} `json:"head_repository"`
		Repository *struct {
			ID int64 `json:"id"`
		} `json:"repository"`
		PullRequests []struct {
			Head struct {
				Repo *struct {
					ID int64 `json:"id"`
				} `json:"repo"`
			} `json:"head"`
		} `json:"pull_requests"`
	}
	if err := a.do(ctx, http.MethodGet, fmt.Sprintf("%s/runs/%d", route, runID), "token "+tok, nil, &raw); err != nil {
		return closed, err
	}
	origin := WorkflowRunOrigin{
		Event: raw.Event,
		IsPR:  raw.Event == "pull_request" || raw.Event == "pull_request_target" || len(raw.PullRequests) > 0,
	}
	// Fail closed when repository metadata is missing (e.g. deleted or inaccessible fork).
	if raw.Repository == nil || raw.Repository.ID == 0 || raw.HeadRepository == nil || raw.HeadRepository.ID == 0 {
		origin.IsFork = true
		return origin, nil
	}
	// pull_request_target runs in base-repo context (head_repository == repository) even for forks;
	// treat it as untrusted fork code by default.
	if raw.Event == "pull_request_target" {
		origin.IsFork = true
		origin.IsPR = true
		return origin, nil
	}
	if raw.HeadRepository.ID != raw.Repository.ID {
		origin.IsFork = true
		return origin, nil
	}
	if raw.Event == "pull_request" {
		// GitHub leaves pull_requests empty for some cross-repo/fork PR runs; fail closed.
		if len(raw.PullRequests) == 0 {
			origin.IsFork = true
			return origin, nil
		}
		for _, pr := range raw.PullRequests {
			if pr.Head.Repo == nil || pr.Head.Repo.ID == 0 || pr.Head.Repo.ID != raw.Repository.ID {
				origin.IsFork = true
				return origin, nil
			}
		}
	}
	return origin, nil
}

// IsWorkflowRunFromFork checks whether a workflow run originated from a forked repository.
// Used as a fail-closed Hard Rule 7 check before running workflows on self-hosted runners.
func (a *App) IsWorkflowRunFromFork(ctx context.Context, installationID, repoID, runID int64) (bool, error) {
	origin, err := a.WorkflowRunOrigin(ctx, installationID, repoID, runID)
	if err != nil {
		return true, err
	}
	return origin.IsFork, nil
}
