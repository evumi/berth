package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/oauth"
)

func (s *server) listProjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	ps, err := os.Projects(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if hasInclude(r, "summary") {
		if err := requireBearerScope(r, oauth.ScopeServicesRead); err != nil {
			s.writeError(w, r, err)
			return
		}
		enriched, err := s.listProjectsWithSummary(ctx, os, ps)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, items(enriched))
		return
	}
	writeJSON(w, http.StatusOK, items(ps))
}

func (s *server) createProject(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	var req nameReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	name, err := validName("name", req.Name, 64)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	slug := slugify(name)
	if slug == "" {
		s.writeError(w, r, invalid("name", "name must contain letters or digits"))
		return
	}
	p := &core.Project{Slug: slug, Name: name, CreatedAt: s.now(),
		Protection: core.DefaultProtection, Toolbar: core.DefaultToolbar}
	env, err := os.CreateProject(r.Context(), p)
	if errors.Is(err, core.ErrConflict) {
		err = &Error{Status: http.StatusConflict, Code: codeConflict, Message: "a project with this name already exists", Field: "name"}
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "project.create", "project:"+p.ID, map[string]any{"name": name})
	s.emitOrgEvent(os.OrgID(), orgEvent{Kind: "project", ProjectID: p.ID})
	writeJSON(w, http.StatusCreated, map[string]any{"project": p, "production_environment": env})
}

func (s *server) getProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.org(r).Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

type patchProjectReq struct {
	Name             *string `json:"name"`
	PreviewsEnabled  *bool   `json:"previews_enabled"`
	PreviewIdleHours *int    `json:"preview_idle_hours"`
	// Preview protection and toolbar: partial objects, absent fields keep their value.
	Protection    *protectionPatch `json:"protection"`
	Toolbar       *toolbarPatch    `json:"toolbar"`
	DemoProtected *bool            `json:"demo_protected"`
}

