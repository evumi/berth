package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ghoidc"
	"github.com/evumi/berth/internal/panel/machinetokens"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/releasepolicy"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	maxDeployTrustsPerService = 10
	deployGrantTTL            = 15 * time.Minute
	deployGrantIPLimit        = 60
	// deployGrantAudience differs from the build callback's "berth:<host>", so neither kind of
	// GitHub token is accepted in the other's place.
	deployGrantAudience = "berth-deploy:"
)

// GitHubOIDC verifies a GitHub Actions job token (*ghoidc.Verifier).
type GitHubOIDC interface {
	Verify(ctx context.Context, rawToken, audience string) (*ghoidc.Claims, error)
}

// deployGrantEvents are the workflow events that only run code already in the repository.
// Pull request events never deploy (rule 7). workflow_run is missing on purpose: its token
// names the default branch even when a fork's pull request started the chain.
var deployGrantEvents = []string{"push", "workflow_dispatch", "release", "schedule", "repository_dispatch"}

// grantRoutes is everything a bdg_ deploy grant can call; grantOrg pins the service and
// environment behind these routes.
var grantRoutes = map[string]bool{
	"GET /orgs/{org}/services/{service}":                 true,
	"GET /orgs/{org}/services/{service}/domains":         true,
	"GET /orgs/{org}/services/{service}/deployments":     true,
	"POST /orgs/{org}/services/{service}/deployments":    true,
	"POST /orgs/{org}/services/{service}/static-upload":  true,
	"GET /orgs/{org}/deployments/{deployment}":           true,
	"GET /orgs/{org}/deployments/{deployment}/stream":    true,
	"GET /orgs/{org}/deployments/{deployment}/build-log": true,
	"POST /orgs/{org}/deployments/{deployment}/cancel":   true,
	"POST /orgs/{org}/deployments/{deployment}/rollback": true,
}

// grantOrg limits a deploy grant to its service and environment; everything else is not found.
type grantOrg struct {
	store.OrgStore
	target auth.DeployTarget
}

