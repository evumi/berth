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

// Keys of an application's security events (docs/WAF.md "Events from the application"). The
// value is in the answer that creates the key and in the containers deployed after it.

type wafEventKeyMaker interface {
	CreateEventKey(ctx context.Context, os store.OrgStore, envID, by string) (*store.WAFEventKey, string, error)
}

type eventKeyView struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environment_id"`
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	// Key is the value; only in the answer that created it.
	Key string `json:"key,omitempty"`
}

func viewEventKey(k store.WAFEventKey) eventKeyView {
	return eventKeyView{ID: k.ID, EnvironmentID: k.EnvironmentID, CreatedBy: k.CreatedBy, CreatedAt: k.CreatedAt}
}

func (s *server) getWAFEventKeys(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	keys, err := s.org(r).WAFEventKeys(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items := make([]eventKeyView, 0, len(keys))
	for _, k := range keys {
		items = append(items, viewEventKey(k))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) createWAFEventKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.wafAvailable(w, r) {
		return
	}
	maker, ok := s.d.WAF.(wafEventKeyMaker)
	if !ok {
		s.writeError(w, r, unavailable("security events"))
		return
	}
	var in struct {
		EnvironmentID string `json:"environment_id"`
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
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	by := ""
	if u := s.user(r); u != nil {
		by = u.ID
	}
	k, value, err := maker.CreateEventKey(r.Context(), os, env.ID, by)
	if errors.Is(err, core.ErrConflict) {
		err = conflict("an environment has at most two security event keys; delete one first")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "project.waf.event_key_create", "project:"+project, map[string]any{"key": k.ID, "environment": env.ID})
	s.routesChanged(r.Context())
	v := viewEventKey(*k)
	v.Key = value
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) deleteWAFEventKey(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os, project := s.org(r), chi.URLParam(r, "project")
	k, err := os.DeleteWAFEventKey(r.Context(), project, chi.URLParam(r, "key"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "project.waf.event_key_delete", "project:"+project, map[string]any{"key": k.ID, "environment": k.EnvironmentID})
	s.routesChanged(r.Context())
	w.WriteHeader(http.StatusNoContent)
}
