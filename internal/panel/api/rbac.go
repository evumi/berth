package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

type accessCtxKey int

const orgAccessKey accessCtxKey = 1

// orgAccess caches the caller's org membership and per-project overrides/grants for one request.
type orgAccess struct {
	mem      *core.Membership
	projects map[string]core.Role
}

func (a *orgAccess) isRestricted() bool {
	if a == nil || a.mem == nil {
		return false
	}
	return core.NormalizeRole(a.mem.Role) != core.RoleOwner &&
		core.NormalizeAccessScope(a.mem.AccessScope) == core.ScopeSelectedProjects
}

// isPureViewer is true when the caller is an org-wide viewer with no per-project role grants.
// Such callers cannot perform any write action in the org.
func (a *orgAccess) isPureViewer() bool {
	if a == nil || a.mem == nil || a.isRestricted() {
		return false
	}
	return core.NormalizeRole(a.mem.Role) == core.RoleViewer && len(a.projects) == 0
}

func (a *orgAccess) canSeeProject(projectID string) bool {
	if a == nil || a.mem == nil {
		return false
	}
	if !a.isRestricted() {
		return true
	}
	_, ok := a.projects[projectID]
	return ok
}

func (a *orgAccess) effectiveRole(projectID string) core.Role {
	if a == nil || a.mem == nil {
		return ""
	}
	pr, ok := a.projects[projectID]
	role, _ := core.EffectiveProjectRole(a.mem.Role, a.mem.AccessScope, pr, ok)
	return role
}

func accessFrom(ctx context.Context) *orgAccess {
	a, _ := ctx.Value(orgAccessKey).(*orgAccess)
	return a
}

// loadOrgAccess runs right after auth.Middleware.RequireMember on /orgs/{org} routes.
func (s *server) loadOrgAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := auth.MembershipFrom(r.Context())
		if m == nil {
			next.ServeHTTP(w, r)
			return
		}
		// Owners always hold RoleOwner across every project (core.EffectiveProjectRole), so
		// per-project membership rows cannot change their access; skip the DB query.
		isOwner := core.NormalizeRole(m.Role) == core.RoleOwner
		var proj map[string]core.Role
		if !isOwner {
			pms, err := s.d.Store.Org(m.OrgID).UserProjectMemberships(r.Context(), m.UserID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			proj = make(map[string]core.Role, len(pms))
			for _, pm := range pms {
				proj[pm.ProjectID] = core.NormalizeRole(pm.Role)
			}
		}
		if s.demoEnabled() && !s.isPlatformAdmin(r.Context(), m.UserID) {
			restricted := !isOwner &&
				core.NormalizeAccessScope(m.AccessScope) == core.ScopeSelectedProjects
			if ps, err := s.d.Store.Org(m.OrgID).Projects(r.Context()); err == nil {
				for _, p := range ps {
					if !p.DemoProtected {
						continue
					}
					if !restricted {
						if proj == nil {
							proj = map[string]core.Role{}
						}
						proj[p.ID] = core.RoleViewer
					} else if _, ok := proj[p.ID]; ok {
						proj[p.ID] = core.RoleViewer
					}
				}
			}
		}
		ctx := context.WithValue(r.Context(), orgAccessKey, &orgAccess{mem: m, projects: proj})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *server) isRestricted(r *http.Request) bool {
	return accessFrom(r.Context()).isRestricted()
}

func (s *server) isProjectScoped(r *http.Request) bool {
	if s.isRestricted(r) {
		return true
	}
	b := auth.BearerFrom(r.Context())
	return b != nil && b.ProjectID != ""
}

func (s *server) canSeeProject(r *http.Request, projectID string) bool {
	if a := accessFrom(r.Context()); a != nil {
		return a.canSeeProject(projectID)
	}
	return auth.MembershipFrom(r.Context()) != nil
}

func (s *server) effectiveRole(r *http.Request, projectID string) core.Role {
	if a := accessFrom(r.Context()); a != nil {
		return a.effectiveRole(projectID)
	}
	if m := auth.MembershipFrom(r.Context()); m != nil {
		return core.NormalizeRole(m.Role)
	}
	return ""
}

// effectiveProjectRoleForUser resolves a user's live effective role on a project directly from
// the store (used by terminal re-checks and signed ChatOps webhooks).
func (s *server) effectiveProjectRoleForUser(ctx context.Context, orgID, projectID, userID string) (*core.Membership, core.Role, error) {
	m, err := s.d.Store.System().Membership(ctx, orgID, userID)
	if err != nil {
		return nil, "", err
	}
	var projRole core.Role
	var hasGrant bool
	if projectID != "" && core.NormalizeRole(m.Role) != core.RoleOwner {
		pm, err := s.d.Store.Org(orgID).ProjectMembership(ctx, projectID, userID)
		if err == nil {
			projRole, hasGrant = pm.Role, true
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, "", err
		}
	}
	role, _ := core.EffectiveProjectRole(m.Role, m.AccessScope, projRole, hasGrant)
	if role != "" && projectID != "" && s.demoEnabled() && !s.isPlatformAdmin(ctx, userID) {
		if p, err := s.d.Store.Org(orgID).Project(ctx, projectID); err == nil && p.DemoProtected {
			role = core.RoleViewer
		}
	}
	return m, role, nil
}

