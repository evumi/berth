package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// Keys of a service's trusted gateway (docs/WAF.md "Trusted gateway"). The value is in the answer
// that creates the key and nowhere else.

type wafGatewayKeyMaker interface {
	CreateGatewayKey(ctx context.Context, os store.OrgStore, envID, serviceID, by string) (*store.WAFGatewayKey, string, error)
}

type gatewayKeyView struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environment_id"`
	ServiceID     string    `json:"service_id"`
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	// Key is the value; only in the answer that created it.
	Key string `json:"key,omitempty"`
}

func viewGatewayKey(k store.WAFGatewayKey) gatewayKeyView {
	return gatewayKeyView{ID: k.ID, EnvironmentID: k.EnvironmentID, ServiceID: k.ServiceID, CreatedBy: k.CreatedBy, CreatedAt: k.CreatedAt}
}

func (s *server) getWAFGatewayKeys(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	keys, err := s.org(r).WAFGatewayKeys(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items := make([]gatewayKeyView, 0, len(keys))
	for _, k := range keys {
		items = append(items, viewGatewayKey(k))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) createWAFGatewayKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.wafAvailable(w, r) {
		return
	}
	maker, ok := s.d.WAF.(wafGatewayKeyMaker)
	if !ok {
		s.writeError(w, r, unavailable("trusted gateways"))
		return
	}
	var in struct {
		EnvironmentID string `json:"environment_id"`
		ServiceID     string `json:"service_id"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os, project := s.org(r), chi.URLParam(r, "project")
	env, err := os.Environment(r.Context(), in.EnvironmentID)
	if err == nil && (env.ProjectID != project || env.Status == core.EnvDeleted) {
		err = core.ErrNotFound
	}
	if err == nil {
		err = s.projectService(r.Context(), os, project, in.ServiceID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	by := ""
	if u := s.user(r); u != nil {
		by = u.ID
	}
	k, value, err := maker.CreateGatewayKey(r.Context(), os, env.ID, in.ServiceID, by)
	if errors.Is(err, core.ErrConflict) {
		err = conflict("a service has at most two gateway keys in an environment; delete one first")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "project.waf.gateway_key_create", "project:"+project, map[string]any{"key": k.ID, "environment": env.ID, "service": in.ServiceID})
	s.routesChanged(r.Context())
	v := viewGatewayKey(*k)
	v.Key = value
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) deleteWAFGatewayKey(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os, project := s.org(r), chi.URLParam(r, "project")
	k, err := os.DeleteWAFGatewayKey(r.Context(), project, chi.URLParam(r, "key"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "project.waf.gateway_key_delete", "project:"+project, map[string]any{"key": k.ID, "environment": k.EnvironmentID, "service": k.ServiceID})
	s.routesChanged(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// projectService finds a service of the project; one of another project is not found.
func (s *server) projectService(ctx context.Context, os store.OrgStore, project, id string) error {
	svc, err := os.Service(ctx, id)
	if err != nil {
		return err
	}
	if svc.ProjectID != project {
		return core.ErrNotFound
	}
	return nil
}
