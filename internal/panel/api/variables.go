package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	maxValueLen     = 64 << 10
	maxVariablesReq = 500
)

// variableView is the only shape a variable leaves the server in: never the value.
type variableView struct {
	ID        string    `json:"id"`
	Key       string    `json:"key"`
	Last4     string    `json:"last4"`
	ServiceID string    `json:"service_id"`
	BuildTime bool      `json:"build_time"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

func viewVariable(v *core.Variable) variableView {
	return variableView{ID: v.ID, Key: v.Key, Last4: v.Last4, ServiceID: v.ServiceID, BuildTime: v.BuildTime, UpdatedAt: v.UpdatedAt, UpdatedBy: v.UpdatedBy}
}

func (s *server) listVariables(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	env, err := os.Environment(r.Context(), chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	vars, err := os.Variables(r.Context(), env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]variableView, len(vars))
	for i := range vars {
		out[i] = viewVariable(&vars[i])
	}
	writeJSON(w, http.StatusOK, items(out))
}

type putVariablesReq struct {
	Items []struct {
		Key       string  `json:"key"`
		Value     *string `json:"value"`
		ServiceID string  `json:"service_id"`
		BuildTime bool    `json:"build_time"`
	} `json:"items"`
}

// serviceInProject loads a service of this org that belongs to projectID.
func serviceInProject(ctx context.Context, os store.OrgStore, serviceID, projectID string) error {
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if svc.ProjectID != projectID {
		return notFound("service")
	}
	return nil
}

func (s *server) putVariables(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	os := s.org(r)
	env, err := os.Environment(ctx, chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req putVariablesReq
	if err := decode(w, r, &req, variablesBodySize); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Items) == 0 || len(req.Items) > maxVariablesReq {
		s.writeError(w, r, invalid("items", "items must hold 1 to "+itoa(maxVariablesReq)+" variables"))
		return
	}
	seen := map[[2]string]bool{}
	checkedServices := map[string]bool{}
	for i, it := range req.Items {
		f := "items[" + itoa(i) + "]"
		switch {
		case !validVarKey(it.Key):
			s.writeError(w, r, invalid(f+".key", varKeyErrMessage))
			return
		case it.Value == nil:
			s.writeError(w, r, invalid(f+".value", "value is required"))
			return
		case len(*it.Value) > maxValueLen:
			s.writeError(w, r, invalid(f+".value", "values are limited to 64 KiB"))
			return
		case seen[[2]string{it.ServiceID, it.Key}]:
			s.writeError(w, r, invalid(f+".key", "duplicate key "+it.Key))
			return
		}
		seen[[2]string{it.ServiceID, it.Key}] = true
		if it.ServiceID != "" && !checkedServices[it.ServiceID] {
			if err := serviceInProject(ctx, os, it.ServiceID, env.ProjectID); err != nil {
				s.writeError(w, r, err)
				return
			}
			checkedServices[it.ServiceID] = true
		}
		if it.Key == databases.EnvPGDATA {
			if err := checkPGDATAVariable(ctx, os, env.ProjectID, it.ServiceID, *it.Value, f+".value"); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		if err := checkDatabaseCredentialVariable(ctx, os, env.ProjectID, it.ServiceID, it.Key, *it.Value, f+".value"); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	user := s.user(r).ID
	now := s.now()
	prepared := make([]*core.Variable, 0, len(req.Items))
	for _, it := range req.Items {
		v := &core.Variable{OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, ServiceID: it.ServiceID,
			Key: it.Key, BuildTime: it.BuildTime, UpdatedBy: user, UpdatedAt: now}
		if err := s.d.Secrets.EncryptVariable(ctx, v, []byte(*it.Value)); err != nil {
			s.writeError(w, r, err)
			return
		}
		prepared = append(prepared, v)
	}
	out := make([]variableView, 0, len(prepared))
	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		for _, v := range prepared {
			if err := tos.SetVariable(ctx, v); err != nil {
				return err
			}
			view := viewVariable(v)
			if err := audit.Record(ctx, tos, user, "variable.set", "variable:"+view.ID, map[string]any{"key": view.Key, "environment_id": env.ID, "service_id": view.ServiceID}); err != nil {
				return err
			}
			out = append(out, view)
		}
		return nil
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) deleteVariable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	id := chi.URLParam(r, "variable")
	v, err := os.Variable(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := os.Environment(ctx, v.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.DeleteVariable(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "variable.delete", "variable:"+id, map[string]any{"key": v.Key, "environment_id": env.ID})
	noContent(w)
}

type copyVariablesReq struct {
	FromEnvironment string   `json:"from_environment"`
	FromService     string   `json:"from_service_id,omitempty"`
	ToService       string   `json:"to_service_id,omitempty"`
	Keys            []string `json:"keys"`
}

// copyVariables re-encrypts selected keys from one environment into another of the same
// project. Values never leave the server; this is the explicit copy that rule 7 requires
// before a preview sees production values.
func (s *server) copyVariables(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	os := s.org(r)
	to, err := os.Environment(ctx, chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, to); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req copyVariablesReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Keys) == 0 || len(req.Keys) > maxVariablesReq {
		s.writeError(w, r, invalid("keys", "keys must list 1 to "+itoa(maxVariablesReq)+" keys"))
		return
	}
	want := map[string]bool{}
	for _, k := range req.Keys {
		if !validVarKey(k) {
			s.writeError(w, r, invalid("keys", "invalid key "+k))
			return
		}
		want[k] = true
	}
	from, err := os.Environment(ctx, req.FromEnvironment)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if from.ProjectID != to.ProjectID {
		s.writeError(w, r, notFound("environment"))
		return
	}
	// Copying out of production transfers production secret values into another environment;
	// roles without production secret reveal (e.g. QA) must not exfiltrate them into preview.
	if from.Kind == core.EnvProduction {
		if err := s.checkEnvReveal(r, from); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	serviceCopy := req.FromService != "" || req.ToService != ""
	if serviceCopy && (req.FromService == "" || req.ToService == "") {
		s.writeError(w, r, invalid("from_service_id", "source and target service IDs are required together"))
		return
	}
	if from.ID == to.ID && (!serviceCopy || req.FromService == req.ToService) {
		s.writeError(w, r, invalid("from_environment", "source and target variable scopes are the same"))
		return
	}
	found := map[string]bool{}
	out := []variableView{}
	user := s.user(r).ID
	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		tos := userOrg{st.Org(os.OrgID())}
		if serviceCopy {
			if err := serviceInProject(ctx, tos, req.FromService, from.ProjectID); err != nil {
				return err
			}
			if err := serviceInProject(ctx, tos, req.ToService, to.ProjectID); err != nil {
				return err
			}
		}
		src, err := tos.Variables(ctx, from.ID)
		if err != nil {
			return err
		}
		if serviceCopy {
			// Match runtime resolution: a service override wins over an environment-wide value.
			selected := map[string]core.Variable{}
			for _, v := range src {
				if !want[v.Key] || v.ServiceID != "" && v.ServiceID != req.FromService {
					continue
				}
				previous, exists := selected[v.Key]
				if !exists || previous.ServiceID == "" {
					selected[v.Key] = v
				}
			}
			src = nil
			for _, key := range req.Keys {
				if v, found := selected[key]; found {
					src = append(src, v)
					delete(selected, key)
				}
			}
		}
		for i := range src {
			v := &src[i]
			if !want[v.Key] {
				continue
			}
			found[v.Key] = true
			targetService := v.ServiceID
			if serviceCopy {
				targetService = req.ToService
			}
			dst := &core.Variable{OrgID: os.OrgID(), ProjectID: to.ProjectID, EnvironmentID: to.ID, ServiceID: targetService,
				Key: v.Key, BuildTime: v.BuildTime, UpdatedBy: user, UpdatedAt: s.now()}
			if err := s.d.Secrets.Reencrypt(ctx, v, dst); err != nil {
				return err
			}
			if err := tos.SetVariable(ctx, dst); err != nil {
				return err
			}
			out = append(out, viewVariable(dst))
		}
		return nil
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	missing := []string{}
	for _, k := range req.Keys {
		if !found[k] {
			missing = append(missing, k)
		}
	}
	metadata := map[string]any{"from_environment": from.ID, "keys": req.Keys}
	if serviceCopy {
		metadata["from_service_id"], metadata["to_service_id"] = req.FromService, req.ToService
	}
	s.audit(r, os, "variable.copy", "environment:"+to.ID, metadata)
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "next": "", "copied": len(out), "missing": missing})
}