func (o grantOrg) Service(ctx context.Context, id string) (*core.Service, error) {
	if id != o.target.ServiceID {
		return nil, fmt.Errorf("service %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.Service(ctx, id)
}

func (o grantOrg) Environment(ctx context.Context, id string) (*core.Environment, error) {
	if id != o.target.EnvironmentID {
		return nil, fmt.Errorf("environment %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.Environment(ctx, id)
}

func (o grantOrg) Deployment(ctx context.Context, id string) (*core.Deployment, error) {
	d, err := o.OrgStore.Deployment(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.ServiceID != o.target.ServiceID || d.EnvironmentID != o.target.EnvironmentID {
		return nil, fmt.Errorf("deployment %s: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (o grantOrg) BuildLog(ctx context.Context, id string) ([]byte, error) {
	if _, err := o.Deployment(ctx, id); err != nil {
		return nil, err
	}
	return o.OrgStore.BuildLog(ctx, id)
}

func (o grantOrg) DeploymentPage(ctx context.Context, serviceID string, f store.DeploymentFilter) ([]core.Deployment, error) {
	f.EnvironmentID = o.target.EnvironmentID
	return o.OrgStore.DeploymentPage(ctx, serviceID, f)
}

func (o grantOrg) Domains(ctx context.Context, serviceID, envID string) ([]core.Domain, error) {
	if serviceID != o.target.ServiceID {
		return nil, fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	return o.OrgStore.Domains(ctx, serviceID, o.target.EnvironmentID)
}

type deployTrustView struct {
	ID                string     `json:"id"`
	ServiceID         string     `json:"service_id"`
	EnvironmentID     string     `json:"environment_id"`
	RepositoryID      string     `json:"repository_id"`
	RepositoryOwnerID string     `json:"repository_owner_id,omitempty"`
	Repository        string     `json:"repository,omitempty"`
	Ref               string     `json:"ref,omitempty"`
	GitHubEnvironment string     `json:"github_environment,omitempty"`
	CreatedBy         string     `json:"created_by"`
	CreatedAt         time.Time  `json:"created_at"`
	LastUsedAt        *time.Time `json:"last_used_at"`
}

func toDeployTrustView(t *store.DeployTrust) deployTrustView {
	return deployTrustView{ID: t.ID, ServiceID: t.ServiceID, EnvironmentID: t.EnvironmentID, RepositoryID: t.RepositoryID,
		RepositoryOwnerID: t.RepositoryOwnerID, Repository: t.Repository, Ref: t.Ref, GitHubEnvironment: t.GitHubEnvironment,
		CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt, LastUsedAt: optTime(t.LastUsedAt)}
}

func (s *server) deployTrustRoutes(r chi.Router) {
	p := "/services/{service}/deploy-trusts"
	r.Get(p, s.listDeployTrusts)
	r.With(s.requireArch).Post(p, s.createDeployTrust)
	r.With(s.requireArch).Delete(p+"/{trust}", s.deleteDeployTrust)
}

func (s *server) listDeployTrusts(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ts, err := os.DeployTrusts(r.Context(), svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]deployTrustView, 0, len(ts))
	for i := range ts {
		out = append(out, toDeployTrustView(&ts[i]))
	}
	writeJSON(w, http.StatusOK, items(out))
}

var (
	githubIDRe   = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	githubRepoRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)
	githubRefRe  = regexp.MustCompile(`^refs/(heads|tags)/[^\s*?\[\\^~:]{1,200}$`)
)

type createDeployTrustReq struct {
	EnvironmentID     string `json:"environment_id"`
	RepositoryID      string `json:"repository_id"`
	RepositoryOwnerID string `json:"repository_owner_id"`
	Repository        string `json:"repository"`
	Ref               string `json:"ref"`
	GitHubEnvironment string `json:"github_environment"`
}

func (q *createDeployTrustReq) validate() error {
	switch {
	case !githubIDRe.MatchString(q.RepositoryID):
		return invalid("repository_id", "repository_id is GitHub's numeric repository id (gh api repos/OWNER/NAME --jq .id)")
	case q.RepositoryOwnerID != "" && !githubIDRe.MatchString(q.RepositoryOwnerID):
		return invalid("repository_owner_id", "repository_owner_id is GitHub's numeric account id")
	case q.Repository != "" && !githubRepoRe.MatchString(q.Repository):
		return invalid("repository", "repository must be OWNER/NAME")
	case q.Ref == "" && q.GitHubEnvironment == "":
		return invalid("ref", "set ref, github_environment or both; otherwise any branch could deploy")
	case q.Ref != "" && !githubRefRe.MatchString(q.Ref):
		return invalid("ref", "ref must be one full ref without wildcards, for example refs/heads/main")
	case utf8.RuneCountInString(q.GitHubEnvironment) > 255 || strings.ContainsFunc(q.GitHubEnvironment, unicode.IsControl):
		return invalid("github_environment", "github_environment must be at most 255 characters on one line")
	}
	return nil
}

func (s *server) createDeployTrust(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	// A trust hands out the right to deploy, so its maker needs that right too.
	if err := s.bearerNeeds(r, oauth.ScopeDeploy); err != nil {
		s.writeError(w, r, err)
		return
	}
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if svc.Deleting {
		s.writeError(w, r, conflict("service is being deleted"))
		return
	}
	if !releasepolicy.Applies(svc) {
		s.writeError(w, r, invalid("service", "deploy trusts are for application services, not databases or platform services"))
		return
	}
	// As for deploy hooks: nobody hands a workflow a right the release policy denies them.
	pol, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if pol != nil && !releasepolicy.CanDeploy(pol, s.effectiveRole(r, svc.ProjectID)) {
		s.writeError(w, r, forbidden(releasepolicy.DeployDenyMessage(pol)))
		return
	}
	var req createDeployTrustReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.RepositoryID == "" && svc.Source.GitHubRepoID != 0 {
		req.RepositoryID = strconv.FormatInt(svc.Source.GitHubRepoID, 10)
		if u, err := url.Parse(svc.Source.RepoURL); err == nil && req.Repository == "" {
			req.Repository = strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
		}
	}
	if err := req.validate(); err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.envForService(ctx, os, svc, req.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if env.Kind != core.EnvProduction {
		s.writeError(w, r, invalid("environment_id", "deploy trusts can only target the production environment"))
		return
	}
	t := &store.DeployTrust{ServiceID: svc.ID, EnvironmentID: env.ID, RepositoryID: req.RepositoryID, RepositoryOwnerID: req.RepositoryOwnerID,
		Repository: req.Repository, Ref: req.Ref, GitHubEnvironment: req.GitHubEnvironment, CreatedBy: s.user(r).ID, CreatedAt: s.now()}
	if err := os.CreateDeployTrust(ctx, t, maxDeployTrustsPerService); err != nil {
		switch {
		case errors.Is(err, core.ErrQuotaExceeded):
			err = quota("at most 10 deploy trusts per service")
		case errors.Is(err, core.ErrConflict):
			err = conflict("this service already trusts that repository, ref and environment")
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "deploy_trust.create", "service:"+svc.ID, trustMeta(t))
	writeJSON(w, http.StatusCreated, toDeployTrustView(t))
}

func trustMeta(t *store.DeployTrust) map[string]any {
	return map[string]any{"id": t.ID, "environment_id": t.EnvironmentID, "repository_id": t.RepositoryID, "repository": t.Repository,
		"ref": t.Ref, "github_environment": t.GitHubEnvironment}
}

func (s *server) deleteDeployTrust(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	t, err := os.DeployTrust(ctx, chi.URLParam(r, "trust"))
	if err == nil && t.ServiceID != svc.ID {
		err = notFound("deploy trust")
	}
	if err == nil {
		err = os.DeleteDeployTrust(ctx, t.ID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "deploy_trust.delete", "service:"+svc.ID, trustMeta(t))
	noContent(w)
}

// trustMatches reports whether a verified job token satisfies t.
func trustMatches(t *store.DeployTrust, c *ghoidc.Claims) bool {
	return t.RepositoryID == c.RepositoryID &&
		(t.RepositoryOwnerID == "" || t.RepositoryOwnerID == c.RepositoryOwnerID) &&
		(t.Ref != "" || t.GitHubEnvironment != "") &&
		(t.Ref == "" || t.Ref == c.Ref) &&
		(t.GitHubEnvironment == "" || t.GitHubEnvironment == c.Environment)
}

// grantAudience is the audience this request's token must carry: the panel address the job
// called, when it is one of the panel's own https origins, or the main one. "" without https.
func (s *server) grantAudience(r *http.Request) string {
	aud := ""
	for _, o := range append([]string{s.panelOrigin()}, s.panelOrigins()...) {
		u, err := url.Parse(o)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			continue
		}
		if strings.EqualFold(u.Host, r.Host) {
			return deployGrantAudience + strings.ToLower(u.Host)
		}
		if aud == "" {
			aud = deployGrantAudience + strings.ToLower(u.Host)
		}
	}
	return aud
}

// exchangeGitHubDeployGrant handles POST /api/v1/deploy-grants/github: a GitHub Actions job
// token in, a 15-minute deploy grant out. Anyone with a GitHub account can present a valid job
// token, so an unknown service and a trust that does not match look the same.
func (s *server) exchangeGitHubDeployGrant(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	if !s.deployGrantIPs.Allow("ip:" + s.limiter.Client(r)) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many deploy grant requests; try again later"})
		return
	}
	aud := s.grantAudience(r)
	if s.d.GitHubOIDC == nil || aud == "" {
		s.writeError(w, r, unavailable("signing in with GitHub Actions (the panel needs a public https address)"))
		return
	}
	var req struct {
		OrgID         string `json:"org_id"`
		ServiceID     string `json:"service_id"`
		EnvironmentID string `json:"environment_id"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	unauthorized := func(msg string) {
		s.writeError(w, r, &Error{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: msg})
	}
	scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		unauthorized("send the GitHub Actions OIDC token as a bearer token")
		return
	}
	claims, err := s.d.GitHubOIDC.Verify(ctx, strings.TrimSpace(raw), aud)
	if err != nil {
		s.log.InfoContext(ctx, "deploy grant refused", "err", err)
		unauthorized("the GitHub token is not valid for this panel; its audience must be " + aud)
		return
	}
	if !slices.Contains(deployGrantEvents, claims.EventName) {
		s.writeError(w, r, forbidden("deploy grants are not issued for this workflow event"))
		return
	}
	denied := forbidden("no deploy trust on this service matches this workflow")
	if req.OrgID == "" || req.ServiceID == "" || req.EnvironmentID == "" {
		s.writeError(w, r, denied)
		return
	}
	os := s.d.Store.Org(req.OrgID)
	trusts, err := os.DeployTrusts(ctx, req.ServiceID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	i := slices.IndexFunc(trusts, func(t store.DeployTrust) bool {
		return t.EnvironmentID == req.EnvironmentID && trustMatches(&t, claims)
	})
	if i < 0 {
		s.writeError(w, r, denied)
		return
	}
	t := &trusts[i]
	secret, hash := machinetokens.NewGrantSecret()
	now := s.now()
	g := &store.DeployGrant{TrustID: t.ID, Hash: hash, CreatedAt: now, ExpiresAt: now.Add(deployGrantTTL)}
	// Remembered past the verifier's clock skew, so the token cannot return once forgotten.
	err = os.CreateDeployGrant(ctx, g, claims.ID, claims.Expiry.Time().Add(5*time.Minute))
	switch {
	case errors.Is(err, core.ErrConflict):
		unauthorized("this GitHub token was already used; request a new one")
		return
	case errors.Is(err, core.ErrNotFound): // the trust was deleted meanwhile
		s.writeError(w, r, denied)
		return
	case err != nil:
		s.writeError(w, r, err)
		return
	}
	s.auditAs(r, os, "trust:"+t.ID, "deploy_grant.create", "service:"+t.ServiceID, map[string]any{
		"id": g.ID, "trust_id": t.ID, "repository": claims.Repository, "repository_id": claims.RepositoryID, "ref": claims.Ref,
		"sha": claims.SHA, "github_environment": claims.Environment, "event": claims.EventName, "actor": claims.Actor,
		"run_id": claims.RunID, "run_attempt": claims.RunAttempt, "workflow_ref": claims.WorkflowRef,
	})
	writeJSON(w, http.StatusCreated, map[string]any{"token": secret, "expires_in": int(deployGrantTTL.Seconds())})
}
