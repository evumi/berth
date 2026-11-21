package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitconn"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/store"
)

// GitConnections is the GitLab and Gitea connections service (*gitconn.Manager).
type GitConnections interface {
	Connect(ctx context.Context, os store.OrgStore, req gitconn.ConnectRequest, userID string) (*core.GitConnection, error)
	Update(ctx context.Context, os store.OrgStore, id string, req gitconn.UpdateRequest) (*core.GitConnection, error)
	Disconnect(ctx context.Context, os store.OrgStore, id string) error
	Repos(ctx context.Context, os store.OrgStore, id string) ([]gitprovider.Repo, error)
	ResolveRepo(ctx context.Context, os store.OrgStore, connID string, repoID int64) (*core.GitConnection, *gitprovider.Repo, error)
	EnsureHook(ctx context.Context, os store.OrgStore, c *core.GitConnection, repo *gitprovider.Repo) error
	ReleaseHook(ctx context.Context, os store.OrgStore, ref core.RepoRef)
	WebhookURL(connID string) string
	TrustedHosts(ctx context.Context) ([]string, error)
	SetTrustedHosts(ctx context.Context, hosts []string) ([]string, error)
}

// GitWebhook serves provider webhooks (*gitconn.Webhook).
type GitWebhook interface {
	Serve(w http.ResponseWriter, r *http.Request, connID string)
}

// gitErr maps connection errors to safe API errors.
func gitErr(err error) error {
	var fe *gitconn.FieldError
	switch {
	case errors.As(err, &fe):
		return invalid(fe.Field, fe.Message)
	case errors.Is(err, gitprovider.ErrUnauthorized):
		return &Error{Status: http.StatusBadGateway, Code: "git_error", Message: "the Git instance refused the connection's token; replace it in the org's Git settings"}
	case errors.Is(err, gitprovider.ErrForbidden):
		return &Error{Status: http.StatusBadGateway, Code: "git_error", Message: "the connection's token lacks a permission this needs"}
	case errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrInvalid), errors.Is(err, core.ErrConflict):
		return err
	case err != nil:
		return &Error{Status: http.StatusBadGateway, Code: "git_error", Message: "the Git instance could not be reached or answered with an error"}
	}
	return nil
}

type gitConnectionOut struct {
	core.GitConnection
	WebhookURL string `json:"webhook_url"`
	Services   int    `json:"services"`
}

func (s *server) gitConnOut(ctx context.Context, os store.OrgStore, c *core.GitConnection) gitConnectionOut {
	n := 0
	if svcs, err := os.ServicesByConnection(ctx, c.ID); err == nil {
		n = len(svcs)
	}
	return gitConnectionOut{GitConnection: *c, WebhookURL: s.d.GitConnections.WebhookURL(c.ID), Services: n}
}

func (s *server) gitReady(w http.ResponseWriter, r *http.Request) bool {
	if s.d.GitConnections == nil {
		s.writeError(w, r, unavailable("Git connections"))
		return false
	}
	return true
}

// GET /orgs/{org}/git/connections
func (s *server) listGitConnections(w http.ResponseWriter, r *http.Request) {
	if !s.gitReady(w, r) {
		return
	}
	ctx, os := r.Context(), s.org(r)
	cs, err := os.GitConnections(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]gitConnectionOut, 0, len(cs))
	for i := range cs {
		out = append(out, s.gitConnOut(ctx, os, &cs[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"connections": out})
}

// POST /orgs/{org}/git/connections (owner)
func (s *server) createGitConnection(w http.ResponseWriter, r *http.Request) {
	if !s.gitReady(w, r) {
		return
	}
	var req gitconn.ConnectRequest
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, os := r.Context(), s.org(r)
	c, err := s.d.GitConnections.Connect(ctx, os, req, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, gitErr(err))
		return
	}
	s.audit(r, os, "git.connect", "git_connection:"+c.ID, map[string]any{"provider": c.Provider, "base_url": c.BaseURL, "account": c.Account})
	writeJSON(w, http.StatusCreated, s.gitConnOut(ctx, os, c))
}

// connFromPath loads the path's connection through the org-scoped store first: another
// org's connection id is "not found" whatever else is configured.
func (s *server) connFromPath(w http.ResponseWriter, r *http.Request) (*core.GitConnection, bool) {
	c, err := s.org(r).GitConnection(r.Context(), chi.URLParam(r, "connection"))
	if err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	return c, s.gitReady(w, r)
}

// PATCH /orgs/{org}/git/connections/{connection} (owner)
func (s *server) patchGitConnection(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.connFromPath(w, r); !ok {
		return
	}
	var req gitconn.UpdateRequest
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, os := r.Context(), s.org(r)
	c, err := s.d.GitConnections.Update(ctx, os, chi.URLParam(r, "connection"), req)
	if err != nil {
		s.writeError(w, r, gitErr(err))
		return
	}
	s.audit(r, os, "git.update", "git_connection:"+c.ID, map[string]any{"renamed": req.Name != nil, "token_replaced": req.Token != nil})
	writeJSON(w, http.StatusOK, s.gitConnOut(ctx, os, c))
}

// DELETE /orgs/{org}/git/connections/{connection} (owner)
func (s *server) deleteGitConnection(w http.ResponseWriter, r *http.Request) {
	c, ok := s.connFromPath(w, r)
	if !ok {
		return
	}
	ctx, os, id := r.Context(), s.org(r), c.ID
	// Disconnecting always goes through (an owner revoking a leaked token must not wait for a
	// node), and only then are the connection's previews closed, in the background.
	if err := s.d.GitConnections.Disconnect(ctx, os, id); err != nil {
		s.writeError(w, r, gitErr(err))
		return
	}
	s.closeConnectionPreviews(os.OrgID(), id)
	s.audit(r, os, "git.disconnect", "git_connection:"+id, map[string]any{"provider": c.Provider, "base_url": c.BaseURL})
	w.WriteHeader(http.StatusNoContent)
}

