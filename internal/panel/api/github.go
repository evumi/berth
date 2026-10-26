package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/store"
)

// P1 GitHub App and preview routes (docs/API.md "GitHub", "Previews").

// GitHubApp is what the API needs from internal/panel/github (*github.App).
type GitHubApp interface {
	Configured() bool
	InstallURL(state string) string
	NewState(orgID, userID string) string
	Connect(ctx context.Context, st store.Store, orgID, userID string, installationID int64, state string) (*core.GitHubInstallation, error)
	Repos(ctx context.Context, os store.OrgStore) ([]github.Repo, error)
	FindRepo(ctx context.Context, os store.OrgStore, repoID int64) (*github.Repo, error)
}

// Previews is what the API needs from internal/panel/previews (*previews.Manager).
type Previews interface {
	Approve(ctx context.Context, orgID, envID, userID, headSHA string) (*core.Environment, error)
	Wake(ctx context.Context, orgID, envID string) (*core.Environment, error)
	// PinDeployment names the commit (or image) a manual deployment into a preview runs.
	PinDeployment(ctx context.Context, os store.OrgStore, env *core.Environment, svc *core.Service, d *core.Deployment) (string, error)
}

func (s *server) githubReady() bool { return s.d.GitHub != nil && s.d.GitHub.Configured() }

// githubErr maps GitHub and preview errors to safe API errors.
func githubErr(err error) error {
	switch {
	case errors.Is(err, github.ErrNotConfigured):
		return unavailable("the GitHub App")
	case errors.Is(err, github.ErrState):
		return invalid("state", err.Error())
	case errors.Is(err, previews.ErrState), errors.Is(err, previews.ErrNoApprovedCommit):
		return conflict(err.Error())
	case errors.Is(err, github.ErrInstallationUnavailable):
		// Never says whether another org holds it.
		return conflict("cannot connect this installation")
	}
	// Any other conflict (a deployment or domain race on approve or wake) keeps the generic
	// message of mapError.
	var ae *github.APIError
	if errors.As(err, &ae) {
		return &Error{Status: http.StatusBadGateway, Code: "github_error", Message: "GitHub answered: " + ae.Error()}
	}
	return err
}

func (s *server) githubWebhook(w http.ResponseWriter, r *http.Request) {
	if s.d.GitHubWebhook == nil {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	s.d.GitHubWebhook.ServeHTTP(w, r)
}

// githubApp: GET /github/app[?org=<org>]. With an org the caller is a member of, the install
// URL carries a signed state bound to that org and the caller.
func (s *server) githubApp(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"configured": s.githubReady(), "install_url": ""}
	if !s.githubReady() {
		writeJSON(w, http.StatusOK, out)
		return
	}
	state := ""
	if org := r.URL.Query().Get("org"); org != "" {
		m, err := s.d.Store.System().Membership(r.Context(), org, s.user(r).ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if !m.Role.Can(core.RoleMember) {
			s.writeError(w, r, forbidden("connecting GitHub needs the member role"))
			return
		}
		state = s.d.GitHub.NewState(org, s.user(r).ID)
	}
	out["install_url"] = s.d.GitHub.InstallURL(state)
	writeJSON(w, http.StatusOK, out)
}

// githubSetup is the GitHub App's Setup URL (GET /api/v1/github/setup): GitHub redirects the
// browser here after an install with installation_id and the state. It connects the
// installation and redirects to the org's settings page.
func (s *server) githubSetup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	org := github.StateOrg(state)
	if org == "" {
		s.writeError(w, r, invalid("state", "the install link has no valid state; start the connection from Berth"))
		return
	}
	dest := "/o/" + url.PathEscape(org) + "/settings"
	fail := func(code string) {
		http.Redirect(w, r, dest+"?github=error&reason="+url.QueryEscape(code), http.StatusSeeOther)
	}
	if !s.githubReady() {
		fail("not_configured")
		return
	}
	m, err := s.d.Store.System().Membership(r.Context(), org, s.user(r).ID)
	if err != nil || !m.Role.Can(core.RoleMember) {
		s.writeError(w, r, notFound("org"))
		return
	}
	id, err := strconv.ParseInt(q.Get("installation_id"), 10, 64)
	if err != nil || id <= 0 {
		fail("installation_id")
		return
	}
	inst, err := s.d.GitHub.Connect(r.Context(), s.d.Store, org, s.user(r).ID, id, state)
	if err != nil {
		s.log.WarnContext(r.Context(), "connect GitHub installation", "org", org, "installation", id, "err", err)
		switch e := githubErr(err).(type) {
		case *Error:
			fail(e.Code)
		default:
			fail("internal")
		}
		return
	}
	s.audit(r, s.d.Store.Org(org), "github.connect", "github_installation:"+inst.ID, map[string]any{"installation_id": id, "account": inst.AccountLogin})
	http.Redirect(w, r, dest+"?github=connected", http.StatusSeeOther)
}

