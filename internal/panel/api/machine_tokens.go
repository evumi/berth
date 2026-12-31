package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/machinetokens"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	maxMachineTokensPerOrg = 50
	minMachineTokenDays    = 1
	maxMachineTokenDays    = 365
	maxMachineTokenCIDRs   = 50
)

type machineTokenView struct {
	ID             string     `json:"id"`
	OrgID          string     `json:"org_id"`
	ProjectID      string     `json:"project_id"`
	ProjectName    string     `json:"project_name,omitempty"`
	Name           string     `json:"name"`
	Role           core.Role  `json:"role"`
	Scopes         []string   `json:"scopes"`
	AllowCIDRs     []string   `json:"allow_cidrs"`
	TokenLast4     string     `json:"token_last4"`
	ExpiresAt      time.Time  `json:"expires_at"`
	CreatedBy      string     `json:"created_by"`
	CreatedByEmail string     `json:"created_by_email,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
}

func toMachineTokenView(t *store.MachineToken, projNames, emails map[string]string) machineTokenView {
	scopes := slices.Clone(t.Scopes)
	if scopes == nil {
		scopes = []string{}
	}
	cidrs := slices.Clone(t.AllowCIDRs)
	if cidrs == nil {
		cidrs = []string{}
	}
	return machineTokenView{
		ID:             t.ID,
		OrgID:          t.OrgID,
		ProjectID:      t.ProjectID,
		ProjectName:    projNames[t.ProjectID],
		Name:           t.Name,
		Role:           t.Role,
		Scopes:         scopes,
		AllowCIDRs:     cidrs,
		TokenLast4:     t.Last4,
		ExpiresAt:      t.ExpiresAt,
		CreatedBy:      t.CreatedBy,
		CreatedByEmail: emails[t.CreatedBy],
		CreatedAt:      t.CreatedAt,
		LastUsedAt:     optTime(t.LastUsedAt),
		RevokedAt:      optTime(t.RevokedAt),
	}
}

func (s *server) machineTokenRoutes(r chi.Router) {
	owner := s.mw.RequireRole(core.RoleOwner)
	r.With(owner).Get("/machine-tokens", s.listMachineTokens)
	r.With(owner).Post("/machine-tokens", s.createMachineToken)
	r.With(owner).Delete("/machine-tokens/{token}", s.revokeMachineToken)
}

func (s *server) orgLookupMaps(ctx context.Context, os store.OrgStore) (projects, emails map[string]string) {
	projects, emails = map[string]string{}, map[string]string{}
	if ps, err := os.Projects(ctx); err == nil {
		for _, p := range ps {
			projects[p.ID] = p.Name
		}
	}
	if _, us, err := os.Members(ctx); err == nil {
		for _, u := range us {
			emails[u.ID] = u.Email
		}
	}
	return projects, emails
}

func (s *server) listMachineTokens(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	ts, err := os.MachineTokens(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	projNames, emails := s.orgLookupMaps(ctx, os)
	out := make([]machineTokenView, 0, len(ts))
	for i := range ts {
		out = append(out, toMachineTokenView(&ts[i], projNames, emails))
	}
	writeJSON(w, http.StatusOK, items(out))
}

type createMachineTokenReq struct {
	Name          string     `json:"name"`
	ProjectID     string     `json:"project_id"`
	Role          core.Role  `json:"role"`
	Scopes        []string   `json:"scopes"`
	AllowCIDRs    []string   `json:"allow_cidrs"`
	ExpiresInDays int        `json:"expires_in_days"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
}

