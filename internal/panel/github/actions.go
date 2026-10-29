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
