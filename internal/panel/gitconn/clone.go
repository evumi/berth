package gitconn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func newConnID() string { return ids.New(ids.GitConnection) }

// Next is the clone source for everything else (github.GitTokens).
type Next interface {
	GitToken(ctx context.Context, svc *core.Service) (string, error)
	GitClone(ctx context.Context, svc *core.Service) (cloneURL, token string, err error)
	BranchHead(ctx context.Context, os store.OrgStore, svc *core.Service) (string, error)
}

// Clones is deploy.GitCloneSource (and GitCloneHints, previews.BranchHeads) for every service:
// GitLab and Gitea services clone the repository's URL from their connection with its token,
// everything else goes to Next.
type Clones struct {
	M    *Manager
	Next Next
}

func (c Clones) GitToken(ctx context.Context, svc *core.Service) (string, error) {
	if svc.Source.GitConnectionID == "" {
		return c.Next.GitToken(ctx, svc)
	}
	_, tok, err := c.GitClone(ctx, svc)
	return tok, err
}

// GitClone resolves the repository by id through the connection, so the token only ever goes
// to the connection's host and the repository it names (never to a stored repo_url).
func (c Clones) GitClone(ctx context.Context, svc *core.Service) (string, string, error) {
	if svc.Source.GitConnectionID == "" {
		return c.Next.GitClone(ctx, svc)
	}
	conn, _, repo, err := c.resolve(ctx, svc)
	if err != nil {
		return "", "", err
	}
	tok, err := c.M.token(ctx, conn)
	if err != nil {
		return "", "", err
	}
	return repo.CloneURL, tok, nil
}

// resolve loads the service's connection and repository, with a clone URL on the
// connection's own host.
func (c Clones) resolve(ctx context.Context, svc *core.Service) (*core.GitConnection, gitprovider.Client, *gitprovider.Repo, error) {
	os := c.M.cfg.Store.Org(svc.OrgID)
	conn, err := os.GitConnection(ctx, svc.Source.GitConnectionID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil, errors.New("the service's Git connection was removed; connect the repository again")
	}
	if err != nil {
		return nil, nil, nil, err
	}
	cl, err := c.M.Client(ctx, conn)
	if err != nil {
		return nil, nil, nil, err
	}
	repo, err := cl.Repo(ctx, svc.Source.GitRepoID)
	c.M.noteResult(ctx, os, conn, err)
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, gitprovider.ErrForbidden) {
		return nil, nil, nil, fmt.Errorf("the %s connection %q can no longer reach this repository", conn.Provider, conn.Name)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s connection %q: %w", conn.Provider, conn.Name, err)
	}
	if !sameHost(repo.CloneURL, conn.BaseURL) {
		return nil, nil, nil, fmt.Errorf("the instance returned a clone URL on another host for %s", repo.FullName)
	}
	return conn, cl, repo, nil
}

// DeployTokenTTL bounds a per-build deploy token that could not be revoked (the panel stopped
// mid-build): it expires on its own.
const DeployTokenTTL = 3 * time.Hour

// GitBuildCredentials is deploy.GitBuildCredentials: a GitLab service's build gets a project
// deploy token that can only read that repository and is revoked when the build ends, instead
// of the connection's long-lived token. Gitea has no such credential (ok false: GitClone). When
// GitLab refuses to mint one (the token is not Maintainer, or deploy tokens are disabled) the
// build falls back to the connection token, as before.
func (c Clones) GitBuildCredentials(ctx context.Context, svc *core.Service, deploymentID string) (string, string, string, func(), bool, error) {
	if svc.Source.GitConnectionID == "" {
		return "", "", "", nil, false, nil
	}
	conn, cl, repo, err := c.resolve(ctx, svc)
	if err != nil {
		return "", "", "", nil, false, err
	}
	issuer, ok := cl.(gitprovider.DeployTokenIssuer)
	if !ok {
		// No per-build credential for this provider (Gitea): the connection token, from the
		// repository already resolved here.
		tok, err := c.M.token(ctx, conn)
		if err != nil {
			return "", "", "", nil, false, err
		}
		return repo.CloneURL, "", tok, nil, true, nil
	}
	dt, err := issuer.CreateDeployToken(ctx, repo, "berth-"+deploymentID, time.Now().Add(DeployTokenTTL))
	if err != nil {
		c.M.log.Warn("could not mint a per-build deploy token; the build uses the connection token",
			"org", svc.OrgID, "connection", conn.ID, "repo", repo.ID, "err", err)
		tok, terr := c.M.token(ctx, conn)
		if terr != nil {
			return "", "", "", nil, false, terr
		}
		return repo.CloneURL, "", tok, nil, true, nil
	}
	release := func() {
		rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := issuer.RevokeDeployToken(rctx, repo, dt.ID); err != nil {
			c.M.log.Warn("revoke a per-build deploy token (it expires on its own)", "connection", conn.ID, "repo", repo.ID, "err", err)
		}
	}
	return repo.CloneURL, dt.Username, dt.Token, release, true, nil
}

