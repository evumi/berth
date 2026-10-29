package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"gopkg.in/yaml.v3"
)

// BuildIntegration describes observed GitHub configuration, not an authorization decision.
// WorkflowRun is nil when the app's subscriptions could not be read.
type BuildIntegration struct {
	ActionsWrite     bool   `json:"actions_write"`
	DeploymentsWrite bool   `json:"deployments_write"`
	WorkflowExists   bool   `json:"workflow_exists"`
	DefaultBranch    string `json:"default_branch"`
	InstallationURL  string `json:"installation_url"`
	WorkflowRun      *bool  `json:"workflow_run"`
	InstallationID   int64  `json:"installation_id"`
	Repo             string `json:"repo"`
	Workflow         string `json:"workflow"`
	// ReusableWorkflows contains literal jobs.<job>.uses values. These have not been
	// compared with a trusted allowlist; the consumer must make that decision.
	ReusableWorkflows  []string `json:"reusable_workflows"`
	WorkflowParseError string   `json:"workflow_parse_error,omitempty"`
	WorkflowContent    string   `json:"-"`
}

// BuildIntegration reads current installation permissions and workflow contents at the
// repository's default branch. It reloads svc through os before using its GitHub IDs.
func (a *App) BuildIntegration(ctx context.Context, os store.OrgStore, svc *core.Service) (*BuildIntegration, error) {
	if svc == nil {
		return nil, core.ErrInvalid
	}
	current, err := os.Service(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if current.Source.GitHubRepoID <= 0 || current.Build.Actions == nil {
		return nil, core.ErrInvalid
	}
	workflow := current.Build.Actions.Workflow
	if !strings.HasPrefix(workflow, ".github/workflows/") || path.Clean(workflow) != workflow || strings.Count(workflow, "/") != 2 || (!strings.HasSuffix(workflow, ".yml") && !strings.HasSuffix(workflow, ".yaml")) {
		return nil, fmt.Errorf("workflow path: %w", core.ErrInvalid)
	}
	repo, err := a.FindRepo(ctx, os, current.Source.GitHubRepoID)
	if err != nil {
		return nil, err
	}
	if !ValidRepoName(repo.FullName) {
		return nil, errors.New("github: invalid repository name")
	}
	inst, err := a.Installation(ctx, repo.InstallationID)
	if err != nil {
		return nil, err
	}
	if inst.ID != repo.InstallationID || inst.AppID != a.AppID() {
		return nil, ErrInstallationUnavailable
	}
	out := &BuildIntegration{ActionsWrite: inst.Permissions["actions"] == "write", DeploymentsWrite: inst.Permissions["deployments"] == "write", InstallationURL: a.manageURL(inst), InstallationID: inst.ID, Repo: repo.FullName, Workflow: workflow}
	jwt, err := a.jwt()
	if err != nil {
		return nil, err
	}
	var appInfo struct {
		Events *[]string `json:"events"`
	}
	// Older GitHub Enterprise versions may hide subscriptions. Preserve unknown rather
	// than reporting a missing subscription on permission/unsupported-endpoint errors.
	if err := a.do(ctx, http.MethodGet, "/app", "Bearer "+jwt, nil, &appInfo); err == nil && appInfo.Events != nil {
		found := false
		for _, event := range *appInfo.Events {
			if event == "workflow_run" {
				found = true
			}
		}
		out.WorkflowRun = &found
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tok, err := a.InstallationToken(ctx, inst.ID, []int64{repo.ID}, PermClone)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		ID            int64  `json:"id"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := a.do(ctx, http.MethodGet, "/repositories/"+strconv.FormatInt(repo.ID, 10), "token "+tok, nil, &metadata); err != nil {
		return nil, err
	}
	if metadata.ID != repo.ID || metadata.DefaultBranch == "" {
		return nil, errors.New("github: missing repository default branch")
	}
	out.DefaultBranch = metadata.DefaultBranch
	var file struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	segments := strings.Split(workflow, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	err = a.do(ctx, http.MethodGet, "/repos/"+repo.FullName+"/contents/"+strings.Join(segments, "/")+"?ref="+url.QueryEscape(out.DefaultBranch), "token "+tok, nil, &file)
	if IsNotFound(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if file.Type != "file" {
		return out, nil
	}
	out.WorkflowExists = true
	if file.Encoding != "base64" {
		return nil, errors.New("github: unsupported workflow content encoding")
	}
	content, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("github: decode workflow content: %w", err)
	}
	out.WorkflowContent = string(content)
	var doc struct {
		Jobs map[string]struct {
			Uses string `yaml:"uses"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		out.WorkflowParseError = "Workflow YAML could not be parsed"
		return out, nil
	}
	for _, job := range doc.Jobs {
		if job.Uses != "" {
			out.ReusableWorkflows = append(out.ReusableWorkflows, job.Uses)
		}
	}
	sort.Strings(out.ReusableWorkflows)
	return out, nil
}