// closeConnectionPreviews tears down a removed connection's previews: no close event can reach
// them any more. A second pass after the webhook processing timeout catches an event that was
// accepted before the disconnect and created or revived a preview afterwards.
func (s *server) closeConnectionPreviews(orgID, connID string) {
	if s.d.Previews == nil {
		return
	}
	pass := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if n, err := s.d.Previews.CloseConnection(ctx, orgID, connID); err != nil {
			s.log.Warn("close the previews of a removed Git connection", "org", orgID, "connection", connID, "closed", n, "err", err)
		}
	}
	go func() {
		pass()
		time.Sleep(gitconn.WebhookTimeout + time.Minute)
		pass()
	}()
}

// GET /orgs/{org}/git/connections/{connection}/repos
func (s *server) gitConnectionRepos(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.connFromPath(w, r); !ok {
		return
	}
	repos, err := s.d.GitConnections.Repos(r.Context(), s.org(r), chi.URLParam(r, "connection"))
	if err != nil {
		s.writeError(w, r, gitErr(err))
		return
	}
	if repos == nil {
		repos = []gitprovider.Repo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

// POST /git/webhook/{connection}: public; verified per connection.
func (s *server) gitWebhook(w http.ResponseWriter, r *http.Request) {
	if s.d.GitWebhook == nil {
		s.writeError(w, r, unavailable("Git webhooks"))
		return
	}
	s.d.GitWebhook.Serve(w, r, chi.URLParam(r, "connection"))
}

// GET /platform/git-trusted-hosts (platform admin)
func (s *server) getGitTrustedHosts(w http.ResponseWriter, r *http.Request) {
	if !s.gitReady(w, r) {
		return
	}
	hosts, err := s.d.GitConnections.TrustedHosts(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

// PUT /platform/git-trusted-hosts (platform admin)
func (s *server) putGitTrustedHosts(w http.ResponseWriter, r *http.Request) {
	if !s.gitReady(w, r) {
		return
	}
	var req struct {
		Hosts []string `json:"hosts"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	hosts, err := s.d.GitConnections.SetTrustedHosts(r.Context(), req.Hosts)
	if err != nil {
		s.writeError(w, r, gitErr(err))
		return
	}
	s.auditPlatform(r, "platform.git_trusted_hosts", map[string]any{"hosts": hosts})
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

// checkGitConnRepo is the service create/update hook for source.git_connection_id and
// source.git_repo_id: the repository must be reachable through the org's connection, and then
// its clone URL (and default branch) come from the instance, not from the client. cur is nil
// on create. The returned func creates the repository webhook after the service is saved.
func (s *server) checkGitConnRepo(ctx context.Context, os store.OrgStore, svc, cur *core.Service) (func(), error) {
	src := &svc.Source
	none := func() {}
	if src.GitConnectionID == "" && src.GitRepoID == 0 {
		if cur != nil && cur.Source.GitConnectionID != "" {
			// Detached from its connection: drop Berth's webhook once no service uses the repo.
			orgID, old := os.OrgID(), cur.Source.Repo()
			return func() { s.releaseGitHook(orgID, old) }, nil
		}
		return none, nil
	}
	if src.GitConnectionID == "" || src.GitRepoID <= 0 {
		return nil, invalid("source.git_repo_id", "git_connection_id and git_repo_id go together")
	}
	if src.Type != core.SourceGit && !src.WorkerApp() {
		return nil, invalid("source.git_connection_id", "a Git connection applies to git sources only")
	}
	if cur != nil && cur.Source.Type == core.SourceWorker && cur.Source.Repo() != src.Repo() {
		// A Worker keeps its repository (patchService checks the URL; this is the id form).
		return nil, invalid("source", "a Worker's source mode and repository cannot be changed")
	}
	if cur != nil && cur.Source.Repo() == src.Repo() {
		src.RepoURL, src.GitHubRepoID = cur.Source.RepoURL, 0 // the instance's spelling, as connected
		return none, nil
	}
	if cur == nil && src.GitHubRepoID != 0 {
		return nil, invalid("source.git_connection_id", "use either github_repo_id or a Git connection, not both")
	}
	if s.d.GitConnections == nil {
		return nil, invalid("source.git_connection_id", "Git connections are not available on this panel")
	}
	conn, repo, err := s.d.GitConnections.ResolveRepo(ctx, os, src.GitConnectionID, src.GitRepoID)
	if err != nil {
		return nil, gitErr(err)
	}
	src.RepoURL, src.GitHubRepoID = repo.CloneURL, 0
	if src.Branch == "" {
		src.Branch = repo.DefaultBranch
	}
	var old core.RepoRef
	if cur != nil {
		old = cur.Source.Repo()
	}
	orgID := os.OrgID()
	return func() {
		// After the response's work: a slow instance must not hold the request.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			bos := s.d.Store.Org(orgID)
			_ = s.d.GitConnections.EnsureHook(ctx, bos, conn, repo)
			if old.Connection != "" {
				s.d.GitConnections.ReleaseHook(ctx, bos, old)
			}
		}()
	}, nil
}

// releaseGitHook drops Berth's webhook on a repository its last service left (deleted).
func (s *server) releaseGitHook(orgID string, ref core.RepoRef) {
	if s.d.GitConnections == nil || ref.Connection == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.d.GitConnections.ReleaseHook(ctx, s.d.Store.Org(orgID), ref)
	}()
}