type connectInstallationReq struct {
	InstallationID int64  `json:"installation_id"`
	State          string `json:"state"`
}

func (s *server) connectInstallation(w http.ResponseWriter, r *http.Request) {
	if !s.githubReady() {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	var req connectInstallationReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.InstallationID <= 0 {
		s.writeError(w, r, invalid("installation_id", "installation_id is required"))
		return
	}
	if req.State == "" {
		s.writeError(w, r, invalid("state", "state is required: pass the state GitHub sent back to the setup URL"))
		return
	}
	os := s.org(r)
	inst, err := s.d.GitHub.Connect(r.Context(), s.d.Store, os.OrgID(), s.user(r).ID, req.InstallationID, req.State)
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	s.audit(r, os, "github.connect", "github_installation:"+inst.ID, map[string]any{"installation_id": req.InstallationID, "account": inst.AccountLogin})
	writeJSON(w, http.StatusCreated, inst)
}

func (s *server) githubRepos(w http.ResponseWriter, r *http.Request) {
	if !s.githubReady() {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	repos, err := s.d.GitHub.Repos(r.Context(), s.org(r))
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].FullName < repos[j].FullName })
	writeJSON(w, http.StatusOK, items(repos))
}

// checkGitHubRepo is the service-create hook for source.github_repo_id: the repository must be
// reachable through one of the org's installations (checked against GitHub), and then the
// clone URL (and default branch) come from GitHub, not from the client.
func (s *server) checkGitHubRepo(ctx context.Context, os store.OrgStore, svc *core.Service) error {
	id := svc.Source.GitHubRepoID
	if id == 0 {
		return nil
	}
	if svc.Source.Type != core.SourceGit {
		return invalid("source.github_repo_id", "github_repo_id applies to git sources only")
	}
	if !s.githubReady() {
		return invalid("source.github_repo_id", "the GitHub App is not configured on this panel")
	}
	repo, err := s.d.GitHub.FindRepo(ctx, os, id)
	if errors.Is(err, core.ErrNotFound) {
		return invalid("source.github_repo_id", "this repository is not available to the org's GitHub App installations")
	}
	if err != nil {
		return githubErr(err)
	}
	svc.Source.RepoURL = repo.CloneURL
	if svc.Source.Branch == "" {
		svc.Source.Branch = repo.DefaultBranch
	}
	return nil
}

// ---- previews ----

type approveReq struct {
	HeadSHA string `json:"head_sha"`
}

// approvePreview releases a fork PR preview and deploys it. The optional head_sha pins the
// commit the member reviewed.
func (s *server) approvePreview(w http.ResponseWriter, r *http.Request) {
	if s.d.Previews == nil {
		s.approveEnvironment(w, r)
		return
	}
	if _, err := s.org(r).Environment(r.Context(), chi.URLParam(r, "env")); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req approveReq
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if req.HeadSHA != "" && !shaRe.MatchString(req.HeadSHA) {
		s.writeError(w, r, invalid("head_sha", "head_sha must be a commit SHA"))
		return
	}
	os := s.org(r)
	env, err := s.d.Previews.Approve(r.Context(), os.OrgID(), chi.URLParam(r, "env"), s.user(r).ID, req.HeadSHA)
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	s.audit(r, os, "environment.approve", "environment:"+env.ID, map[string]any{"head_sha": env.HeadSHA})
	writeJSON(w, http.StatusOK, env)
}