// patchProject keeps the slug stable on rename so hostnames and URLs do not move.
func (s *server) patchProject(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req patchProjectReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Name != nil {
		if p.Name, err = validName("name", *req.Name, 64); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	closePreviews := false
	if req.PreviewsEnabled != nil {
		closePreviews = p.PreviewsEnabled && !*req.PreviewsEnabled
		p.PreviewsEnabled = *req.PreviewsEnabled
	}
	if req.PreviewIdleHours != nil {
		if *req.PreviewIdleHours < 0 || *req.PreviewIdleHours > 720 {
			s.writeError(w, r, invalid("preview_idle_hours", "preview_idle_hours must be between 0 and 720"))
			return
		}
		p.PreviewIdleHours = *req.PreviewIdleHours
	}
	if req.DemoProtected != nil {
		if !s.isPlatformAdmin(r.Context(), s.user(r).ID) {
			s.writeError(w, r, forbidden("only a platform admin can change demo protection"))
			return
		}
		if !s.demoEnabled() || !s.d.Demo.IsDemoOrg(os.OrgID()) {
			s.writeError(w, r, invalid("demo_protected", "demo protection can only be changed for projects in the demo workspace"))
			return
		}
	}
	edgeChanged := applyProtection(p, req.Protection, req.Toolbar)
	if err := os.UpdateProject(r.Context(), p); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.DemoProtected != nil {
		if err := os.SetProjectDemoProtected(r.Context(), p.ID, *req.DemoProtected); err != nil {
			s.writeError(w, r, err)
			return
		}
		p.DemoProtected = *req.DemoProtected
		if p.DemoProtected {
			// Kick any active non-admin terminals or sandbox exec WebSockets on the newly protected showcase.
			s.termReg.recheck(os.OrgID(), "")
		}
		s.audit(r, os, "project.demo_protected", "project:"+p.ID, map[string]any{"demo_protected": p.DemoProtected})
	}
	s.audit(r, os, "project.update", "project:"+p.ID, nil)
	if closePreviews {
		// Previews off: GitHub events no longer reach this project's previews, so they are
		// torn down now (containers, volumes, domains) instead of running forever.
		if c, ok := s.d.Previews.(previewCloser); ok {
			n, err := c.CloseAll(r.Context(), os.OrgID(), p.ID)
			if err != nil {
				s.log.WarnContext(r.Context(), "close previews of a project that turned them off", "project", p.ID, "err", err)
			}
			if n > 0 {
				s.audit(r, os, "project.previews_closed", "project:"+p.ID, map[string]any{"closed": n})
			}
		}
	}
	var warn string
	if edgeChanged {
		s.audit(r, os, "project.protection", "project:"+p.ID, map[string]any{"protection": p.Protection, "toolbar": p.Toolbar})
		warn = s.routesChanged(r.Context())
	}
	// The project, plus routes_warning when protection or the toolbar changed and the edges
	// did not all take it (protection may not be in force everywhere yet).
	writeJSON(w, http.StatusOK, struct {
		*core.Project
		RoutesWarning string `json:"routes_warning,omitempty"`
	}{p, warn})
}

// deleteProject deletes every service of the project in every environment (production and
// previews) like deleteService, then the project. No container outlives its rows.
func (s *server) deleteProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if inUse, err := databases.SharedInUse(ctx, os, p.ID, ""); err != nil {
		s.writeError(w, r, err)
		return
	} else if inUse {
		s.writeError(w, r, conflict("services of other projects use a database this project shares; unlink them first"))
		return
	}
	if s.d.StaticStore != nil {
		if err := s.d.StaticStore.CheckProjectNotBound(ctx, os.OrgID(), p.ID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	// Repositories whose Berth webhooks may go with the project (released once no other
	// service of the org uses them).
	var repos []core.RepoRef
	if all, err := os.Services(ctx, p.ID); err == nil {
		for _, svc := range all {
			if ref := svc.Source.Repo(); ref.Connection != "" {
				repos = append(repos, ref)
			}
		}
	}
	releaseHooks := func() {
		for _, ref := range repos {
			s.releaseGitHook(os.OrgID(), ref)
		}
	}
	if s.d.Teardown != nil {
		rep, err := s.d.Teardown.DeleteProject(ctx, os.OrgID(), p.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		releaseHooks()
		s.certsChanged()
		rep = teardownView(rep)
		s.audit(r, os, "project.delete", "project:"+p.ID, teardownAudit(p.Name, rep))
		writeJSON(w, http.StatusOK, rep)
		return
	}
	svcs, err := os.Services(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, svc := range svcs {
		if err := s.stopService(r, svc.ID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if err := os.DeleteProject(ctx, p.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Telemetry != nil {
		svcIDs := make([]string, 0, len(svcs))
		for _, svc := range svcs {
			svcIDs = append(svcIDs, svc.ID)
		}
		_ = s.d.Telemetry.PurgeProject(context.WithoutCancel(ctx), os.OrgID(), p.ID, svcIDs)
	}
	s.routesChanged(ctx)
	releaseHooks()
	s.audit(r, os, "project.delete", "project:"+p.ID, map[string]any{"name": p.Name})
	noContent(w)
}

// previewCloser tears down a project's previews (previews.Manager).
type previewCloser interface {
	CloseAll(ctx context.Context, orgID, projectID string) (int, error)
}

func (s *server) listEnvironments(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	envs, err := os.Environments(r.Context(), p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	visible := make([]core.Environment, 0, len(envs))
	for _, e := range envs {
		if !e.CapabilityScope {
			visible = append(visible, e)
		}
	}
	writeJSON(w, http.StatusOK, items(visible))
}

// approveEnvironment lets a member release a fork PR preview (rule 7: never automatic).
func (s *server) approveEnvironment(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	e, err := os.Environment(r.Context(), chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	if e.Status != core.EnvPending {
		s.writeError(w, r, conflict("environment is not waiting for approval"))
		return
	}
	e.Status = core.EnvActive
	if err := os.UpdateEnvironment(r.Context(), e); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "environment.approve", "environment:"+e.ID, nil)
	s.kick()
	writeJSON(w, http.StatusOK, e)
}
