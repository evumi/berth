package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/store"
)

// P1 GitHub App and preview routes (docs/API.md "GitHub", "Previews").

// GitHubApp is what the API needs from internal/panel/github (*github.App).
type GitHubApp interface {
	Configured() bool
	OAuthReady() bool
	Slug() string
	WebURL() string
	BeginInstall(orgID, userID string, session []byte, returnTo string) (string, error)
	PeekInstallState(state, userID string, session []byte) (orgID, returnTo string, ok bool)
	Setup(ctx context.Context, st store.Store, state, userID string, session []byte, installationID int64, callbackURL string, can github.Authorizer) (*github.SetupResult, error)
	CompleteOAuth(ctx context.Context, st store.Store, state, code, userID string, session []byte, callbackURL string, can github.Authorizer) (*github.SetupResult, error)
	Repos(ctx context.Context, os store.OrgStore) ([]github.Repo, error)
	FindRepo(ctx context.Context, os store.OrgStore, repoID int64) (*github.Repo, error)
	InstallationViews(ctx context.Context, os store.OrgStore) ([]github.InstallationView, error)
	Unlink(ctx context.Context, os store.OrgStore, installationID int64) error
}

// GitHubSettings is the panel's GitHub App configuration (*github.Settings).
type GitHubSettings interface {
	Status(base string) github.Status
	BeginManifest(base string, req github.ManifestRequest, userID string, session []byte, returnOrg string) (*github.ManifestStart, error)
	ManifestForm(state, userID string, session []byte) (*github.ManifestStart, bool)
	CompleteManifest(ctx context.Context, base, code, state, userID string, session []byte, can func(context.Context) error) (org, returnTo string, err error)
	Remove(ctx context.Context) error
	UpdateURLs(ctx context.Context, base string, confirmManual bool) error
}

// Previews is what the API needs from internal/panel/previews (*previews.Manager).
type Previews interface {
	Approve(ctx context.Context, orgID, envID, userID, headSHA string) (*core.Environment, error)
	Wake(ctx context.Context, orgID, envID string) (*core.Environment, error)
	// CloseConnection tears down the previews of a removed GitLab or Gitea connection.
	CloseConnection(ctx context.Context, orgID, connectionID string) (int, error)
	// PinDeployment names the commit (or image) a manual deployment into a preview runs.
	PinDeployment(ctx context.Context, os store.OrgStore, env *core.Environment, svc *core.Service, d *core.Deployment) (string, error)
}

func (s *server) githubReady() bool { return s.d.GitHub != nil && s.d.GitHub.Configured() }

