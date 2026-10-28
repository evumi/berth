package api

import (
	"context"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/d2"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// D2 manages the project's visible database service and its default bindings.
type D2 interface {
	Get(context.Context, string, string, string) (*d2.View, error)
	Enable(context.Context, string, string, string) (*d2.View, error)
	Disable(context.Context, string, string) error
	Bind(context.Context, string, string, string, string) error
	Unbind(context.Context, string, string, string) error
	Target(context.Context, string, string, string) (store.OrgStore, *core.Service, *core.Environment, error)
	Attach(context.Context, store.Store, string, string, string, string) (string, error)
}

func (s *server) d2Routes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	base := "/projects/{project}/d2"
	r.Get(base, s.getD2)
	r.With(member).Put(base, s.putD2)
	r.With(member).Post(base+"/bindings", s.bindD2)
	r.With(member).Delete(base+"/bindings/{service}", s.unbindD2)
	r.With(member).Post(base+"/query", s.queryD2)
	r.With(member).Post(base+"/data", s.browseD2)
}

func (s *server) d2Scope(w http.ResponseWriter, r *http.Request) (org, project string, ok bool) {
	if s.d.D2 == nil {
		s.writeError(w, r, unavailable("project database"))
		return "", "", false
	}
	os := s.org(r)
	project = chi.URLParam(r, "project")
	if _, err := os.Project(r.Context(), project); err != nil {
		s.writeError(w, r, err)
		return "", "", false
	}
	return os.OrgID(), project, true
}

func (s *server) d2Audit(r *http.Request, action, project string, meta map[string]any) {
	s.audit(r, s.org(r), "d2."+action, "project:"+project, meta)
}

func (s *server) getD2(w http.ResponseWriter, r *http.Request) {
	org, project, ok := s.d2Scope(w, r)
	if !ok {
		return
	}
	v, err := s.d.D2.Get(r.Context(), org, project, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putD2(w http.ResponseWriter, r *http.Request) {
	org, project, ok := s.d2Scope(w, r)
	if !ok {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(w, r, &body, 1024); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	ctx := r.Context()
	if *body.Enabled {
		v, err := s.d.D2.Enable(ctx, org, project, s.user(r).ID)
		if err != nil {
			s.writeError(w, r, quotaError(err))
			return
		}
		s.d2Audit(r, "enabled", project, nil)
		writeJSON(w, http.StatusOK, v)
		return
	}
	if err := s.d.D2.Disable(ctx, org, project); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.d2Audit(r, "disabled", project, nil)
	v, err := s.d.D2.Get(ctx, org, project, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) bindD2(w http.ResponseWriter, r *http.Request) {
	org, project, ok := s.d2Scope(w, r)
	if !ok {
		return
	}
	var body struct {
		ServiceID string `json:"service_id"`
	}
	if err := decode(w, r, &body, 1024); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.ServiceID == "" {
		s.writeError(w, r, invalid("service_id", "service_id is required"))
		return
	}
	ctx := r.Context()
	if err := s.d.D2.Bind(ctx, org, project, body.ServiceID, s.user(r).ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.d2Audit(r, "bound", project, map[string]any{"service_id": body.ServiceID})
	v, err := s.d.D2.Get(ctx, org, project, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) unbindD2(w http.ResponseWriter, r *http.Request) {
	org, project, ok := s.d2Scope(w, r)
	if !ok {
		return
	}
	service := chi.URLParam(r, "service")
	if err := s.d.D2.Unbind(r.Context(), org, project, service); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.d2Audit(r, "unbound", project, map[string]any{"service_id": service})
	noContent(w)
}

func (s *server) queryD2(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	org, project, ok := s.d2Scope(w, r)
	if !ok {
		return
	}
	os, svc, env, err := s.d.D2.Target(ctx, org, project, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.runDatabaseQuery(ctx, w, r, os, svc, env)
}

func (s *server) browseD2(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	org, project, ok := s.d2Scope(w, r)
	if !ok {
		return
	}
	os, svc, env, err := s.d.D2.Target(ctx, org, project, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.runDatabaseBrowse(ctx, w, r, os, svc, env)
}