func (s *server) createMachineToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	var req createMachineTokenReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 64 || strings.ContainsAny(req.Name, "\r\n\t") {
		s.writeError(w, r, invalid("name", "name must be 1 to 64 characters on one line"))
		return
	}
	req.Role = core.NormalizeRole(req.Role)
	if req.Role != core.RoleViewer && req.Role != core.RoleEng && req.Role != core.RoleQA {
		s.writeError(w, r, invalid("role", "machine token role must be viewer, qa, or eng (never owner)"))
		return
	}
	projName := ""
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	if req.ProjectID != "" {
		p, err := os.Project(ctx, req.ProjectID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				s.writeError(w, r, invalid("project_id", "no such project in this organization"))
				return
			}
			s.writeError(w, r, err)
			return
		}
		if p.Deleting {
			s.writeError(w, r, invalid("project_id", "project is being deleted"))
			return
		}
		projName = p.Name
	}

	scopes := make([]string, 0, len(req.Scopes))
	for _, sc := range req.Scopes {
		sc = strings.TrimSpace(sc)
		if !machinetokens.AllowedScope(sc) {
			s.writeError(w, r, invalid("scopes", fmt.Sprintf("scope %q is not allowed on machine tokens", sc)))
			return
		}
		if !slices.Contains(scopes, sc) {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		s.writeError(w, r, invalid("scopes", "at least one allowed scope is required"))
		return
	}
	slices.Sort(scopes)

	if len(req.AllowCIDRs) > maxMachineTokenCIDRs {
		s.writeError(w, r, invalid("allow_cidrs", fmt.Sprintf("at most %d CIDR entries allowed", maxMachineTokenCIDRs)))
		return
	}
	_, cidrs, err := machinetokens.ParseCIDRs(req.AllowCIDRs)
	if err != nil {
		s.writeError(w, r, invalid("allow_cidrs", "allow_cidrs must contain valid CIDR ranges (e.g. 203.0.113.0/24)"))
		return
	}

	now := s.now()
	var expires time.Time
	switch {
	case req.ExpiresInDays != 0:
		if req.ExpiresInDays < minMachineTokenDays || req.ExpiresInDays > maxMachineTokenDays {
			s.writeError(w, r, invalid("expires_in_days", "expires_in_days must be between 1 and 365"))
			return
		}
		expires = now.Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour)
	case req.ExpiresAt != nil && !req.ExpiresAt.IsZero():
		exp := req.ExpiresAt.UTC()
		if exp.Before(now.Add(24*time.Hour)) || exp.After(now.Add(maxMachineTokenDays*24*time.Hour)) {
			s.writeError(w, r, invalid("expires_at", "expires_at must be between 1 and 365 days from now"))
			return
		}
		expires = exp
	default:
		s.writeError(w, r, invalid("expires_in_days", "expiry is required (1 to 365 days)"))
		return
	}

	secret, hash, last4 := machinetokens.NewMachineSecret()
	u := s.user(r)
	t := &store.MachineToken{
		ProjectID:  req.ProjectID,
		Name:       req.Name,
		Role:       req.Role,
		Scopes:     scopes,
		AllowCIDRs: cidrs,
		Hash:       hash,
		Last4:      last4,
		ExpiresAt:  expires,
		CreatedBy:  u.ID,
		CreatedAt:  now,
	}
	if err := os.CreateMachineToken(ctx, t, maxMachineTokensPerOrg); err != nil {
		if errors.Is(err, core.ErrQuotaExceeded) {
			err = quota("at most 50 active machine tokens per organization; revoke one first")
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "machine_token.create", "machine_token:"+t.ID, map[string]any{
		"id":          t.ID,
		"name":        t.Name,
		"project_id":  t.ProjectID,
		"role":        t.Role,
		"scopes":      t.Scopes,
		"allow_cidrs": t.AllowCIDRs,
		"expires_at":  t.ExpiresAt,
	})
	v := toMachineTokenView(t, map[string]string{req.ProjectID: projName}, map[string]string{u.ID: u.Email})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{"token": v, "secret": secret})
}

func (s *server) revokeMachineToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	t, err := os.MachineToken(ctx, chi.URLParam(r, "token"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !t.RevokedAt.IsZero() {
		noContent(w)
		return
	}
	if err := os.RevokeMachineToken(ctx, t.ID, s.now()); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "machine_token.revoke", "machine_token:"+t.ID, map[string]any{
		"id":         t.ID,
		"name":       t.Name,
		"project_id": t.ProjectID,
	})
	noContent(w)
}