// requireOrgWide blocks selected_projects members from accessing org-wide resources
// (org variables, backup target, org audit log, org members, org notifications, etc.).
func (s *server) requireOrgWide(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isRestricted(r) {
			s.writeError(w, r, forbidden("project-scoped members cannot access organization-wide resources"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireOrgEng requires an all_projects member whose org role can edit architecture (owner or eng).
func (s *server) requireOrgEng(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isRestricted(r) {
			s.writeError(w, r, forbidden("project-scoped members cannot perform organization-wide changes"))
			return
		}
		m := membership(r)
		if m == nil || !core.CanEditArchitecture(m.Role) {
			s.writeError(w, r, forbidden("requires eng or owner role"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// resolveProjectID inspects URL parameters through the caller's scoped OrgStore so any ID
// belonging to another org or an unauthorized project yields core.ErrNotFound (404).
func (s *server) resolveProjectID(r *http.Request) (string, error) {
	ctx := r.Context()
	os := s.org(r)
	if id := chi.URLParam(r, "project"); id != "" {
		p, err := os.Project(ctx, id)
		if err != nil {
			return "", err
		}
		return p.ID, nil
	}
	if id := chi.URLParam(r, "service"); id != "" {
		svc, err := os.Service(ctx, id)
		if err != nil {
			return "", err
		}
		return svc.ProjectID, nil
	}
	if id := chi.URLParam(r, "env"); id != "" {
		env, err := os.Environment(ctx, id)
		if err != nil {
			return "", err
		}
		return env.ProjectID, nil
	}
	if id := chi.URLParam(r, "deployment"); id != "" {
		d, err := os.Deployment(ctx, id)
		if err != nil {
			return "", err
		}
		svc, err := os.Service(ctx, d.ServiceID)
		if err != nil {
			return "", err
		}
		return svc.ProjectID, nil
	}
	if id := chi.URLParam(r, "domain"); id != "" {
		dom, err := os.Domain(ctx, id)
		if err != nil {
			return "", err
		}
		if isStorageDomain(*dom) {
			return "", notFound("domain")
		}
		svc, err := os.Service(ctx, dom.ServiceID)
		if err != nil {
			return "", err
		}
		return svc.ProjectID, nil
	}
	if id := chi.URLParam(r, "share"); id != "" {
		sh, err := os.ShareLink(ctx, id)
		if err != nil {
			return "", err
		}
		env, err := os.Environment(ctx, sh.EnvironmentID)
		if err != nil {
			return "", err
		}
		return env.ProjectID, nil
	}
	if id := chi.URLParam(r, "instance"); id != "" {
		inst, err := os.Instance(ctx, id)
		if err != nil {
			return "", err
		}
		svc, err := os.Service(ctx, inst.ServiceID)
		if err != nil {
			return "", err
		}
		return svc.ProjectID, nil
	}
	if id := chi.URLParam(r, "issue"); id != "" {
		if s.d.OTel == nil {
			return "", unavailable("OpenTelemetry")
		}
		det, err := s.loadScopedErrorIssue(r, id)
		if err != nil {
			return "", err
		}
		return det.ProjectID, nil
	}
	return "", nil
}

// requireNonViewer immediately rejects org-wide viewers with no project grants on write routes,
// while letting selected_projects members and users with project grants proceed to per-resource checks.
func (s *server) requireNonViewer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if accessFrom(r.Context()).isPureViewer() {
			s.writeError(w, r, forbidden("viewers cannot perform write operations"))
			return
		}
		if pid, err := s.resolveProjectID(r); err != nil {
			s.writeError(w, r, err)
			return
		} else if pid != "" && core.NormalizeRole(s.effectiveRole(r, pid)) == core.RoleViewer {
			s.writeError(w, r, forbidden("viewers cannot perform write operations"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireProjectAdmin allows org owners and project admins on the target project.
func (s *server) requireProjectAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if accessFrom(r.Context()).isPureViewer() {
			s.writeError(w, r, forbidden("requires project admin or owner role"))
			return
		}
		pid, err := s.resolveProjectID(r)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if pid == "" {
			if m := membership(r); m == nil || !core.CanManageOrg(m.Role) {
				s.writeError(w, r, forbidden("requires owner role"))
				return
			}
		} else {
			m := membership(r)
			var orgRole core.Role
			if m != nil {
				orgRole = m.Role
			}
			if !core.CanAdminProject(s.effectiveRole(r, pid), orgRole) {
				s.writeError(w, r, forbidden("requires project admin or owner role"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requireArch allows owner, project admin, and eng on the target project (blocks qa and viewer).
func (s *server) requireArch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if accessFrom(r.Context()).isPureViewer() {
			s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
			return
		}
		pid, err := s.resolveProjectID(r)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		var role core.Role
		if pid != "" {
			role = s.effectiveRole(r, pid)
		} else if !s.isRestricted(r) {
			if m := membership(r); m != nil {
				role = m.Role
			}
		}
		if !core.CanEditArchitecture(role) {
			s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) checkEnvWrite(r *http.Request, env *core.Environment) error {
	role := s.effectiveRole(r, env.ProjectID)
	if !core.CanWriteEnv(role, env.Kind) {
		if core.NormalizeRole(role) == core.RoleQA && env.Kind == core.EnvProduction {
			return forbidden("QA cannot modify production configuration or variables")
		}
		return forbidden("you do not have permission to modify this environment")
	}
	return nil
}

func (s *server) checkEnvReveal(r *http.Request, env *core.Environment) error {
	role := s.effectiveRole(r, env.ProjectID)
	if !core.CanRevealSecrets(role, env.Kind) {
		if core.NormalizeRole(role) == core.RoleQA && env.Kind == core.EnvProduction {
			return forbidden("QA cannot reveal production secrets")
		}
		return forbidden("you do not have permission to reveal secrets in this environment")
	}
	return nil
}

func (s *server) checkDatabaseQuery(r *http.Request, env *core.Environment, write bool) error {
	role := s.effectiveRole(r, env.ProjectID)
	if !core.CanQueryDatabase(role, env.Kind, write) {
		if core.NormalizeRole(role) == core.RoleQA && env.Kind == core.EnvProduction && write {
			return forbidden("QA has read-only access to production databases")
		}
		return forbidden("you do not have permission to run this database operation")
	}
	return nil
}

func (s *server) checkMonitorsOrSilences(r *http.Request, projectID string) error {
	if projectID != "" {
		if !s.canSeeProject(r, projectID) {
			return notFound("project")
		}
		if !core.CanManageMonitorsAndSilences(s.effectiveRole(r, projectID)) {
			return forbidden("viewers cannot manage monitors or alert silences")
		}
		return nil
	}
	if s.isRestricted(r) {
		return forbidden("project-scoped members must scope monitors and silences to an authorized project")
	}
	m := membership(r)
	if m == nil || !core.CanManageMonitorsAndSilences(m.Role) {
		return forbidden("viewers cannot manage monitors or alert silences")
	}
	return nil
}

// scopedOrg wraps store.OrgStore for selected_projects callers so any object belonging to an
// unauthorized project returns core.ErrNotFound (404 invisibility, Hard Rule 2).
type scopedOrg struct {
	store.OrgStore
	allowed map[string]core.Role
}

func (o scopedOrg) allow(projectID string) bool {
	_, ok := o.allowed[projectID]
	return ok
}

func (o scopedOrg) projectNotFound(id string) error {
	return fmt.Errorf("project %s: %w", id, core.ErrNotFound)
}

func (o scopedOrg) serviceProject(ctx context.Context, serviceID string) (string, error) {
	svc, err := o.OrgStore.Service(ctx, serviceID)
	if err != nil {
		return "", err
	}
	if !o.allow(svc.ProjectID) {
		return "", fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	return svc.ProjectID, nil
}

func (o scopedOrg) envProject(ctx context.Context, envID string) (string, error) {
	env, err := o.OrgStore.Environment(ctx, envID)
	if err != nil {
		return "", err
	}
	if !o.allow(env.ProjectID) {
		return "", fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	return env.ProjectID, nil
}

func (o scopedOrg) Projects(ctx context.Context) ([]core.Project, error) {
	ps, err := o.OrgStore.Projects(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Project, 0, len(ps))
	for _, p := range ps {
		if o.allow(p.ID) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (o scopedOrg) Project(ctx context.Context, id string) (*core.Project, error) {
	if !o.allow(id) {
		return nil, o.projectNotFound(id)
	}
	return o.OrgStore.Project(ctx, id)
}

func (o scopedOrg) UpdateProject(ctx context.Context, p *core.Project) error {
	if !o.allow(p.ID) {
		return o.projectNotFound(p.ID)
	}
	return o.OrgStore.UpdateProject(ctx, p)
}

func (o scopedOrg) DeleteProject(ctx context.Context, id string) error {
	if !o.allow(id) {
		return o.projectNotFound(id)
	}
	return o.OrgStore.DeleteProject(ctx, id)
}

func (o scopedOrg) MarkProjectDeleting(ctx context.Context, id string) error {
	if !o.allow(id) {
		return o.projectNotFound(id)
	}
	return o.OrgStore.MarkProjectDeleting(ctx, id)
}

func (o scopedOrg) SetProjectDemoProtected(ctx context.Context, id string, protected bool) error {
	if !o.allow(id) {
		return o.projectNotFound(id)
	}
	return o.OrgStore.SetProjectDemoProtected(ctx, id, protected)
}

func (o scopedOrg) ProjectMembers(ctx context.Context, projectID string) ([]core.ProjectMembership, []core.User, error) {
	if !o.allow(projectID) {
		return nil, nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ProjectMembers(ctx, projectID)
}

func (o scopedOrg) ProjectMembership(ctx context.Context, projectID, userID string) (*core.ProjectMembership, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ProjectMembership(ctx, projectID, userID)
}

func (o scopedOrg) PutProjectMembership(ctx context.Context, pm *core.ProjectMembership) error {
	if !o.allow(pm.ProjectID) {
		return o.projectNotFound(pm.ProjectID)
	}
	return o.OrgStore.PutProjectMembership(ctx, pm)
}

func (o scopedOrg) DeleteProjectMembership(ctx context.Context, projectID, userID string) error {
	if !o.allow(projectID) {
		return o.projectNotFound(projectID)
	}
	return o.OrgStore.DeleteProjectMembership(ctx, projectID, userID)
}

func (o scopedOrg) WorkerDocument(ctx context.Context, projectID string) (*store.WorkerDocument, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.WorkerDocument(ctx, projectID)
}

func (o scopedOrg) PutWorkerDocument(ctx context.Context, doc *store.WorkerDocument, expectedRevision string) error {
	if !o.allow(doc.ProjectID) {
		return o.projectNotFound(doc.ProjectID)
	}
	return o.OrgStore.PutWorkerDocument(ctx, doc, expectedRevision)
}

func (o scopedOrg) WorkerRevision(ctx context.Context, projectID, revision string) (*store.WorkerDocument, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.WorkerRevision(ctx, projectID, revision)
}

func (o scopedOrg) WorkerVersions(ctx context.Context, projectID string, limit int) ([]store.WorkerDocument, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.WorkerVersions(ctx, projectID, limit)
}

func (o scopedOrg) WAFSettings(ctx context.Context, projectID string) (*core.WAFSettings, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.WAFSettings(ctx, projectID)
}

func (o scopedOrg) PutWAFSettings(ctx context.Context, projectID string, s core.WAFSettings) error {
	if !o.allow(projectID) {
		return o.projectNotFound(projectID)
	}
	return o.OrgStore.PutWAFSettings(ctx, projectID, s)
}

func (o scopedOrg) UpdateWAFSettings(ctx context.Context, projectID string, fn func(*core.WAFSettings) error) (*core.WAFSettings, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.UpdateWAFSettings(ctx, projectID, fn)
}

func (o scopedOrg) WAFStats(ctx context.Context, projectID string) (core.WAFStats, error) {
	if !o.allow(projectID) {
		return core.WAFStats{}, o.projectNotFound(projectID)
	}
	return o.OrgStore.WAFStats(ctx, projectID)
}

func (o scopedOrg) WAFEvents(ctx context.Context, f core.WAFEventFilter) ([]core.WAFEvent, error) {
	if !o.allow(f.ProjectID) {
		return nil, o.projectNotFound(f.ProjectID)
	}
	return o.OrgStore.WAFEvents(ctx, f)
}

func (o scopedOrg) PutWAFDetection(ctx context.Context, d core.WAFDetection) error {
	if !o.allow(d.ProjectID) {
		return o.projectNotFound(d.ProjectID)
	}
	// The ID must not name a detection of a project the caller cannot see.
	if old, err := o.OrgStore.WAFDetection(ctx, d.ID); err == nil && !o.allow(old.ProjectID) {
		return fmt.Errorf("WAF detection %s: %w", d.ID, core.ErrNotFound)
	} else if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	return o.OrgStore.PutWAFDetection(ctx, d)
}

func (o scopedOrg) WAFDetection(ctx context.Context, id string) (*core.WAFDetection, error) {
	d, err := o.OrgStore.WAFDetection(ctx, id)
	if err != nil {
		return nil, err
	}
	if !o.allow(d.ProjectID) {
		return nil, fmt.Errorf("WAF detection %s: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (o scopedOrg) WAFDetections(ctx context.Context, f core.WAFDetectionFilter) ([]core.WAFDetection, error) {
	if !o.allow(f.ProjectID) {
		return nil, o.projectNotFound(f.ProjectID)
	}
	return o.OrgStore.WAFDetections(ctx, f)
}

func (o scopedOrg) allowedDetections(all []core.WAFDetection, err error) ([]core.WAFDetection, error) {
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(d core.WAFDetection) bool { return !o.allow(d.ProjectID) }), nil
}

func (o scopedOrg) WAFBans(ctx context.Context, now time.Time, limit int) ([]core.WAFDetection, error) {
	return o.allowedDetections(o.OrgStore.WAFBans(ctx, now, limit))
}

func (o scopedOrg) WAFClientBans(ctx context.Context, scopeID, client string, since time.Time) ([]core.WAFDetection, error) {
	return o.allowedDetections(o.OrgStore.WAFClientBans(ctx, scopeID, client, since))
}

func (o scopedOrg) AddWAFDetectionHits(ctx context.Context, id string, n int64) error {
	if _, err := o.WAFDetection(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.AddWAFDetectionHits(ctx, id, n)
}

// An organization-wide IP block applies in every project, so every member may see it.
func (o scopedOrg) WAFIPBlocks(ctx context.Context, f core.WAFIPBlockFilter) ([]core.WAFIPBlock, error) {
	if f.ProjectID != "" && !o.allow(f.ProjectID) {
		return nil, o.projectNotFound(f.ProjectID)
	}
	all, err := o.OrgStore.WAFIPBlocks(ctx, f)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(b core.WAFIPBlock) bool { return b.ProjectID != "" && !o.allow(b.ProjectID) }), nil
}

func (o scopedOrg) WAFIPBlock(ctx context.Context, id string) (*core.WAFIPBlock, error) {
	b, err := o.OrgStore.WAFIPBlock(ctx, id)
	if err != nil {
		return nil, err
	}
	if b.ProjectID != "" && !o.allow(b.ProjectID) {
		return nil, fmt.Errorf("IP block %s: %w", id, core.ErrNotFound)
	}
	return b, nil
}

func (o scopedOrg) CreateWAFIPBlock(ctx context.Context, b *core.WAFIPBlock) error {
	if b.ProjectID != "" && !o.allow(b.ProjectID) {
		return o.projectNotFound(b.ProjectID)
	}
	return o.OrgStore.CreateWAFIPBlock(ctx, b)
}

func (o scopedOrg) RemoveWAFIPBlock(ctx context.Context, id, by string, at time.Time) (*core.WAFIPBlock, error) {
	if _, err := o.WAFIPBlock(ctx, id); err != nil {
		return nil, err
	}
	return o.OrgStore.RemoveWAFIPBlock(ctx, id, by, at)
}

func (o scopedOrg) AddWAFIPBlockHits(ctx context.Context, id string, n int64, at time.Time) error {
	if _, err := o.WAFIPBlock(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.AddWAFIPBlockHits(ctx, id, n, at)
}

func (o scopedOrg) WAFEventKeys(ctx context.Context, projectID string) ([]store.WAFEventKey, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.WAFEventKeys(ctx, projectID)
}

func (o scopedOrg) CreateWAFEventKey(ctx context.Context, k *store.WAFEventKey) error {
	if _, err := o.Environment(ctx, k.EnvironmentID); err != nil {
		return err
	}
	return o.OrgStore.CreateWAFEventKey(ctx, k)
}

func (o scopedOrg) DeleteWAFEventKey(ctx context.Context, projectID, id string) (*store.WAFEventKey, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.DeleteWAFEventKey(ctx, projectID, id)
}

func (o scopedOrg) WAFGatewayKeys(ctx context.Context, projectID string) ([]store.WAFGatewayKey, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.WAFGatewayKeys(ctx, projectID)
}

func (o scopedOrg) CreateWAFGatewayKey(ctx context.Context, k *store.WAFGatewayKey) error {
	if _, err := o.Environment(ctx, k.EnvironmentID); err != nil {
		return err
	}
	if _, err := o.Service(ctx, k.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.CreateWAFGatewayKey(ctx, k)
}

func (o scopedOrg) DeleteWAFGatewayKey(ctx context.Context, projectID, id string) (*store.WAFGatewayKey, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.DeleteWAFGatewayKey(ctx, projectID, id)
}

func (o scopedOrg) ReleaseWAFDetection(ctx context.Context, id, by string, at time.Time) (*core.WAFDetection, error) {
	if _, err := o.WAFDetection(ctx, id); err != nil {
		return nil, err
	}
	return o.OrgStore.ReleaseWAFDetection(ctx, id, by, at)
}

func (o scopedOrg) Environments(ctx context.Context, projectID string) ([]core.Environment, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.Environments(ctx, projectID)
}

func (o scopedOrg) Environment(ctx context.Context, id string) (*core.Environment, error) {
	env, err := o.OrgStore.Environment(ctx, id)
	if err != nil {
		return nil, err
	}
	if !o.allow(env.ProjectID) {
		return nil, fmt.Errorf("environment %s: %w", id, core.ErrNotFound)
	}
	return env, nil
}

func (o scopedOrg) CreateEnvironment(ctx context.Context, e *core.Environment) error {
	if !o.allow(e.ProjectID) {
		return o.projectNotFound(e.ProjectID)
	}
	return o.OrgStore.CreateEnvironment(ctx, e)
}

func (o scopedOrg) UpdateEnvironment(ctx context.Context, e *core.Environment) error {
	if !o.allow(e.ProjectID) {
		return fmt.Errorf("environment %s: %w", e.ID, core.ErrNotFound)
	}
	return o.OrgStore.UpdateEnvironment(ctx, e)
}

func (o scopedOrg) Services(ctx context.Context, projectID string) ([]core.Service, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.Services(ctx, projectID)
}

func (o scopedOrg) Service(ctx context.Context, id string) (*core.Service, error) {
	svc, err := o.OrgStore.Service(ctx, id)
	if err != nil {
		return nil, err
	}
	if !o.allow(svc.ProjectID) {
		return nil, fmt.Errorf("service %s: %w", id, core.ErrNotFound)
	}
	return svc, nil
}

func (o scopedOrg) CreateService(ctx context.Context, svc *core.Service) error {
	if !o.allow(svc.ProjectID) {
		return o.projectNotFound(svc.ProjectID)
	}
	return o.OrgStore.CreateService(ctx, svc)
}

func (o scopedOrg) UpdateService(ctx context.Context, svc *core.Service) error {
	if !o.allow(svc.ProjectID) {
		return fmt.Errorf("service %s: %w", svc.ID, core.ErrNotFound)
	}
	return o.OrgStore.UpdateService(ctx, svc)
}

func (o scopedOrg) DeleteService(ctx context.Context, id string) error {
	if _, err := o.serviceProject(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteService(ctx, id)
}

func (o scopedOrg) SetServiceReplicas(ctx context.Context, serviceID string, replicas int) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.SetServiceReplicas(ctx, serviceID, replicas)
}

func (o scopedOrg) SetServicePaused(ctx context.Context, serviceID string, at time.Time) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.SetServicePaused(ctx, serviceID, at)
}

func (o scopedOrg) SetServiceSleeping(ctx context.Context, serviceID string, at time.Time) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.SetServiceSleeping(ctx, serviceID, at)
}

func (o scopedOrg) UpdateServiceLastActive(ctx context.Context, serviceID string, at time.Time) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.UpdateServiceLastActive(ctx, serviceID, at)
}

func (o scopedOrg) OTelSentryKey(ctx context.Context, serviceID, envID string) (*core.OTelSentryKey, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	if _, err := o.envProject(ctx, envID); err != nil {
		return nil, err
	}
	return o.OrgStore.OTelSentryKey(ctx, serviceID, envID)
}

func (o scopedOrg) UpsertOTelSentryKey(ctx context.Context, k *core.OTelSentryKey) error {
	if k == nil {
		return core.ErrInvalid
	}
	if _, err := o.serviceProject(ctx, k.ServiceID); err != nil {
		return err
	}
	if _, err := o.envProject(ctx, k.EnvironmentID); err != nil {
		return err
	}
	return o.OrgStore.UpsertOTelSentryKey(ctx, k)
}

func (o scopedOrg) DeleteOTelSentryKey(ctx context.Context, serviceID, envID string) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	if _, err := o.envProject(ctx, envID); err != nil {
		return err
	}
	return o.OrgStore.DeleteOTelSentryKey(ctx, serviceID, envID)
}

func (o scopedOrg) ServiceGeoRouting(ctx context.Context, serviceID string) (*core.ServiceGeoRouting, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServiceGeoRouting(ctx, serviceID)
}

func (o scopedOrg) PutServiceGeoRouting(ctx context.Context, serviceID string, g core.ServiceGeoRouting) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.PutServiceGeoRouting(ctx, serviceID, g)
}

func (o scopedOrg) ServiceEdgeCache(ctx context.Context, serviceID string) (*core.ServiceEdgeCache, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServiceEdgeCache(ctx, serviceID)
}

func (o scopedOrg) PutServiceEdgeCache(ctx context.Context, serviceID string, c core.ServiceEdgeCache) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.PutServiceEdgeCache(ctx, serviceID, c)
}

func (o scopedOrg) Variables(ctx context.Context, envID string) ([]core.Variable, error) {
	if _, err := o.envProject(ctx, envID); err != nil {
		return nil, err
	}
	return o.OrgStore.Variables(ctx, envID)
}

func (o scopedOrg) Variable(ctx context.Context, id string) (*core.Variable, error) {
	v, err := o.OrgStore.Variable(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.envProject(ctx, v.EnvironmentID); err != nil {
		return nil, fmt.Errorf("variable %s: %w", id, core.ErrNotFound)
	}
	return v, nil
}

func (o scopedOrg) SetVariable(ctx context.Context, v *core.Variable) error {
	if _, err := o.envProject(ctx, v.EnvironmentID); err != nil {
		return err
	}
	return o.OrgStore.SetVariable(ctx, v)
}

func (o scopedOrg) DeleteVariable(ctx context.Context, id string) error {
	if _, err := o.Variable(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteVariable(ctx, id)
}

func (o scopedOrg) ServiceFiles(ctx context.Context, envID, serviceID string) ([]core.ServiceFile, error) {
	if _, err := o.envProject(ctx, envID); err != nil {
		return nil, err
	}
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServiceFiles(ctx, envID, serviceID)
}

func (o scopedOrg) ServiceFile(ctx context.Context, id string) (*core.ServiceFile, error) {
	f, err := o.OrgStore.ServiceFile(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.envProject(ctx, f.EnvironmentID); err != nil {
		return nil, fmt.Errorf("service file %s: %w", id, core.ErrNotFound)
	}
	return f, nil
}

func (o scopedOrg) SetServiceFile(ctx context.Context, f *core.ServiceFile) error {
	if _, err := o.envProject(ctx, f.EnvironmentID); err != nil {
		return err
	}
	if _, err := o.serviceProject(ctx, f.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.SetServiceFile(ctx, f)
}

func (o scopedOrg) DeleteServiceFile(ctx context.Context, id string) error {
	if _, err := o.ServiceFile(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteServiceFile(ctx, id)
}

func (o scopedOrg) Domains(ctx context.Context, serviceID, envID string) ([]core.Domain, error) {
	if serviceID != "" {
		if _, err := o.serviceProject(ctx, serviceID); err != nil {
			return nil, err
		}
	}
	if envID != "" {
		if _, err := o.envProject(ctx, envID); err != nil {
			return nil, err
		}
	}
	ds, err := o.OrgStore.Domains(ctx, serviceID, envID)
	if err != nil || serviceID != "" || envID != "" {
		return ds, err
	}
	out := make([]core.Domain, 0, len(ds))
	for _, d := range ds {
		if _, err := o.serviceProject(ctx, d.ServiceID); err == nil {
			out = append(out, d)
		}
	}
	return out, nil
}

func (o scopedOrg) ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ProjectDomains(ctx, projectID)
}

func (o scopedOrg) CreateDomain(ctx context.Context, d *core.Domain) error {
	if _, err := o.serviceProject(ctx, d.ServiceID); err != nil {
		return err
	}
	if _, err := o.envProject(ctx, d.EnvironmentID); err != nil {
		return err
	}
	return o.OrgStore.CreateDomain(ctx, d)
}

func (o scopedOrg) Domain(ctx context.Context, id string) (*core.Domain, error) {
	d, err := o.OrgStore.Domain(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.serviceProject(ctx, d.ServiceID); err != nil {
		return nil, fmt.Errorf("domain %s: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (o scopedOrg) UpdateDomain(ctx context.Context, d *core.Domain) error {
	if _, err := o.Domain(ctx, d.ID); err != nil {
		return err
	}
	return o.OrgStore.UpdateDomain(ctx, d)
}

func (o scopedOrg) DeleteDomain(ctx context.Context, id string) error {
	if _, err := o.Domain(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteDomain(ctx, id)
}

func (o scopedOrg) OrgLiveDeployments(ctx context.Context) ([]core.Deployment, error) {
	ds, err := o.OrgStore.OrgLiveDeployments(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Deployment, 0, len(ds))
	for _, d := range ds {
		if o.allow(d.ProjectID) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (o scopedOrg) Deployment(ctx context.Context, id string) (*core.Deployment, error) {
	d, err := o.OrgStore.Deployment(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.serviceProject(ctx, d.ServiceID); err != nil {
		return nil, fmt.Errorf("deployment %s: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (o scopedOrg) Deployments(ctx context.Context, serviceID, envID string, limit int) ([]core.Deployment, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.Deployments(ctx, serviceID, envID, limit)
}

func (o scopedOrg) DeploymentPage(ctx context.Context, serviceID string, f store.DeploymentFilter) ([]core.Deployment, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.DeploymentPage(ctx, serviceID, f)
}

func (o scopedOrg) LiveDeployment(ctx context.Context, serviceID, envID string) (*core.Deployment, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.LiveDeployment(ctx, serviceID, envID)
}

func (o scopedOrg) CreateDeployment(ctx context.Context, d *core.Deployment) error {
	if _, err := o.serviceProject(ctx, d.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.CreateDeployment(ctx, d)
}

func (o scopedOrg) BuildLog(ctx context.Context, deploymentID string) ([]byte, error) {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	return o.OrgStore.BuildLog(ctx, deploymentID)
}

func (o scopedOrg) DeployEvents(ctx context.Context, deploymentID string) ([]core.DeployEvent, error) {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	return o.OrgStore.DeployEvents(ctx, deploymentID)
}

func (o scopedOrg) AwaitingDeployments(ctx context.Context) ([]core.Deployment, error) {
	ds, err := o.OrgStore.AwaitingDeployments(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Deployment, 0, len(ds))
	for _, d := range ds {
		if _, err := o.serviceProject(ctx, d.ServiceID); err == nil {
			out = append(out, d)
		}
	}
	return out, nil
}

func (o scopedOrg) Instance(ctx context.Context, id string) (*core.Instance, error) {
	i, err := o.OrgStore.Instance(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.serviceProject(ctx, i.ServiceID); err != nil {
		return nil, fmt.Errorf("instance %s: %w", id, core.ErrNotFound)
	}
	return i, nil
}

func (o scopedOrg) Instances(ctx context.Context, deploymentID string) ([]core.Instance, error) {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	return o.OrgStore.Instances(ctx, deploymentID)
}

func (o scopedOrg) ServiceInstances(ctx context.Context, serviceID, envID string) ([]core.Instance, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServiceInstances(ctx, serviceID, envID)
}

func (o scopedOrg) ProjectServiceInstances(ctx context.Context, projectID string) ([]core.Instance, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ProjectServiceInstances(ctx, projectID)
}

func (o scopedOrg) ProjectDBMembers(ctx context.Context, projectID string) ([]core.DBMember, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ProjectDBMembers(ctx, projectID)
}

func (o scopedOrg) ShareLinks(ctx context.Context, envID string, since time.Time) ([]core.ShareLink, error) {
	if _, err := o.envProject(ctx, envID); err != nil {
		return nil, err
	}
	return o.OrgStore.ShareLinks(ctx, envID, since)
}

func (o scopedOrg) ShareLink(ctx context.Context, id string) (*core.ShareLink, error) {
	sh, err := o.OrgStore.ShareLink(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.envProject(ctx, sh.EnvironmentID); err != nil {
		return nil, fmt.Errorf("share link %s: %w", id, core.ErrNotFound)
	}
	return sh, nil
}

func (o scopedOrg) RevokeShareLink(ctx context.Context, id string, at time.Time) error {
	if _, err := o.ShareLink(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.RevokeShareLink(ctx, id, at)
}

func (o scopedOrg) Backups(ctx context.Context, serviceID string, limit int) ([]store.Backup, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.Backups(ctx, serviceID, limit)
}

func (o scopedOrg) Backup(ctx context.Context, id string) (*store.Backup, error) {
	b, err := o.OrgStore.Backup(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.serviceProject(ctx, b.ServiceID); err != nil {
		return nil, fmt.Errorf("backup %s: %w", id, core.ErrNotFound)
	}
	return b, nil
}

func (o scopedOrg) ScaleEvents(ctx context.Context, serviceID string, limit int) ([]core.ScaleEvent, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ScaleEvents(ctx, serviceID, limit)
}

func (o scopedOrg) Metrics(ctx context.Context, instanceIDs []string, since time.Time) ([]store.MetricPoint, error) {
	allowed := make([]string, 0, len(instanceIDs))
	for _, id := range instanceIDs {
		if _, err := o.Instance(ctx, id); err == nil {
			allowed = append(allowed, id)
		}
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	return o.OrgStore.Metrics(ctx, allowed, since)
}

func (o scopedOrg) HTTPMetrics(ctx context.Context, serviceID, envID string, since time.Time, bucket time.Duration) ([]store.HTTPMetric, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.HTTPMetrics(ctx, serviceID, envID, since, bucket)
}

func (o scopedOrg) MergeEdgeTraffic(ctx context.Context, buckets []core.EdgeTrafficBucket) error {
	for _, b := range buckets {
		if _, err := o.serviceProject(ctx, b.ServiceID); err != nil {
			return err
		}
	}
	return o.OrgStore.MergeEdgeTraffic(ctx, buckets)
}

func (o scopedOrg) EdgeTraffic(ctx context.Context, serviceID, envID string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.EdgeTraffic(ctx, serviceID, envID, from, to)
}

func (o scopedOrg) EdgeRedirects(ctx context.Context, serviceID string) ([]core.EdgeRedirect, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.EdgeRedirects(ctx, serviceID)
}

func (o scopedOrg) UpsertEdgeRedirect(ctx context.Context, r *core.EdgeRedirect) error {
	if r == nil {
		return core.ErrInvalid
	}
	if _, err := o.serviceProject(ctx, r.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.UpsertEdgeRedirect(ctx, r)
}

func (o scopedOrg) DeleteEdgeRedirect(ctx context.Context, serviceID, id string) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.DeleteEdgeRedirect(ctx, serviceID, id)
}

func (o scopedOrg) ReleasePolicy(ctx context.Context, projectID string) (*core.ReleasePolicy, error) {
	if projectID != "" && !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ReleasePolicy(ctx, projectID)
}

func (o scopedOrg) PutReleasePolicy(ctx context.Context, p *core.ReleasePolicy) error {
	if p.ProjectID != "" && !o.allow(p.ProjectID) {
		return o.projectNotFound(p.ProjectID)
	}
	return o.OrgStore.PutReleasePolicy(ctx, p)
}

func (o scopedOrg) DeleteReleasePolicy(ctx context.Context, projectID string) error {
	if projectID != "" && !o.allow(projectID) {
		return o.projectNotFound(projectID)
	}
	return o.OrgStore.DeleteReleasePolicy(ctx, projectID)
}

func (o scopedOrg) AlertSilences(ctx context.Context) ([]store.AlertSilence, error) {
	ss, err := o.OrgStore.AlertSilences(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.AlertSilence, 0, len(ss))
	for _, s := range ss {
		if s.ProjectID != "" && o.allow(s.ProjectID) {
			out = append(out, s)
		}
	}
	return out, nil
}

func (o scopedOrg) AlertSilence(ctx context.Context, id string) (*store.AlertSilence, error) {
	s, err := o.OrgStore.AlertSilence(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.ProjectID == "" || !o.allow(s.ProjectID) {
		return nil, fmt.Errorf("alert silence %s: %w", id, core.ErrNotFound)
	}
	return s, nil
}

func (o scopedOrg) DeleteAlertSilence(ctx context.Context, id string) error {
	if _, err := o.AlertSilence(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteAlertSilence(ctx, id)
}

func (o scopedOrg) UpdateAlertSilence(ctx context.Context, s *store.AlertSilence) error {
	if _, err := o.AlertSilence(ctx, s.ID); err != nil {
		return err
	}
	return o.OrgStore.UpdateAlertSilence(ctx, s)
}

func (o scopedOrg) DeployHooks(ctx context.Context, serviceID string) ([]store.DeployHook, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.DeployHooks(ctx, serviceID)
}

func (o scopedOrg) DeployHook(ctx context.Context, id string) (*store.DeployHook, error) {
	h, err := o.OrgStore.DeployHook(ctx, id)
	if err != nil {
		return nil, err
	}
	if !o.allow(h.ProjectID) {
		return nil, fmt.Errorf("deploy hook %s: %w", id, core.ErrNotFound)
	}
	return h, nil
}

func (o scopedOrg) CreateDeployHook(ctx context.Context, h *store.DeployHook, max int) error {
	if !o.allow(h.ProjectID) {
		return o.projectNotFound(h.ProjectID)
	}
	return o.OrgStore.CreateDeployHook(ctx, h, max)
}

func (o scopedOrg) DeleteDeployHook(ctx context.Context, id string) error {
	if _, err := o.DeployHook(ctx, id); err != nil {
		return err
	}
	return o.OrgStore.DeleteDeployHook(ctx, id)
}

func (o scopedOrg) ServiceBackupSettingsOf(ctx context.Context, serviceID string) (*store.ServiceBackupSettings, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServiceBackupSettingsOf(ctx, serviceID)
}

func (o scopedOrg) PutServiceBackupSettings(ctx context.Context, s *store.ServiceBackupSettings) error {
	if _, err := o.serviceProject(ctx, s.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.PutServiceBackupSettings(ctx, s)
}

func (o scopedOrg) BackupRestore(ctx context.Context, id string) (*store.BackupRestore, error) {
	r, err := o.OrgStore.BackupRestore(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.serviceProject(ctx, r.SourceServiceID); err != nil {
		return nil, fmt.Errorf("backup restore %s: %w", id, core.ErrNotFound)
	}
	return r, nil
}

func (o scopedOrg) BackupRestores(ctx context.Context, serviceID, backupID string, limit int) ([]store.BackupRestore, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.BackupRestores(ctx, serviceID, backupID, limit)
}

func (o scopedOrg) StaticBundle(ctx context.Context, deploymentID string) (*core.StaticBundle, error) {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	return o.OrgStore.StaticBundle(ctx, deploymentID)
}

func (o scopedOrg) StaticBundles(ctx context.Context, serviceID, environmentID string) ([]core.StaticBundle, error) {
	if serviceID != "" {
		if _, err := o.serviceProject(ctx, serviceID); err != nil {
			return nil, err
		}
	}
	if environmentID != "" {
		if _, err := o.envProject(ctx, environmentID); err != nil {
			return nil, err
		}
	}
	bs, err := o.OrgStore.StaticBundles(ctx, serviceID, environmentID)
	if err != nil || serviceID != "" || environmentID != "" {
		return bs, err
	}
	out := make([]core.StaticBundle, 0, len(bs))
	for _, b := range bs {
		if _, err := o.serviceProject(ctx, b.ServiceID); err == nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func (o scopedOrg) DeleteStaticBundle(ctx context.Context, deploymentID string) error {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return err
	}
	return o.OrgStore.DeleteStaticBundle(ctx, deploymentID)
}

func (o scopedOrg) ServicePublicPorts(ctx context.Context, serviceID string) ([]core.ServicePublicPort, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.ServicePublicPorts(ctx, serviceID)
}

func (o scopedOrg) SetServicePublicPorts(ctx context.Context, serviceID string, ports []core.ServicePublicPort) error {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return err
	}
	return o.OrgStore.SetServicePublicPorts(ctx, serviceID, ports)
}

func (o scopedOrg) HoldPublicPort(ctx context.Context, h *core.PublicPortHold) error {
	if _, err := o.serviceProject(ctx, h.ServiceID); err != nil {
		return err
	}
	return o.OrgStore.HoldPublicPort(ctx, h)
}

func (o scopedOrg) PublicPortHolds(ctx context.Context, serviceID string) ([]core.PublicPortHold, error) {
	if _, err := o.serviceProject(ctx, serviceID); err != nil {
		return nil, err
	}
	return o.OrgStore.PublicPortHolds(ctx, serviceID)
}

func (o scopedOrg) AddServiceDependency(ctx context.Context, d *store.ServiceDependency) (bool, error) {
	if d.ProjectID != "" && !o.allow(d.ProjectID) {
		return false, o.projectNotFound(d.ProjectID)
	}
	if _, err := o.serviceProject(ctx, d.SourceServiceID); err != nil {
		return false, err
	}
	if _, err := o.serviceProject(ctx, d.TargetServiceID); err != nil {
		return false, err
	}
	return o.OrgStore.AddServiceDependency(ctx, d)
}

func (o scopedOrg) ServiceDependencies(ctx context.Context, projectID string) ([]store.ServiceDependency, error) {
	if !o.allow(projectID) {
		return nil, o.projectNotFound(projectID)
	}
	return o.OrgStore.ServiceDependencies(ctx, projectID)
}

func (o scopedOrg) DeleteServiceDependency(ctx context.Context, projectID, sourceServiceID, targetServiceID string) error {
	if !o.allow(projectID) {
		return o.projectNotFound(projectID)
	}
	return o.OrgStore.DeleteServiceDependency(ctx, projectID, sourceServiceID, targetServiceID)
}