// githubErr maps GitHub and preview errors to safe API errors.
func githubErr(err error) error {
	var fe *github.FieldError
	switch {
	case errors.As(err, &fe):
		return invalid(fe.Field, fe.Message)
	case errors.Is(err, github.ErrNotConfigured):
		return unavailable("the GitHub App")
	case errors.Is(err, github.ErrState):
		return invalid("state", github.ErrState.Error())
	case errors.Is(err, github.ErrFromFlags), errors.Is(err, github.ErrAlreadyConfigured):
		return conflict(err.Error())
	case errors.Is(err, github.ErrNotAccessible):
		return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: github.ErrNotAccessible.Error()}
	case errors.Is(err, previews.ErrState), errors.Is(err, previews.ErrNoApprovedCommit):
		return conflict(err.Error())
	case errors.Is(err, github.ErrInstallationUnavailable):
		// Never says whether another org holds it.
		return conflict("cannot connect this installation")
	}
	// Any other conflict (a deployment or domain race on approve or wake) keeps the generic
	// message of mapError.
	if ae, ok := errors.AsType[*github.APIError](err); ok {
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

var hostRe = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}(:[0-9]{1,5})?$|^\[[0-9A-Fa-f:.]{2,45}\](:[0-9]{1,5})?$`)

// githubBase is the panel URL GitHub sends browsers and webhooks to: the public panel URL
// (panel domain or --panel-url), else the address this browser reached the panel at.
func (s *server) githubBase(r *http.Request) string {
	if s.d.PanelURL != nil {
		if u := strings.TrimRight(s.d.PanelURL.Public(), "/"); u != "" {
			return u
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if !hostRe.MatchString(r.Host) {
		return scheme + "://localhost"
	}
	return scheme + "://" + r.Host
}

// githubApp: GET /github/app, for every signed-in user: is the integration available, and may
// the caller create the app.
func (s *server) githubApp(w http.ResponseWriter, r *http.Request) {
	admin := s.isPlatformAdmin(r.Context(), s.user(r).ID)
	out := map[string]any{"configured": s.githubReady(), "slug": "", "html_url": "", "source": "none", "oauth": false,
		"platform_admin": admin, "can_create": false}
	if s.d.GitHub != nil && s.githubReady() {
		out["slug"] = s.d.GitHub.Slug()
		out["html_url"] = s.d.GitHub.WebURL() + "/apps/" + url.PathEscape(s.d.GitHub.Slug())
		out["oauth"] = s.d.GitHub.OAuthReady()
	}
	if s.d.GitHubSettings != nil {
		st := s.d.GitHubSettings.Status(s.githubBase(r))
		out["source"] = st.Source
		out["can_create"] = admin && st.Source == "none" && !st.Configured
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- connect an org (installation flow) ----

type connectReq struct {
	ReturnTo string `json:"return_to"`
}

// connectGitHub: POST /orgs/{org}/github/connect (member) → {url}: the app's install page on
// GitHub with a single-use state bound to the caller, their session and the org.
func (s *server) connectGitHub(w http.ResponseWriter, r *http.Request) {
	if !s.githubReady() {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	var req connectReq
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	os := s.org(r)
	u, err := s.d.GitHub.BeginInstall(os.OrgID(), s.user(r).ID, auth.SessionHashFrom(r.Context()), req.ReturnTo)
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": u})
}

// canConnect re-checks, at each step of a flow, that the user may connect GitHub in orgID.
func (s *server) canConnect(r *http.Request) github.Authorizer {
	return func(ctx context.Context, orgID string) error {
		m, err := s.d.Store.System().Membership(ctx, orgID, s.user(r).ID)
		if err != nil {
			return notFound("org")
		}
		if !m.Role.Can(core.RoleMember) || core.NormalizeAccessScope(m.AccessScope) != core.ScopeAllProjects {
			return forbidden("connecting GitHub needs an organization-wide engineer or owner role")
		}
		return nil
	}
}

// browserUser is the signed-in user of a browser redirect from GitHub; without one the
// browser goes to the sign-in page (the flow then has to be started again: its state is bound
// to the session that started it).
func (s *server) browserUser(w http.ResponseWriter, r *http.Request) bool {
	if s.user(r) == nil {
		http.Redirect(w, r, "/login?github=session", http.StatusSeeOther)
		return false
	}
	return true
}

// reasonOf is the short code a redirect carries for a failure (the page explains it).
func reasonOf(err error) string {
	switch {
	case errors.Is(err, github.ErrNotAccessible):
		return "not_accessible"
	case errors.Is(err, github.ErrInstallationUnavailable):
		return "conflict"
	}
	if e, ok := githubErr(err).(*Error); ok {
		return e.Code
	}
	if errors.Is(err, core.ErrNotFound) {
		return "not_found"
	}
	if errors.Is(err, core.ErrInvalid) {
		return "invalid"
	}
	return "internal"
}

func withQuery(path string, kv ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + q.Encode()
}

// githubSetup is the GitHub App's Setup URL (GET /api/v1/github/setup): GitHub redirects the
// browser here after an install with installation_id, setup_action and the state. It checks the
// installation and sends the browser through GitHub's user authorization (or connects it
// directly for an app without OAuth credentials).
func (s *server) githubSetup(w http.ResponseWriter, r *http.Request) {
	if !s.browserUser(w, r) {
		return
	}
	if s.d.GitHub == nil {
		http.Redirect(w, r, withQuery("/", "github", "error", "reason", "unavailable"), http.StatusSeeOther)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	sess := auth.SessionHashFrom(r.Context())
	org, ret, ok := s.d.GitHub.PeekInstallState(state, s.user(r).ID, sess)
	if !ok {
		s.setupWithoutState(w, r)
		return
	}
	if q.Get("setup_action") == "request" {
		// An organization member asked its owners to approve the installation: nothing to
		// connect yet. The state stays usable until it expires.
		http.Redirect(w, r, withQuery(ret, "github", "requested"), http.StatusSeeOther)
		return
	}
	id, _ := strconv.ParseInt(q.Get("installation_id"), 10, 64)
	res, err := s.d.GitHub.Setup(r.Context(), s.d.Store, state, s.user(r).ID, sess, id, s.githubBase(r)+github.OAuthCallbackPath, s.canConnect(r))
	s.finishConnect(w, r, org, ret, id, res, err)
}

// setupWithoutState handles a Setup URL visit Berth did not start (the installation was
// changed on GitHub, or the state expired): an installation already connected to one of the
// caller's orgs goes back to that org; anything else is an error page.
func (s *server) setupWithoutState(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	if id > 0 && s.d.GitHub != nil {
		if inst, err := s.d.Store.System().InstallationByGitHubID(r.Context(), id); err == nil {
			if m, err := s.d.Store.System().Membership(r.Context(), inst.OrgID, s.user(r).ID); err == nil && m.Role.Can(core.RoleViewer) {
				http.Redirect(w, r, withQuery("/o/"+url.PathEscape(inst.OrgID)+"/settings/git", "github", "updated"), http.StatusSeeOther)
				return
			}
		}
	}
	http.Redirect(w, r, withQuery("/", "github", "error", "reason", "invalid"), http.StatusSeeOther)
}

// githubOAuthCallback is the app's OAuth callback (GET /api/v1/github/oauth/callback): the
// user authorized the app; the installation is connected if this GitHub user can access it.
func (s *server) githubOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if !s.browserUser(w, r) {
		return
	}
	if s.d.GitHub == nil {
		http.Redirect(w, r, withQuery("/", "github", "error", "reason", "unavailable"), http.StatusSeeOther)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	sess := auth.SessionHashFrom(r.Context())
	org, ret, ok := s.d.GitHub.PeekInstallState(state, s.user(r).ID, sess)
	if !ok {
		http.Redirect(w, r, withQuery("/", "github", "error", "reason", "invalid"), http.StatusSeeOther)
		return
	}
	if q.Get("error") != "" {
		// The user cancelled on GitHub (error=access_denied); the state expires on its own.
		http.Redirect(w, r, withQuery(ret, "github", "error", "reason", "denied"), http.StatusSeeOther)
		return
	}
	res, err := s.d.GitHub.CompleteOAuth(r.Context(), s.d.Store, state, q.Get("code"), s.user(r).ID, sess, s.githubBase(r)+github.OAuthCallbackPath, s.canConnect(r))
	s.finishConnect(w, r, org, ret, 0, res, err)
}

func (s *server) finishConnect(w http.ResponseWriter, r *http.Request, org, ret string, id int64, res *github.SetupResult, err error) {
	if err != nil {
		s.log.WarnContext(r.Context(), "connect GitHub installation", "org", org, "installation", id, "err", err)
		http.Redirect(w, r, withQuery(ret, "github", "error", "reason", reasonOf(err)), http.StatusSeeOther)
		return
	}
	if res.AuthorizeURL != "" {
		http.Redirect(w, r, res.AuthorizeURL, http.StatusSeeOther)
		return
	}
	inst := res.Installation
	s.audit(r, s.d.Store.Org(res.OrgID), "github.connect", "github_installation:"+inst.ID, map[string]any{"installation_id": inst.InstallationID, "account": inst.AccountLogin})
	http.Redirect(w, r, withQuery(res.ReturnTo, "github", "connected"), http.StatusSeeOther)
}

// listInstallations: GET /orgs/{org}/github/installations.
func (s *server) listInstallations(w http.ResponseWriter, r *http.Request) {
	if s.d.GitHub == nil {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	v, err := s.d.GitHub.InstallationViews(r.Context(), s.org(r))
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	writeJSON(w, http.StatusOK, items(v))
}

// unlinkInstallation: DELETE /orgs/{org}/github/installations/{installation} (owner). The app
// stays installed on GitHub; the org's services of its repositories are disconnected.
func (s *server) unlinkInstallation(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "installation"), 10, 64)
	if err != nil || id <= 0 {
		s.writeError(w, r, notFound("installation"))
		return
	}
	os := s.org(r)
	// Load first: an installation of another org is "not found" whatever else is configured.
	insts, err := os.Installations(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	found := false
	for _, in := range insts {
		found = found || in.InstallationID == id
	}
	if !found {
		s.writeError(w, r, notFound("installation"))
		return
	}
	if s.d.GitHub == nil {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	if err := s.d.GitHub.Unlink(r.Context(), os, id); err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	s.audit(r, os, "github.disconnect", "github_installation:"+strconv.FormatInt(id, 10), map[string]any{"installation_id": id})
	w.WriteHeader(http.StatusNoContent)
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

// ---- create the app (platform admins) ----

func (s *server) ghSettings(w http.ResponseWriter, r *http.Request) bool {
	if s.d.GitHubSettings == nil || s.d.GitHub == nil {
		s.writeError(w, r, unavailable("GitHub App settings"))
		return false
	}
	return true
}

func (s *server) getGitHubAppSettings(w http.ResponseWriter, r *http.Request) {
	if !s.ghSettings(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.d.GitHubSettings.Status(s.githubBase(r)))
}

type manifestReq struct {
	github.ManifestRequest
	// Org is the Berth org whose settings the browser returns to.
	Org string `json:"org"`
}

var orgIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// startGitHubManifest: POST /platform/github-app/manifest → the form the browser posts to
// GitHub to create the app.
func (s *server) startGitHubManifest(w http.ResponseWriter, r *http.Request) {
	if !s.ghSettings(w, r) {
		return
	}
	var req manifestReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Org != "" {
		if !orgIDRe.MatchString(req.Org) {
			s.writeError(w, r, invalid("org", "unknown org"))
			return
		}
		if _, err := s.d.Store.System().Membership(r.Context(), req.Org, s.user(r).ID); err != nil {
			s.writeError(w, r, invalid("org", "unknown org"))
			return
		}
	}
	start, err := s.d.GitHubSettings.BeginManifest(s.githubBase(r), req.ManifestRequest, s.user(r).ID, auth.SessionHashFrom(r.Context()), req.Org)
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	writeJSON(w, http.StatusOK, start)
}

// githubManifestForm (GET /api/v1/github/manifest/form?state=): a page that posts the manifest
// to GitHub. It has its own CSP: scripts only with this response's nonce, forms only to the
// GitHub origin the form names. Without JavaScript the button does the same.
func (s *server) githubManifestForm(w http.ResponseWriter, r *http.Request) {
	if !s.browserUser(w, r) {
		return
	}
	if s.d.GitHubSettings == nil || !s.isPlatformAdmin(r.Context(), s.user(r).ID) {
		http.Redirect(w, r, withQuery("/", "github_app", "error", "reason", "forbidden"), http.StatusSeeOther)
		return
	}
	f, ok := s.d.GitHubSettings.ManifestForm(r.URL.Query().Get("state"), s.user(r).ID, auth.SessionHashFrom(r.Context()))
	au, err := url.Parse("")
	if ok {
		au, err = url.Parse(f.ActionURL)
	}
	if !ok || err != nil || (au.Scheme != "https" && au.Scheme != "http") || au.Host == "" {
		http.Redirect(w, r, withQuery("/", "github_app", "error", "reason", "invalid"), http.StatusSeeOther)
		return
	}
	nonce, _ := auth.NewToken()
	nonce = strings.TrimRight(strings.NewReplacer("+", "", "/", "", "-", "", "_", "").Replace(nonce), "=")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+
		"'; form-action "+au.Scheme+"://"+au.Host+"; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>GitHub</title>
<style nonce="`+nonce+`">body{font:15px system-ui,sans-serif;display:grid;place-items:center;min-height:90vh;margin:0;color:#222;background:#fafafa}@media(prefers-color-scheme:dark){body{background:#111;color:#eee}}button{font:inherit;padding:8px 16px;border-radius:999px;border:1px solid #888;background:transparent;color:inherit;cursor:pointer}</style>
</head><body><form id="f" method="post" action="`+html.EscapeString(f.ActionURL)+`"><input type="hidden" name="manifest" value="`+html.EscapeString(string(f.Manifest))+`">
<p>正在前往 GitHub 创建 App… / Opening GitHub to create the app…</p><p><button type="submit">继续 / Continue</button></p></form>
<script nonce="`+nonce+`">document.getElementById('f').submit()</script></body></html>`)
}

