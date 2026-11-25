package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// productionMarker starts Berth's production comment. It carries the environment id so the
// comment is found again after a restart without storing its id (the preview comment keeps
// its id on the preview link; production has no such row).
func productionMarker(envID string) string { return "<!-- berth:production env=" + envID + " -->" }

// listPages bounds pagination of pull request and comment listings.
const listPages = 10

// OpenPullRequests returns the numbers of open pull requests of repo whose head is branch of
// the same repository (fork heads are excluded).
func (a *App) OpenPullRequests(ctx context.Context, installationID, repoID int64, repo, branch string) ([]int, error) {
	if !ValidRepoName(repo) || branch == "" {
		return nil, errors.New("github: invalid repository name or branch")
	}
	tok, err := a.feedbackToken(ctx, installationID, repoID)
	if err != nil {
		return nil, err
	}
	owner, _, _ := strings.Cut(repo, "/")
	var out []int
	for page := 1; page <= listPages; page++ {
		var rows []struct {
			Number int `json:"number"`
			Head   struct {
				Ref  string `json:"ref"`
				Repo *struct {
					ID int64 `json:"id"`
				} `json:"repo"`
			} `json:"head"`
		}
		path := fmt.Sprintf("/repos/%s/pulls?state=open&per_page=100&page=%d&head=%s", repo, page, url.QueryEscape(owner+":"+branch))
		if err := a.do(ctx, http.MethodGet, path, "token "+tok, nil, &rows); err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Head.Ref == branch && r.Head.Repo != nil && r.Head.Repo.ID == repoID {
				out = append(out, r.Number)
			}
		}
		if len(rows) < 100 {
			break
		}
	}
	return out, nil
}

// FindComment returns the id of this app's comment on pull request number whose body starts
// with marker, or 0.
func (a *App) FindComment(ctx context.Context, installationID, repoID int64, repo string, number int, marker string) (int64, error) {
	if !ValidRepoName(repo) || number <= 0 {
		return 0, errors.New("github: invalid repository name or pull request number")
	}
	tok, err := a.feedbackToken(ctx, installationID, repoID)
	if err != nil {
		return 0, err
	}
	for page := 1; page <= listPages; page++ {
		var rows []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			App  *struct {
				ID int64 `json:"id"`
			} `json:"performed_via_github_app"`
		}
		path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100&page=%d", repo, number, page)
		if err := a.do(ctx, http.MethodGet, path, "token "+tok, nil, &rows); err != nil {
			return 0, err
		}
		for _, r := range rows {
			// Only our own comments: anyone can paste the marker, and only the app can edit its own.
			if strings.HasPrefix(r.Body, marker) && r.App != nil && r.App.ID == a.cfg.AppID {
				return r.ID, nil
			}
		}
		if len(rows) < 100 {
			break
		}
	}
	return 0, nil
}

// reportProduction posts or edits the one production comment on each open same-repository
// pull request whose head is the service's production branch. It never reports an error for
// "no pull request".
func (f *Feedback) reportProduction(ctx context.Context, os store.OrgStore, env *core.Environment, svc *core.Service, installationID, repoID int64, repo string) error {
	r, err := f.app.FindRepo(ctx, os, repoID)
	if err != nil {
		return err
	}
	branch := f.productionBranch(svc, r.DefaultBranch)
	if branch == "" {
		return nil
	}
	numbers, err := f.app.OpenPullRequests(ctx, installationID, repoID, repo, branch)
	if err != nil || len(numbers) == 0 {
		return err
	}
	body, err := f.productionBody(ctx, os, env, repoID, branch, r.DefaultBranch)
	if err != nil {
		return err
	}
	marker := productionMarker(env.ID)
	var errs []error
	for _, n := range numbers {
		id, err := f.app.FindComment(ctx, installationID, repoID, repo, n, marker)
		if err == nil {
			_, err = f.app.UpsertComment(ctx, installationID, repoID, repo, n, id, body)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (f *Feedback) productionBranch(svc *core.Service, defaultBranch string) string {
	if svc.Source.Branch != "" {
		return svc.Source.Branch
	}
	return defaultBranch
}

// productionBody lists the latest deployment of every production service of the environment
// deployed from branch. Hostnames, statuses and commits only: never variables or error text.
func (f *Feedback) productionBody(ctx context.Context, os store.OrgStore, env *core.Environment, repoID int64, branch, defaultBranch string) (string, error) {
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(productionMarker(env.ID) + "\n**Berth production deployment**\n\n")
	b.WriteString("| Service | Status | Production | Commit | Deployment |\n|---|---|---|---|---|\n")
	for _, s := range svcs {
		if s.Platform != "" || s.Source.Repo().Connection != "" || s.Source.GitHubRepoID != repoID || f.productionBranch(&s, defaultBranch) != branch {
			continue
		}
		ds, err := os.Deployments(ctx, s.ID, env.ID, 1)
		if err != nil {
			return "", err
		}
		if len(ds) == 0 {
			continue
		}
		d := ds[0]
		u := "-"
		if d.Status == core.DeployLive && s.Public && s.Port > 0 {
			if x := f.url(ctx, os, s.ID, env.ID); x != "" {
				u = x
			}
		}
		short := d.CommitSHA
		if len(short) > 7 {
			short = short[:7]
		}
		detail := "-"
		if target := f.deploymentURL(os.OrgID(), s.ID, d.ID); target != "" {
			detail = "[Deployment](" + target + ")"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | `%s` | %s |\n", mdCell(s.Name), plainStatus(d.Status), mdCell(u), mdCell(short), detail)
	}
	b.WriteString("\nUpdated by Berth on each production deployment.\n")
	return b.String(), nil
}
