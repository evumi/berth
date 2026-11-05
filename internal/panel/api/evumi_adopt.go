package api

import (
	"maps"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/templates"
)

// Adopting a hand-installed Evumi (templates/evumi_adopt.go): GET reads the state, POST writes
// the configuration the running services already use. It decides where analytics data is read
// from on the next deployment, so POST is for owners only.

func (s *server) loadEvumiAdoption(r *http.Request, os store.OrgStore) (*templates.EvumiAdoption, error) {
	rs, ok := s.d.Secrets.(templates.SettingsResolver)
	if !ok {
		return nil, unavailable("reading service settings")
	}
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		return nil, err
	}
	return templates.DetectEvumi(r.Context(), os, p.ID, rs)
}

func (s *server) getEvumiAdoption(w http.ResponseWriter, r *http.Request) {
	a, err := s.loadEvumiAdoption(r, s.org(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

type evumiAdoptReq struct {
	// What the owner reviewed: adoption runs only if the state still matches exactly.
	AppID       string   `json:"app_service_id"`
	AnalyticsID string   `json:"analytics_service_id"`
	Changes     []string `json:"changes"`
}

func (s *server) postEvumiAdoption(w http.ResponseWriter, r *http.Request) {
	ctx, os := r.Context(), s.org(r)
	var req evumiAdoptReq
	if err := decode(w, r, &req, 4<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Detected under the lock that service updates take, so no edit lands between the check
	// and the write.
	unlock := lockQuota(os.OrgID())
	a, err := s.loadEvumiAdoption(r, os)
	if err == nil {
		switch {
		case a.State != templates.AdoptPending:
			err = conflict("this Evumi installation is " + a.State + ", not ready to adopt")
		case a.AppID != req.AppID || a.AnalyticsID != req.AnalyticsID || !slices.Equal(a.Changes, req.Changes):
			err = conflict("the installation changed since it was reviewed; review it again")
		}
	}
	var vars []*core.Variable
	if err == nil {
		vars, err = s.adoptionVariables(r, os, a)
	}
	if err == nil {
		err = s.d.Store.Tx(ctx, func(st store.Store) error {
			tos := st.Org(os.OrgID())
			for _, v := range vars {
				if err := tos.SetVariable(ctx, v); err != nil {
					return err
				}
			}
			if a.Analytics != nil {
				if err := tos.UpdateService(ctx, a.Analytics); err != nil {
					return err
				}
			}
			if a.App != nil {
				return tos.UpdateService(ctx, a.App)
			}
			return nil
		})
	}
	unlock()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "evumi.adopt", "service:"+a.AnalyticsID, map[string]any{"app_service_id": a.AppID, "protocol": a.Protocol,
		"storage": a.Storage, "mount_path": a.MountPath, "volume": a.Volume, "changes": a.Changes, "variable_keys": slices.Sorted(maps.Keys(a.Variables))})
	after, err := s.loadEvumiAdoption(r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, after)
}

// adoptionVariables encrypts the project variables adoption adds in production.
func (s *server) adoptionVariables(r *http.Request, os store.OrgStore, a *templates.EvumiAdoption) ([]*core.Variable, error) {
	if len(a.Variables) == 0 {
		return nil, nil
	}
	var out []*core.Variable
	for _, key := range slices.Sorted(maps.Keys(a.Variables)) {
		v := &core.Variable{ID: ids.New(ids.Variable), OrgID: os.OrgID(), ProjectID: a.ProjectID, EnvironmentID: a.EnvironmentID, Key: key, UpdatedBy: s.user(r).ID, UpdatedAt: s.now()}
		if err := s.d.Secrets.EncryptVariable(r.Context(), v, []byte(a.Variables[key])); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