// githubManifestCallback (GET /api/v1/github/manifest/callback): GitHub created the app and
// sends the browser back with a code, which becomes the app's credentials.
func (s *server) githubManifestCallback(w http.ResponseWriter, r *http.Request) {
	if !s.browserUser(w, r) {
		return
	}
	q := r.URL.Query()
	if s.d.GitHubSettings == nil {
		http.Redirect(w, r, withQuery("/", "github_app", "error", "reason", "unavailable"), http.StatusSeeOther)
		return
	}
	isAdmin := func(ctx context.Context) error {
		if !s.isPlatformAdmin(ctx, s.user(r).ID) {
			return forbidden("platform admin only")
		}
		return nil
	}
	org, returnTo, err := s.d.GitHubSettings.CompleteManifest(r.Context(), s.githubBase(r), q.Get("code"), q.Get("state"), s.user(r).ID, auth.SessionHashFrom(r.Context()), isAdmin)
	dest := "/"
	if org != "" {
		dest = "/o/" + url.PathEscape(org) + "/settings/git"
	}
	if returnTo != "" {
		dest = returnTo // validated by github.SafeReturn when the flow began
	}
	if err != nil {
		s.log.WarnContext(r.Context(), "create the GitHub App", "err", err)
		http.Redirect(w, r, withQuery(dest, "github_app", "error", "reason", reasonOf(err)), http.StatusSeeOther)
		return
	}
	st := s.d.GitHubSettings.Status(s.githubBase(r))
	s.auditPlatform(r, "platform.github_app.create", map[string]any{"app_id": st.AppID, "slug": st.Slug, "owner": st.Owner})
	http.Redirect(w, r, withQuery(dest, "github_app", "created"), http.StatusSeeOther)
}