// GitCloneHints tells the agent where a preview's pull request head lives (the commit may sit
// only in a fork, reachable from the base repository's pull ref) and which private host it
// may reach (a trusted host).
func (c Clones) GitCloneHints(ctx context.Context, svc *core.Service, env *core.Environment) (string, string) {
	if svc.Source.GitConnectionID == "" {
		return "", ""
	}
	os := c.M.cfg.Store.Org(svc.OrgID)
	conn, err := os.GitConnection(ctx, svc.Source.GitConnectionID)
	if err != nil {
		return "", ""
	}
	private := ""
	if c.M.trusted(ctx, conn.BaseURL) {
		private = strings.TrimSuffix(hostPort(conn.BaseURL), ":443")
	}
	fetch := ""
	if env != nil && env.Kind == core.EnvPreview && env.PRNumber > 0 && env.PRRepo() == svc.Source.Repo() {
		switch conn.Provider {
		case core.GitProviderGitLab:
			fetch = fmt.Sprintf("refs/merge-requests/%d/head", env.PRNumber)
		case core.GitProviderGitea:
			fetch = fmt.Sprintf("refs/pull/%d/head", env.PRNumber)
		}
	}
	return fetch, private
}

// BranchHead is previews.BranchHeads for connection services.
func (c Clones) BranchHead(ctx context.Context, os store.OrgStore, svc *core.Service) (string, error) {
	if svc.Source.GitConnectionID == "" {
		return c.Next.BranchHead(ctx, os, svc)
	}
	conn, err := os.GitConnection(ctx, svc.Source.GitConnectionID)
	if err != nil {
		return "", err
	}
	cl, err := c.M.Client(ctx, conn)
	if err != nil {
		return "", err
	}
	repo, err := cl.Repo(ctx, svc.Source.GitRepoID)
	if err != nil {
		return "", err
	}
	branch := svc.Source.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if branch == "" {
		return "", fmt.Errorf("branch head: %w", core.ErrNotFound)
	}
	return cl.BranchHead(ctx, repo, branch)
}

// SetStatus is github.Forge: a commit status on a repository of an org's connection.
func (m *Manager) SetStatus(ctx context.Context, orgID string, ref core.RepoRef, sha string, st gitprovider.CommitStatus) error {
	cl, repo, err := m.repoClient(ctx, orgID, ref)
	if err != nil || cl == nil {
		return err
	}
	return cl.SetStatus(ctx, repo, sha, st)
}

// UpsertComment is github.Forge: the preview comment on a merge or pull request.
func (m *Manager) UpsertComment(ctx context.Context, orgID string, ref core.RepoRef, number int, commentID int64, body string) (int64, error) {
	cl, repo, err := m.repoClient(ctx, orgID, ref)
	if err != nil || cl == nil {
		return commentID, err
	}
	return cl.UpsertComment(ctx, repo, number, commentID, body)
}

// repoClient: nil client (and nil error) when the connection is gone, so feedback is dropped
// rather than retried forever.
func (m *Manager) repoClient(ctx context.Context, orgID string, ref core.RepoRef) (gitprovider.Client, *gitprovider.Repo, error) {
	os := m.cfg.Store.Org(orgID)
	conn, err := os.GitConnection(ctx, ref.Connection)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	cl, err := m.Client(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	// Feedback sends several statuses per deployment: the repository's name and URL are
	// looked up once per cacheTTL, not before every call to a rate-limited API.
	m.mu.Lock()
	c, ok := m.repos[ref]
	m.mu.Unlock()
	if ok && time.Since(c.at) < cacheTTL {
		return cl, c.repo, nil
	}
	repo, err := cl.Repo(ctx, ref.ID)
	m.noteResult(ctx, os, conn, err)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	if m.repos == nil {
		m.repos = map[core.RepoRef]cachedRepo{}
	}
	if len(m.repos) >= 1024 {
		// A small cache: dropping it whole keeps the bound without scanning on every insert.
		clear(m.repos)
	}
	m.repos[ref] = cachedRepo{repo: repo, at: time.Now()}
	m.mu.Unlock()
	return cl, repo, nil
}
