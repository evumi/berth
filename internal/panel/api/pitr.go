package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/store"
)

// PostgreSQL point-in-time recovery (docs/API.md "Point-in-time recovery"). The service is
// always loaded through the org-scoped store first: another organization's id is "not found".

// pitrScope loads the service of the route through the org-scoped store, then the manager: an
// id of another organization is "not found" before anything else is said (hard rule 2).
func (s *server) pitrScope(w http.ResponseWriter, r *http.Request) (*backups.Manager, store.OrgStore, *core.Service, bool) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return nil, nil, nil, false
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("point-in-time recovery"))
		return nil, nil, nil, false
	}
	return s.d.P2.Backups, os, svc, true
}

// pitrError maps manager errors: a running restore or base backup is a conflict, the rest are
// the backups package's input errors.
func (s *server) pitrError(err error) error {
	if errors.Is(err, core.ErrConflict) && !errors.Is(err, core.ErrInvalid) {
		return conflict(conflictMessage(err))
	}
	return p2Error(err)
}

func conflictMessage(err error) string {
	// "a restore of this database is already running: conflict" -> without the sentinel.
	return strings.TrimSuffix(err.Error(), ": "+core.ErrConflict.Error())
}

func (s *server) getPitr(w http.ResponseWriter, r *http.Request) {
	m, os, svc, ok := s.pitrScope(w, r)
	if !ok {
		return
	}
	v, err := m.PitrView(r.Context(), os.OrgID(), svc.ID, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putPitr(w http.ResponseWriter, r *http.Request) {
	m, os, svc, ok := s.pitrScope(w, r)
	if !ok {
		return
	}
	var req struct {
		EnvironmentID string `json:"environment_id"`
		WindowDays    int    `json:"window_days"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	v, err := m.PitrEnable(r.Context(), os.OrgID(), svc.ID, backups.PitrEnableInput{EnvironmentID: req.EnvironmentID, WindowDays: req.WindowDays, By: s.user(r).ID})
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	s.audit(r, os, "database.pitr.enable", "service:"+svc.ID, map[string]any{"window_days": v.WindowDays})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deletePitr(w http.ResponseWriter, r *http.Request) {
	m, os, svc, ok := s.pitrScope(w, r)
	if !ok {
		return
	}
	v, err := m.PitrDisable(r.Context(), os.OrgID(), svc.ID, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	s.audit(r, os, "database.pitr.disable", "service:"+svc.ID, nil)
	writeJSON(w, http.StatusOK, v)
}

func (s *server) runPitrBase(w http.ResponseWriter, r *http.Request) {
	m, os, svc, ok := s.pitrScope(w, r)
	if !ok {
		return
	}
	b, err := m.PitrBaseRun(r.Context(), os.OrgID(), svc.ID, r.URL.Query().Get("environment"), s.user(r).ID)
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	s.audit(r, os, "database.pitr.base_backup", "service:"+svc.ID, map[string]any{"base_id": b.ID})
	writeJSON(w, http.StatusCreated, b)
}

func (s *server) restorePitr(w http.ResponseWriter, r *http.Request) {
	m, os, svc, ok := s.pitrScope(w, r)
	if !ok {
		return
	}
	var req struct {
		EnvironmentID string    `json:"environment_id"`
		TargetTime    time.Time `json:"target_time"`
		Name          string    `json:"name"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := m.PitrRestore(r.Context(), os.OrgID(), svc.ID, backups.PitrRestoreInput{EnvironmentID: req.EnvironmentID, TargetTime: req.TargetTime, Name: req.Name, By: s.user(r).ID})
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	s.audit(r, os, "database.pitr.restore", "service:"+svc.ID, map[string]any{"restore_id": v.ID, "new_service_id": v.NewServiceID, "target_time": v.TargetTime.UTC().Format(time.RFC3339Nano)})
	writeJSON(w, http.StatusAccepted, v)
}

func (s *server) getPitrRestore(w http.ResponseWriter, r *http.Request) {
	m, os, svc, ok := s.pitrScope(w, r)
	if !ok {
		return
	}
	v, err := m.PitrRestoreOf(r.Context(), os.OrgID(), chi.URLParam(r, "restore"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// A restore of another service of the org is not this service's.
	if v.SourceServiceID != svc.ID {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