type githubURLsReq struct {
	ConfirmManual bool `json:"confirm_manual"`
}

// updateGitHubAppURLs: POST /platform/github-app/urls: point the webhook at the current panel
// URL (through GitHub's API) and, with confirm_manual, record that the Setup and Callback URLs
// were changed on GitHub by hand.
func (s *server) updateGitHubAppURLs(w http.ResponseWriter, r *http.Request) {
	if !s.ghSettings(w, r) {
		return
	}
	var req githubURLsReq
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	base := s.githubBase(r)
	if err := s.d.GitHubSettings.UpdateURLs(r.Context(), base, req.ConfirmManual); err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	s.auditPlatform(r, "platform.github_app.urls", map[string]any{"webhook_url": base + github.WebhookPath, "confirm_manual": req.ConfirmManual})
	writeJSON(w, http.StatusOK, s.d.GitHubSettings.Status(base))
}

// deleteGitHubApp: DELETE /platform/github-app: forget the app created from the UI. It is not
// deleted on GitHub.
func (s *server) deleteGitHubApp(w http.ResponseWriter, r *http.Request) {
	if !s.ghSettings(w, r) {
		return
	}
	st := s.d.GitHubSettings.Status(s.githubBase(r))
	if err := s.d.GitHubSettings.Remove(r.Context()); err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	s.auditPlatform(r, "platform.github_app.delete", map[string]any{"app_id": st.AppID, "slug": st.Slug})
	w.WriteHeader(http.StatusNoContent)
}

