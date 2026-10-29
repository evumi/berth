package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (f *Feedback) reportGitHubDeployment(ctx context.Context, os store.OrgStore, d *core.Deployment, env *core.Environment, installationID, repoID int64, repo string) error {
	mapping, err := os.GitHubDeployment(ctx, d.ID)
	fresh := errors.Is(err, core.ErrNotFound)
	if err != nil && !fresh {
		return err
	}
	if fresh {
		mapping = &store.GitHubDeployment{DeploymentID: d.ID, InstallationID: installationID, RepoID: repoID, Repo: repo, GitHubID: -1}
	}
	tok, err := f.app.InstallationToken(ctx, mapping.InstallationID, []int64{mapping.RepoID}, map[string]string{"deployments": "write"})
	if err != nil {
		return err
	}
	if !ValidRepoName(mapping.Repo) {
		return errors.New("github: invalid deployment repository")
	}
	route := "/repos/" + mapping.Repo + "/deployments"
	if mapping.GitHubID < 0 {
		// A durable negative ID is a creation intent. On restart/retry search only; an absent
		// eventually-consistent result never licenses another POST.
		if !fresh {
			for page := 1; page <= 10; page++ {
				var rows []struct {
					ID      int64 `json:"id"`
					Payload struct {
						BerthDeploymentID string `json:"berth_deployment_id"`
					} `json:"payload"`
				}
				if err := f.app.do(ctx, http.MethodGet, fmt.Sprintf("%s?sha=%s&per_page=100&page=%d", route, url.QueryEscape(d.CommitSHA), page), "token "+tok, nil, &rows); err != nil {
					return err
				}
				for _, r := range rows {
					if r.Payload.BerthDeploymentID == d.ID && r.ID > 0 {
						if mapping.GitHubID > 0 && mapping.GitHubID != r.ID {
							return errors.New("github: conflicting deployment markers")
						}
						mapping.GitHubID = r.ID
					}
				}
				if len(rows) < 100 {
					break
				}
				if page == 10 {
					return errors.New("github: deployment lookup pagination limit")
				}
			}
			if mapping.GitHubID < 0 {
				return errors.New("github: deployment creation unresolved")
			}
		} else {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := os.PutGitHubDeployment(ctx, mapping); err != nil {
				return err
			}
			cfg := f.app.cfg
			cfg.MaxAttempts = 1
			client := *cfg.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			cfg.HTTPClient = &client
			once := &App{cfg: cfg}
			project, err := os.Project(ctx, env.ProjectID)
			if err != nil {
				return err
			}
			body := map[string]any{"ref": d.CommitSHA, "auto_merge": false, "required_contexts": []string{}, "environment": project.Slug + "/" + env.Name, "transient_environment": env.Kind == core.EnvPreview, "production_environment": env.Kind != core.EnvPreview, "payload": map[string]string{"berth_deployment_id": d.ID}}
			var result struct {
				ID int64 `json:"id"`
			}
			if err := once.do(ctx, http.MethodPost, route, "token "+tok, body, &result); err != nil {
				return err
			}
			if result.ID <= 0 {
				return errors.New("github: deployment response missing ID")
			}
			mapping.GitHubID = result.ID
		}
		if err := os.PutGitHubDeployment(ctx, mapping); err != nil {
			return err
		}
	}
	state := "in_progress"
	switch d.Status {
	case core.DeployQueued, core.DeployDispatching:
		state = "queued"
	case core.DeployLive:
		state = "success"
	case core.DeployFailed:
		state = "failure"
	case core.DeployCancelled:
		state = "error"
	case core.DeployRolledBack, core.DeploySuperseded:
		state = "inactive"
	}
	body := map[string]any{"state": state, "log_url": f.deploymentURL(os.OrgID(), d.ServiceID, d.ID), "auto_inactive": false, "environment_url": ""}
	if d.Status == core.DeployLive {
		body["environment_url"] = f.url(ctx, os, d.ServiceID, d.EnvironmentID)
	}
	return f.app.do(ctx, http.MethodPost, fmt.Sprintf("%s/%d/statuses", route, mapping.GitHubID), "token "+tok, body, nil)
}