func (s *server) wakePreview(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	// Load first: an id from another org is "not found" whatever else is configured.
	if _, err := os.Environment(r.Context(), chi.URLParam(r, "env")); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Previews == nil {
		s.writeError(w, r, unavailable("previews"))
		return
	}
	env, err := s.d.Previews.Wake(r.Context(), os.OrgID(), chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	s.audit(r, os, "environment.wake", "environment:"+env.ID, nil)
	writeJSON(w, http.StatusOK, env)
}

type projectView struct {
	core.Project
	PreviewCopyKeys []string `json:"preview_copy_keys"`
	// RoutesWarning (PATCH only): protection or the toolbar changed, and the route push did not
	// reach every ingress node.
	RoutesWarning string `json:"routes_warning,omitempty"`
}

func (s *server) projectWithKeys(ctx context.Context, os store.OrgStore, p *core.Project) (projectView, error) {
	keys, err := os.PreviewCopyKeys(ctx, p.ID)
	if keys == nil {
		keys = []string{}
	}
	return projectView{Project: *p, PreviewCopyKeys: keys}, err
}

// getProjectP1 is getProject plus preview_copy_keys.
func (s *server) getProjectP1(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.projectWithKeys(r.Context(), os, p)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

const maxPreviewCopyKeys = 200

// patchProjectP1 adds preview_copy_keys to PATCH /projects/{project}: the production variable
// keys copied server side into every new preview environment (rule 7: nothing else is). The
// other fields are handled by patchProject.
func (s *server) patchProjectP1(w http.ResponseWriter, r *http.Request) {
	if err := requireJSON(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, defaultBodyLimit))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var probe struct {
		Keys *[]string `json:"preview_copy_keys"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		s.writeError(w, r, invalid("", "malformed JSON body"))
		return
	}
	var keys []string
	if probe.Keys != nil {
		if len(*probe.Keys) > maxPreviewCopyKeys {
			s.writeError(w, r, invalid("preview_copy_keys", "at most "+itoa(maxPreviewCopyKeys)+" keys"))
			return
		}
		seen := map[string]bool{}
		keys = []string{}
		for _, k := range *probe.Keys {
			if !validVarKey(k) {
				s.writeError(w, r, invalid("preview_copy_keys", "invalid variable key "+strconv.Quote(trimSlug(k, 64))))
				return
			}
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	rec := &bufferedResponse{header: http.Header{}}
	s.patchProject(rec, r)
	if rec.status != http.StatusOK {
		rec.flush(w)
		return
	}
	os := s.org(r)
	var p core.Project
	if err := json.Unmarshal(rec.body.Bytes(), &p); err != nil {
		s.writeError(w, r, err)
		return
	}
	var extra struct {
		RoutesWarning string `json:"routes_warning"`
	}
	_ = json.Unmarshal(rec.body.Bytes(), &extra)
	if keys != nil {
		if err := os.SetPreviewCopyKeys(r.Context(), p.ID, keys); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.audit(r, os, "project.preview_copy_keys", "project:"+p.ID, map[string]any{"keys": keys})
	}
	v, err := s.projectWithKeys(r.Context(), os, &p)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v.RoutesWarning = extra.RoutesWarning
	writeJSON(w, http.StatusOK, v)
}

// bufferedResponse captures a handler's response so a wrapper can extend it.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }
func (b *bufferedResponse) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}
func (b *bufferedResponse) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

func (b *bufferedResponse) flush(w http.ResponseWriter) {
	for k, v := range b.header {
		w.Header()[k] = v
	}
	if b.status == 0 {
		b.status = http.StatusOK
	}
	w.WriteHeader(b.status)
	_, _ = w.Write(b.body.Bytes())
}

type envView struct {
	core.Environment
	URL string `json:"url,omitempty"`
}

// listEnvironmentsP1 is listEnvironments plus `url` (the first generated hostname) for
// previews.
func (s *server) listEnvironmentsP1(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	envs, err := os.Environments(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var svcs []core.Service
	out := make([]envView, 0, len(envs))
	for _, e := range envs {
		v := envView{Environment: e}
		if e.Kind == core.EnvPreview && e.Status != core.EnvDeleted {
			if svcs == nil {
				if svcs, err = os.Services(ctx, p.ID); err != nil {
					s.writeError(w, r, err)
					return
				}
			}
			for _, sv := range svcs {
				ds, err := os.Domains(ctx, sv.ID, e.ID)
				if err != nil {
					s.writeError(w, r, err)
					return
				}
				for _, d := range ds {
					if d.Generated {
						v.URL = "https://" + d.Hostname
						break
					}
				}
				if v.URL != "" {
					break
				}
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, items(out))
}