// requireProjectScope enforces Bearer.ProjectID when a machine token is scoped to one project.
// Any attempt to access another project, service, environment, or deployment returns 404.
func (s *server) requireProjectScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := auth.BearerFrom(r.Context())
		if b == nil || b.ProjectID == "" {
			next.ServeHTTP(w, r)
			return
		}
		m := auth.MembershipFrom(r.Context())
		if m == nil {
			s.writeError(w, r, notFound("org"))
			return
		}
		rctx := chi.NewRouteContext()
		pattern := s.mux.Find(rctx, r.Method, r.URL.Path)
		if pattern == "" {
			next.ServeHTTP(w, r)
			return
		}
		rel := strings.TrimPrefix(pattern, apiPrefix)
		// Block all org-wide sandbox routes for project-scoped tokens by prefix so newly added
		// sandbox endpoints can never slip past project isolation.
		if rel == "/orgs/{org}/sandboxes" || strings.HasPrefix(rel, "/orgs/{org}/sandboxes/") {
			s.writeError(w, r, forbidden("project-scoped machine tokens cannot access org-wide resources"))
			return
		}
		// Block org-wide reads and mutations for project-scoped tokens so they cannot access
		// or modify resources belonging to other projects in the organization.
		switch r.Method + " " + rel {
		case "POST /orgs/{org}/projects",
			"POST /orgs/{org}/export",
			"POST /orgs/{org}/import",
			"POST /orgs/{org}/github/connect",
			"GET /orgs/{org}/github/installations",
			"GET /orgs/{org}/github/repos",
			"GET /orgs/{org}/git/connections",
			"GET /orgs/{org}/git/connections/{connection}/repos",
			"GET /orgs/{org}/https/",
			"GET /orgs/{org}/feature-flags",
			"GET /orgs/{org}/members",
			"GET /orgs/{org}/notifications",
			"GET /orgs/{org}/backup-target",
			"GET /orgs/{org}/static-storage",
			"PUT /orgs/{org}/static-storage",
			"DELETE /orgs/{org}/static-storage",
			"GET /orgs/{org}/otel-destinations",
			"GET /orgs/{org}/telemetry/archives",
			"POST /orgs/{org}/telemetry/archives/export",
			"POST /orgs/{org}/telemetry/query",
			"POST /orgs/{org}/telemetry/compact",
			"GET /orgs/{org}/release-policy",
			"GET /orgs/{org}/approvals",
			"GET /orgs/{org}/shared-databases",
			"PUT /orgs/{org}/services/{service}/org-share",
			"GET /orgs/{org}/org-variables",
			"GET /orgs/{org}/org-variables/{variable}/affected",
			"POST /orgs/{org}/org-variables",
			"PATCH /orgs/{org}/org-variables/{variable}",
			"DELETE /orgs/{org}/org-variables/{variable}",
			"GET /orgs/{org}/alerts/kinds",
			"GET /orgs/{org}/alerts/rules",
			"GET /orgs/{org}/alerts/incidents",
			"POST /orgs/{org}/alerts/incidents/{incident}/acknowledge",
			"GET /orgs/{org}/alert-silences",
			"POST /orgs/{org}/alert-silences",
			"PATCH /orgs/{org}/alert-silences/{silence}",
			"DELETE /orgs/{org}/alert-silences/{silence}",
			"GET /orgs/{org}/uptime/monitors",
			"GET /orgs/{org}/uptime/monitors/{monitor}",
			"POST /orgs/{org}/uptime/monitors",
			"PATCH /orgs/{org}/uptime/monitors/{monitor}",
			"DELETE /orgs/{org}/uptime/monitors/{monitor}",
			"GET /orgs/{org}/status-pages",
			"GET /orgs/{org}/status-pages/{page}",
			"POST /orgs/{org}/status-pages",
			"PATCH /orgs/{org}/status-pages/{page}",
			"DELETE /orgs/{org}/status-pages/{page}",
			"PUT /orgs/{org}/status-pages/{page}/items",
			"POST /orgs/{org}/status-pages/{page}/incidents",
			"PATCH /orgs/{org}/status-pages/{page}/incidents/{incident}",
			"DELETE /orgs/{org}/status-pages/{page}/incidents/{incident}",
			"POST /orgs/{org}/status-pages/{page}/incidents/{incident}/updates":
			s.writeError(w, r, forbidden("project-scoped machine tokens cannot access org-wide resources"))
			return
		}
		ctx := r.Context()
		os := s.d.Store.Org(m.OrgID)
		pid := b.ProjectID

		if id := rctx.URLParam("project"); id != "" && id != pid {
			s.writeError(w, r, notFound("project"))
			return
		}
		if id := rctx.URLParam("service"); id != "" {
			svc, err := os.Service(ctx, id)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if svc.ProjectID != pid {
				s.writeError(w, r, notFound("service"))
				return
			}
		}
		if id := rctx.URLParam("env"); id != "" {
			env, err := os.Environment(ctx, id)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if env.ProjectID != pid {
				s.writeError(w, r, notFound("environment"))
				return
			}
		}
		if id := rctx.URLParam("deployment"); id != "" {
			dep, err := os.Deployment(ctx, id)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			svc, err := os.Service(ctx, dep.ServiceID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if svc.ProjectID != pid {
				s.writeError(w, r, notFound("deployment"))
				return
			}
		}
		if id := rctx.URLParam("issue"); id != "" {
			if s.d.OTel == nil {
				s.writeError(w, r, unavailable("OpenTelemetry"))
				return
			}
			det, err := s.d.OTel.ErrorDetail(ctx, m.OrgID, id)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			issuePID := det.ProjectID
			if issuePID == "" && det.ServiceID != "" {
				if svc, serr := os.Service(ctx, det.ServiceID); serr == nil {
					issuePID = svc.ProjectID
				}
			}
			if issuePID != pid {
				s.writeError(w, r, notFound("error issue"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// projectOrg wraps OrgStore to constrain lookups and lists to one project for project-scoped tokens.
type projectOrg struct {
	store.OrgStore
	projectID string
}

func (o projectOrg) Project(ctx context.Context, id string) (*core.Project, error) {
	if id != o.projectID {
		return nil, fmt.Errorf("project %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.Project(ctx, id)
}

func (o projectOrg) SetProjectDemoProtected(ctx context.Context, id string, protected bool) error {
	if id != o.projectID {
		return fmt.Errorf("project %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.SetProjectDemoProtected(ctx, id, protected)
}

func (o projectOrg) Projects(ctx context.Context) ([]core.Project, error) {
	p, err := o.OrgStore.Project(ctx, o.projectID)
	if errors.Is(err, core.ErrNotFound) {
		return []core.Project{}, nil
	}
	if err != nil {
		return nil, err
	}
	return []core.Project{*p}, nil
}

func (o projectOrg) Service(ctx context.Context, id string) (*core.Service, error) {
	svc, err := o.OrgStore.Service(ctx, id)
	if err != nil {
		return nil, err
	}
	if svc.ProjectID != o.projectID {
		return nil, fmt.Errorf("service %s: %w", id, core.ErrNotFound)
	}
	return svc, nil
}

func (o projectOrg) Services(ctx context.Context, projectID string) ([]core.Service, error) {
	if projectID != o.projectID {
		return nil, fmt.Errorf("project %s: %w", projectID, core.ErrNotFound)
	}
	return o.OrgStore.Services(ctx, projectID)
}

func (o projectOrg) Environment(ctx context.Context, id string) (*core.Environment, error) {
	env, err := o.OrgStore.Environment(ctx, id)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != o.projectID {
		return nil, fmt.Errorf("environment %s: %w", id, core.ErrNotFound)
	}
	return env, nil
}

func (o projectOrg) Environments(ctx context.Context, projectID string) ([]core.Environment, error) {
	if projectID != o.projectID {
		return nil, fmt.Errorf("project %s: %w", projectID, core.ErrNotFound)
	}
	return o.OrgStore.Environments(ctx, projectID)
}

func (o projectOrg) Deployment(ctx context.Context, id string) (*core.Deployment, error) {
	d, err := o.OrgStore.Deployment(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.Service(ctx, d.ServiceID); err != nil {
		return nil, fmt.Errorf("deployment %s: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (o projectOrg) AwaitingDeployments(ctx context.Context) ([]core.Deployment, error) {
	all, err := o.OrgStore.AwaitingDeployments(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Deployment, 0, len(all))
	for _, d := range all {
		if d.ProjectID == o.projectID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (o projectOrg) Domains(ctx context.Context, serviceID, envID string) ([]core.Domain, error) {
	if serviceID != "" {
		if _, err := o.Service(ctx, serviceID); err != nil {
			return nil, err
		}
	}
	if envID != "" {
		if _, err := o.Environment(ctx, envID); err != nil {
			return nil, err
		}
	}
	ds, err := o.OrgStore.Domains(ctx, serviceID, envID)
	if err != nil || serviceID != "" || envID != "" {
		return ds, err
	}
	svcs, err := o.OrgStore.Services(ctx, o.projectID)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(svcs))
	for _, svc := range svcs {
		allowed[svc.ID] = true
	}
	out := make([]core.Domain, 0, len(ds))
	for _, d := range ds {
		if allowed[d.ServiceID] {
			out = append(out, d)
		}
	}
	return out, nil
}

func (o projectOrg) ProjectDBMembers(ctx context.Context, projectID string) ([]core.DBMember, error) {
	if projectID != o.projectID {
		return nil, fmt.Errorf("project %s: %w", projectID, core.ErrNotFound)
	}
	return o.OrgStore.ProjectDBMembers(ctx, projectID)
}

func (o projectOrg) ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error) {
	if projectID != o.projectID {
		return nil, fmt.Errorf("project %s: %w", projectID, core.ErrNotFound)
	}
	return o.OrgStore.ProjectDomains(ctx, projectID)
}

func (o projectOrg) CreateDomain(ctx context.Context, d *core.Domain) error {
	if _, err := o.Service(ctx, d.ServiceID); err != nil {
		return err
	}
	if _, err := o.Environment(ctx, d.EnvironmentID); err != nil {
		return err
	}
	return o.OrgStore.CreateDomain(ctx, d)
}

func (o projectOrg) Domain(ctx context.Context, id string) (*core.Domain, error) {
	d, err := o.OrgStore.Domain(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.Service(ctx, d.ServiceID); err != nil {
		return nil, fmt.Errorf("domain %s: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (o projectOrg) UpdateDomain(ctx context.Context, d *core.Domain) error {
	if _, err := o.Domain(ctx, d.ID); err != nil {
		return err
	}
	return o.OrgStore.UpdateDomain(ctx, d)
}

func (o projectOrg) DeleteDomain(ctx context.Context, id string) error {
	if _, err := o.Domain(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteDomain(ctx, id)
}

func (o projectOrg) OrgLiveDeployments(ctx context.Context) ([]core.Deployment, error) {
	return o.OrgStore.ProjectLiveDeployments(ctx, o.projectID)
}

func (o projectOrg) DeleteVariable(ctx context.Context, id string) error {
	envs, err := o.OrgStore.Environments(ctx, o.projectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		vs, err := o.OrgStore.Variables(ctx, e.ID)
		if err != nil {
			return err
		}
		for _, v := range vs {
			if v.ID == id {
				return o.OrgStore.DeleteVariable(ctx, id)
			}
		}
	}
	return fmt.Errorf("variable %s: %w", id, core.ErrNotFound)
}

func (o projectOrg) ShareLink(ctx context.Context, id string) (*core.ShareLink, error) {
	l, err := o.OrgStore.ShareLink(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.Environment(ctx, l.EnvironmentID); err != nil {
		return nil, fmt.Errorf("share link %s: %w", id, core.ErrNotFound)
	}
	return l, nil
}

func (o projectOrg) RevokeShareLink(ctx context.Context, id string, at time.Time) error {
	if _, err := o.ShareLink(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.RevokeShareLink(ctx, id, at)
}

func (o projectOrg) DeployHook(ctx context.Context, id string) (*store.DeployHook, error) {
	h, err := o.OrgStore.DeployHook(ctx, id)
	if err != nil {
		return nil, err
	}
	if h.ProjectID != o.projectID {
		return nil, fmt.Errorf("deploy hook %s: %w", id, core.ErrNotFound)
	}
	return h, nil
}

func (o projectOrg) DeleteDeployHook(ctx context.Context, id string) error {
	if _, err := o.DeployHook(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteDeployHook(ctx, id)
}

func (o projectOrg) ServicePublicPorts(ctx context.Context, serviceID string) ([]core.ServicePublicPort, error) {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServicePublicPorts(ctx, serviceID)
}

func (o projectOrg) SetServicePublicPorts(ctx context.Context, serviceID string, ports []core.ServicePublicPort) error {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.SetServicePublicPorts(ctx, serviceID, ports)
}

func (o projectOrg) HoldPublicPort(ctx context.Context, h *core.PublicPortHold) error {
	if _, err := o.Service(ctx, h.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.HoldPublicPort(ctx, h)
}

func (o projectOrg) PublicPortHolds(ctx context.Context, serviceID string) ([]core.PublicPortHold, error) {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.PublicPortHolds(ctx, serviceID)
}

func (o projectOrg) AddServiceDependency(ctx context.Context, d *store.ServiceDependency) (bool, error) {
	if d.ProjectID != "" && d.ProjectID != o.projectID {
		return false, fmt.Errorf("project %s: %w", d.ProjectID, core.ErrNotFound)
	}
	if _, err := o.Service(ctx, d.SourceServiceID); err != nil {
		return false, err
	}
	if _, err := o.Service(ctx, d.TargetServiceID); err != nil {
		return false, err
	}
	return o.OrgStore.AddServiceDependency(ctx, d)
}

func (o projectOrg) ServiceDependencies(ctx context.Context, projectID string) ([]store.ServiceDependency, error) {
	if projectID != o.projectID {
		return nil, fmt.Errorf("project %s: %w", projectID, core.ErrNotFound)
	}
	return o.OrgStore.ServiceDependencies(ctx, projectID)
}

func (o projectOrg) DeleteServiceDependency(ctx context.Context, projectID, sourceServiceID, targetServiceID string) error {
	if projectID != o.projectID {
		return fmt.Errorf("project %s: %w", projectID, core.ErrNotFound)
	}
	return o.OrgStore.DeleteServiceDependency(ctx, projectID, sourceServiceID, targetServiceID)
}

func (o projectOrg) MergeEdgeTraffic(ctx context.Context, buckets []core.EdgeTrafficBucket) error {
	for _, b := range buckets {
		if _, err := o.Service(ctx, b.ServiceID); err != nil {
			return err
		}
	}
	return o.OrgStore.MergeEdgeTraffic(ctx, buckets)
}

func (o projectOrg) EdgeTraffic(ctx context.Context, serviceID, envID string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.EdgeTraffic(ctx, serviceID, envID, from, to)
}

func (o projectOrg) EdgeRedirects(ctx context.Context, serviceID string) ([]core.EdgeRedirect, error) {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.EdgeRedirects(ctx, serviceID)
}

func (o projectOrg) UpsertEdgeRedirect(ctx context.Context, r *core.EdgeRedirect) error {
	if r == nil {
		return core.ErrInvalid
	}
	if _, err := o.Service(ctx, r.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.UpsertEdgeRedirect(ctx, r)
}

func (o projectOrg) DeleteEdgeRedirect(ctx context.Context, serviceID, id string) error {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.DeleteEdgeRedirect(ctx, serviceID, id)
}

func (o projectOrg) OTelSentryKey(ctx context.Context, serviceID, envID string) (*core.OTelSentryKey, error) {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	if _, err := o.Environment(ctx, envID); err != nil {
		return nil, err
	}
	return o.OrgStore.OTelSentryKey(ctx, serviceID, envID)
}

func (o projectOrg) UpsertOTelSentryKey(ctx context.Context, k *core.OTelSentryKey) error {
	if k == nil {
		return core.ErrInvalid
	}
	if _, err := o.Service(ctx, k.ServiceID); err != nil {
		return err
	}
	if _, err := o.Environment(ctx, k.EnvironmentID); err != nil {
		return err
	}
	return o.OrgStore.UpsertOTelSentryKey(ctx, k)
}

func (o projectOrg) DeleteOTelSentryKey(ctx context.Context, serviceID, envID string) error {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return err
	}
	if _, err := o.Environment(ctx, envID); err != nil {
		return err
	}
	return o.OrgStore.DeleteOTelSentryKey(ctx, serviceID, envID)
}