// checkGitHubRepo is the service-create hook for source.github_repo_id: the repository must be
// reachable through one of the org's installations (checked against GitHub), and then the
// clone URL (and default branch) come from GitHub, not from the client.
func (s *server) checkGitHubRepo(ctx context.Context, os store.OrgStore, svc *core.Service) error {
	id := svc.Source.GitHubRepoID
	if id == 0 {
		return nil
	}
	if svc.Source.Type != core.SourceGit && !svc.Source.WorkerApp() {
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
	env, err := s.org(r).Environment(r.Context(), chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Previews == nil {
		s.approveEnvironment(w, r)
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
	env, err = s.d.Previews.Approve(r.Context(), os.OrgID(), chi.URLParam(r, "env"), s.user(r).ID, req.HeadSHA)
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
	env, err := os.Environment(r.Context(), chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Previews == nil {
		s.writeError(w, r, unavailable("previews"))
		return
	}
	env, err = s.d.Previews.Wake(r.Context(), os.OrgID(), chi.URLParam(r, "env"))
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
	maps.Copy(w.Header(), b.header)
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
	var firstGen map[[2]string]string
	out := make([]envView, 0, len(envs))
	for _, e := range envs {
		v := envView{Environment: e}
		if e.Kind == core.EnvPreview && !e.CapabilityScope && e.Status != core.EnvDeleted {
			if svcs == nil {
				if svcs, err = os.Services(ctx, p.ID); err != nil {
					s.writeError(w, r, err)
					return
				}
				pds, err := os.ProjectDomains(ctx, p.ID)
				if err != nil {
					s.writeError(w, r, err)
					return
				}
				firstGen = make(map[[2]string]string, len(pds))
				for _, d := range pds {
					if !d.Generated {
						continue
					}
					k := [2]string{d.ServiceID, d.EnvironmentID}
					if _, exists := firstGen[k]; !exists {
						firstGen[k] = d.Hostname
					}
				}
			}
			for _, sv := range svcs {
				if host, ok := firstGen[[2]string{sv.ID, e.ID}]; ok {
					v.URL = "https://" + host
					break
				}
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, items(out))
}
