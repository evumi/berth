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

// TokenSource is deploy.GitTokenSource (declared here to keep the dependency one-way).
type TokenSource interface {
	GitToken(ctx context.Context, svc *core.Service) (string, error)
}

// GitTokens implements deploy.GitTokenSource and deploy.GitCloneSource: services connected
// through the GitHub App get an installation token of their org's installation, scoped to that
// one repository with contents:read, and clone GitHub's clone_url for that repository id (the
// stored repo_url is never trusted with the token); every other service uses Fallback
// (anonymous clones when nil) and its own URL.
type GitTokens struct {
	App      *App
	Store    store.Store
	Fallback TokenSource
}

// GitClone returns the URL to clone and the token for it. The token is never logged.
func (g *GitTokens) GitClone(ctx context.Context, svc *core.Service) (string, string, error) {
	if svc.Source.GitHubRepoID == 0 {
		if g.Fallback == nil {
			return svc.Source.RepoURL, "", nil
		}
		tok, err := g.Fallback.GitToken(ctx, svc)
		return svc.Source.RepoURL, tok, err
	}
	repo, err := g.repo(ctx, svc)
	if err != nil {
		return "", "", err
	}
	clone, err := g.App.cloneURL(repo)
	if err != nil {
		return "", "", err
	}
	tok, err := g.App.InstallationToken(ctx, repo.InstallationID, []int64{repo.ID}, PermClone)
	if err != nil {
		return "", "", fmt.Errorf("GitHub access to %s: %w", repo.FullName, err)
	}
	return clone, tok, nil
}

// GitToken returns the clone token for svc's stored repo_url. For a GitHub App service the
// token is given only when that URL is GitHub's clone URL of the service's repository id, so it
// can never be sent to another host or repository.
func (g *GitTokens) GitToken(ctx context.Context, svc *core.Service) (string, error) {
	clone, tok, err := g.GitClone(ctx, svc)
	if err != nil || svc.Source.GitHubRepoID == 0 {
		return tok, err
	}
	if !SameRepoURL(clone, svc.Source.RepoURL) {
		return "", errors.New("the service's repository URL is not the GitHub repository it is connected to; reconnect the repository")
	}
	return tok, nil
}

func (g *GitTokens) repo(ctx context.Context, svc *core.Service) (*Repo, error) {
	if !g.App.Configured() {
		return nil, errors.New("the service is connected through the GitHub App, which is not configured on this panel")
	}
	repo, err := g.App.FindRepo(ctx, g.Store.Org(svc.OrgID), svc.Source.GitHubRepoID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, errors.New("the GitHub App installation no longer has access to this repository; reconnect it in the org settings")
	}
	return repo, err
}

// BranchHead resolves the head commit of svc's branch (its repository's default branch when
// the service has none) through the org's installation. Services not connected through the
// GitHub App are core.ErrNotFound.
func (g *GitTokens) BranchHead(ctx context.Context, os store.OrgStore, svc *core.Service) (string, error) {
	if svc.Source.GitHubRepoID == 0 || g.App == nil || !g.App.Configured() {
		return "", fmt.Errorf("branch head: %w", core.ErrNotFound)
	}
	repo, err := g.App.FindRepo(ctx, os, svc.Source.GitHubRepoID)
	if err != nil {
		return "", err
	}
	branch := svc.Source.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if branch == "" || !ValidRepoName(repo.FullName) {
		return "", fmt.Errorf("branch head: %w", core.ErrNotFound)
	}
	tok, err := g.App.InstallationToken(ctx, repo.InstallationID, []int64{repo.ID}, PermClone)
	if err != nil {
		return "", err
	}
	var res struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := g.App.do(ctx, http.MethodGet, "/repos/"+repo.FullName+"/branches/"+url.PathEscape(branch), "token "+tok, nil, &res); err != nil {
		return "", err
	}
	if !shaRe.MatchString(res.Commit.SHA) {
		return "", errors.New("github: the branch has no valid head commit")
	}
	return res.Commit.SHA, nil
}

// cloneURL is repo's clone_url, accepted only as https on the configured GitHub host.
func (a *App) cloneURL(repo *Repo) (string, error) {
	u, err := url.Parse(repo.CloneURL)
	web, werr := url.Parse(a.cfg.WebURL)
	if err != nil || werr != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, web.Host) {
		return "", fmt.Errorf("GitHub returned an unexpected clone URL for %s", repo.FullName)
	}
	return repo.CloneURL, nil
}

// SameRepoURL compares two https repository URLs ignoring case, a trailing slash and ".git".
func SameRepoURL(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
		return s
	}
	return a != "" && norm(a) == norm(b)
}
