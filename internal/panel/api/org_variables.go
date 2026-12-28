package api

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	maxOrgVariables     = 500
	maxOrgVariableScope = 200
)

// orgVariableSecrets is what the org variable handlers need from *secrets.Box. Values are
// encrypted and decrypted only there.
type orgVariableSecrets interface {
	EncryptOrgVariable(ctx context.Context, v *core.OrgVariable, value []byte) error
	RevealOrgVariable(ctx context.Context, os store.OrgStore, id string) (string, error)
}

// orgVariableView is the only shape an org variable leaves the server in: never the value.
type orgVariableView struct {
	ID         string    `json:"id"`
	Key        string    `json:"key"`
	Last4      string    `json:"last4"`
	BuildTime  bool      `json:"build_time"`
	Production bool      `json:"production"`
	Previews   bool      `json:"previews"`
	ProjectIDs []string  `json:"project_ids"`
	ServiceIDs []string  `json:"service_ids"`
	UpdatedAt  time.Time `json:"updated_at"`
	UpdatedBy  string    `json:"updated_by"`
}

func viewOrgVariable(v *core.OrgVariable) orgVariableView {
	p, sv := v.ProjectIDs, v.ServiceIDs
	if p == nil {
		p = []string{}
	}
	if sv == nil {
		sv = []string{}
	}
	return orgVariableView{ID: v.ID, Key: v.Key, Last4: v.Last4, BuildTime: v.BuildTime, Production: v.Production, Previews: v.Previews,
		ProjectIDs: p, ServiceIDs: sv, UpdatedAt: v.UpdatedAt, UpdatedBy: v.UpdatedBy}
}

// orgVariableTarget is one (service, environment) an org variable reaches. Overridden names
// the level whose variable of the same key wins ("service" or "environment"); a redeploy
// changes nothing there unless that value references the org variable.
type orgVariableTarget struct {
	ServiceID       string       `json:"service_id"`
	ServiceName     string       `json:"service_name"`
	ProjectID       string       `json:"project_id"`
	ProjectName     string       `json:"project_name"`
	EnvironmentID   string       `json:"environment_id"`
	EnvironmentName string       `json:"environment_name"`
	EnvironmentKind core.EnvKind `json:"environment_kind"`
	Live            bool         `json:"live"`
	OverriddenBy    string       `json:"overridden_by,omitempty"`
}

func (s *server) orgVariableBox(w http.ResponseWriter, r *http.Request) (orgVariableSecrets, bool) {
	b, ok := s.d.Secrets.(orgVariableSecrets)
	if !ok || s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return nil, false
	}
	return b, true
}

func (s *server) listOrgVariables(w http.ResponseWriter, r *http.Request) {
	vars, err := s.org(r).OrgVariables(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]orgVariableView, len(vars))
	for i := range vars {
		out[i] = viewOrgVariable(&vars[i])
	}
	writeJSON(w, http.StatusOK, items(out))
}

type orgVariableReq struct {
	Key        string    `json:"key"`
	Value      *string   `json:"value"`
	BuildTime  *bool     `json:"build_time"`
	Production *bool     `json:"production"`
	Previews   *bool     `json:"previews"`
	ProjectIDs *[]string `json:"project_ids"`
	ServiceIDs *[]string `json:"service_ids"`
}

// apply validates req and writes it over v. A scope list naming another org's project or
// service is "not found" (the store loads each through this org).
func (req *orgVariableReq) apply(ctx context.Context, os store.OrgStore, v *core.OrgVariable) error {
	before := *v
	if req.Value != nil && len(*req.Value) > maxValueLen {
		return invalid("value", "values are limited to 64 KiB")
	}
	if req.BuildTime != nil {
		v.BuildTime = *req.BuildTime
	}
	if req.Production != nil {
		v.Production = *req.Production
	}
	if req.Previews != nil {
		v.Previews = *req.Previews
	}
	for _, l := range []struct {
		field string
		in    *[]string
		out   *[]string
	}{{"project_ids", req.ProjectIDs, &v.ProjectIDs}, {"service_ids", req.ServiceIDs, &v.ServiceIDs}} {
		if l.in == nil {
			continue
		}
		if len(*l.in) > maxOrgVariableScope {
			return invalid(l.field, l.field+" lists at most "+itoa(maxOrgVariableScope)+" IDs")
		}
		seen, ids := map[string]bool{}, []string{}
		for _, id := range *l.in {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		sort.Strings(ids)
		*l.out = ids
	}
	// Only ids this request adds are checked: a stored id whose service or project was
	// deleted since stays in the scope (never widening it) and never blocks a rotation.
	had := map[string]bool{}
	for _, id := range append(append([]string{}, before.ProjectIDs...), before.ServiceIDs...) {
		had[id] = true
	}
	uo := userOrg{os}
	for _, id := range v.ServiceIDs {
		if had[id] {
			continue
		}
		svc, err := uo.Service(ctx, id)
		if err != nil {
			return err
		}
		if svc.Source.Type == core.SourceDatabase {
			return invalid("service_ids", "database services do not inherit org variables")
		}
	}
	for _, id := range v.ProjectIDs {
		if had[id] {
			continue
		}
		if _, err := os.Project(ctx, id); err != nil {
			return err
		}
	}
	if !v.Production && !v.Previews {
		return invalid("production", "an org variable must apply to production, previews or both")
	}
	return nil
}

func (s *server) createOrgVariable(w http.ResponseWriter, r *http.Request) {
	box, ok := s.orgVariableBox(w, r)
	if !ok {
		return
	}
	var req orgVariableReq
	if err := decode(w, r, &req, variablesBodySize); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !validVarKey(req.Key) {
		s.writeError(w, r, invalid("key", varKeyErrMessage))
		return
	}
	if req.Value == nil {
		s.writeError(w, r, invalid("value", "value is required"))
		return
	}
	s.saveOrgVariable(w, r, box, &req, "", http.StatusCreated)
}

func (s *server) patchOrgVariable(w http.ResponseWriter, r *http.Request) {
	box, ok := s.orgVariableBox(w, r)
	if !ok {
		return
	}
	var req orgVariableReq
	if err := decode(w, r, &req, variablesBodySize); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.saveOrgVariable(w, r, box, &req, chi.URLParam(r, "variable"), http.StatusOK)
}

// saveOrgVariable creates (id "") or updates one org variable in a transaction, so a PATCH
// racing a delete is "not found" instead of re-inserting the row, and the per-org limit is
// checked against the rows the write sees. affected is the union of the targets before and
// after the write: narrowing the scope still offers to redeploy the targets that lose it.
func (s *server) saveOrgVariable(w http.ResponseWriter, r *http.Request, box orgVariableSecrets, req *orgVariableReq, id string, status int) {
	ctx, os := r.Context(), s.org(r)
	var v *core.OrgVariable
	var prev *core.OrgVariable
	err := s.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		if id != "" {
			cur, err := tos.OrgVariable(ctx, id)
			if err != nil {
				return err
			}
			if req.Key != "" && req.Key != cur.Key {
				return invalid("key", "the key of an org variable cannot change; create a new one")
			}
			v = cur
		} else {
			all, err := tos.OrgVariables(ctx)
			if err != nil {
				return err
			}
			// Creating with a key that exists replaces it, like PUT .../variables.
			v = &core.OrgVariable{OrgID: os.OrgID(), Key: req.Key, Production: true}
			for i := range all {
				if all[i].Key == req.Key {
					v = &all[i]
				}
			}
			if v.ID == "" && len(all) >= maxOrgVariables {
				return conflict("an organization holds at most " + itoa(maxOrgVariables) + " org variables")
			}
		}
		if v.ID != "" {
			cp := *v
			cp.ProjectIDs = append([]string(nil), v.ProjectIDs...)
			cp.ServiceIDs = append([]string(nil), v.ServiceIDs...)
			prev = &cp
		}
		if err := req.apply(ctx, tos, v); err != nil {
			return err
		}
		if req.Value != nil {
			if err := box.EncryptOrgVariable(ctx, v, []byte(*req.Value)); err != nil {
				return err
			}
		}
		v.UpdatedBy, v.UpdatedAt = s.user(r).ID, s.now()
		return tos.SetOrgVariable(ctx, v)
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "org_variable.set", "org_variable:"+v.ID, map[string]any{"key": v.Key, "value_changed": req.Value != nil,
		"production": v.Production, "previews": v.Previews, "project_ids": v.ProjectIDs, "service_ids": v.ServiceIDs, "build_time": v.BuildTime})
	affected, err := orgVariableAffectedTargets(ctx, os, prev, v)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, status, map[string]any{"variable": viewOrgVariable(v), "affected": affected})
}

func (s *server) deleteOrgVariable(w http.ResponseWriter, r *http.Request) {
	ctx, os := r.Context(), s.org(r)
	v, err := os.OrgVariable(ctx, chi.URLParam(r, "variable"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// The targets are read before the row goes, so the client can offer the redeploy.
	targets, err := orgVariableTargets(ctx, os, v)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.DeleteOrgVariable(ctx, v.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "org_variable.delete", "org_variable:"+v.ID, map[string]any{"key": v.Key})
	writeJSON(w, http.StatusOK, map[string]any{"affected": targets})
}

func (s *server) orgVariableAffected(w http.ResponseWriter, r *http.Request) {
	ctx, os := r.Context(), s.org(r)
	v, err := os.OrgVariable(ctx, chi.URLParam(r, "variable"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	targets, err := orgVariableTargets(ctx, os, v)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(targets))
}

func (s *server) revealOrgVariable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, os := r.Context(), s.org(r)
	box, ok := s.orgVariableBox(w, r)
	if !ok {
		return
	}
	v, err := os.OrgVariable(ctx, chi.URLParam(r, "variable"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if ok, wait := s.reveals.allow(s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many reveals; try again in a few minutes"})
		return
	}
	value, err := box.RevealOrgVariable(ctx, os, v.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := audit.Record(ctx, os, s.user(r).ID, "org_variable.revealed", "org_variable:"+v.ID, map[string]any{"key": v.Key}); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": v.ID, "value": value})
}

// inheritedVariable is an org variable as one service sees it in one environment: metadata,
// and which level overrides it there.
type inheritedVariable struct {
	orgVariableView
	OverriddenBy string `json:"overridden_by,omitempty"`
}

// inheritedVariables lists the org variables that reach a service in an environment, for the
// service's variables page. Metadata only.
func (s *server) inheritedVariables(w http.ResponseWriter, r *http.Request) {
	ctx, os := r.Context(), s.org(r)
	// Platform services are hidden (userOrg); no environment means production.
	svc, env, err := s.serviceEnv(ctx, r, userOrg{os})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	all, err := os.OrgVariables(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	vars, err := os.Variables(ctx, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	over := overrides(vars, svc.ID)
	out := []inheritedVariable{}
	for i := range all {
		if all[i].AppliesTo(env, svc) {
			v := viewOrgVariable(&all[i])
			if s.isRestricted(r) {
				if len(v.ProjectIDs) > 0 {
					kept := make([]string, 0, len(v.ProjectIDs))
					for _, pid := range v.ProjectIDs {
						if s.canSeeProject(r, pid) {
							kept = append(kept, pid)
						}
					}
					v.ProjectIDs = kept
				}
				if len(v.ServiceIDs) > 0 {
					kept := make([]string, 0, len(v.ServiceIDs))
					for _, sid := range v.ServiceIDs {
						if _, err := os.Service(ctx, sid); err == nil {
							kept = append(kept, sid)
						}
					}
					v.ServiceIDs = kept
				}
			}
			out = append(out, inheritedVariable{v, over[all[i].Key]})
		}
	}
	writeJSON(w, http.StatusOK, items(out))
}

// overrides maps each key an environment's variables set for serviceID to the level that sets
// it, the service's own value winning over an env-wide one.
func overrides(vars []core.Variable, serviceID string) map[string]string {
	out := map[string]string{}
	for _, v := range vars {
		switch {
		case v.ServiceID == serviceID:
			out[v.Key] = "service"
		case v.ServiceID == "" && out[v.Key] == "":
			out[v.Key] = "environment"
		}
	}
	return out
}

// overrideForKey reports whether a closer variable overrides key for serviceID without
// allocating a full overrides map.
func overrideForKey(vars []core.Variable, serviceID, key string) string {
	over := ""
	for i := range vars {
		v := &vars[i]
		if v.Key != key {
			continue
		}
		if v.ServiceID == serviceID {
			return "service"
		}
		if v.ServiceID == "" {
			over = "environment"
		}
	}
	return over
}

// orgVariableTargets lists every (service, environment) of the org that v reaches, with
// whether a deployment is live there and whether a closer variable overrides it.
func orgVariableTargets(ctx context.Context, os store.OrgStore, v *core.OrgVariable) ([]orgVariableTarget, error) {
	return orgVariableAffectedTargets(ctx, os, nil, v)
}

// orgVariableAffectedTargets computes the union of targets reached by prev (optional) and cur
// in a single pass outside any write transaction.
func orgVariableAffectedTargets(ctx context.Context, os store.OrgStore, prev, cur *core.OrgVariable) ([]orgVariableTarget, error) {
	projects, err := os.Projects(ctx)
	if err != nil {
		return nil, err
	}
	if len(projects) == 0 {
		return []orgVariableTarget{}, nil
	}
	projNames := make(map[string]string, len(projects))
	for _, p := range projects {
		projNames[p.ID] = p.Name
	}
	allSvcs, err := os.OrgServices(ctx)
	if err != nil {
		return nil, err
	}
	svcsByProj := map[string][]core.Service{}
	for _, svc := range allSvcs {
		if svc.Platform != "" && svc.Platform != core.PlatformD2 {
			continue
		}
		if _, ok := projNames[svc.ProjectID]; !ok {
			continue
		}
		svcsByProj[svc.ProjectID] = append(svcsByProj[svc.ProjectID], svc)
	}
	allEnvs, err := os.OrgEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	envsByProj := map[string][]core.Environment{}
	for _, e := range allEnvs {
		if _, ok := projNames[e.ProjectID]; !ok {
			continue
		}
		envsByProj[e.ProjectID] = append(envsByProj[e.ProjectID], e)
	}
	liveDeps, err := os.OrgLiveDeployments(ctx)
	if err != nil {
		return nil, err
	}
	liveSet := make(map[[2]string]bool, len(liveDeps))
	for _, d := range liveDeps {
		liveSet[[2]string{d.ServiceID, d.EnvironmentID}] = true
	}

	out := []orgVariableTarget{}
	for _, p := range projects {
		svcs := svcsByProj[p.ID]
		if len(svcs) == 0 {
			continue
		}
		envs := envsByProj[p.ID]
		for ei := range envs {
			e := &envs[ei]
			var vars []core.Variable
			loaded := false
			for si := range svcs {
				svc := &svcs[si]
				if !cur.AppliesTo(e, svc) && (prev == nil || !prev.AppliesTo(e, svc)) {
					continue
				}
				if !loaded {
					if vars, err = os.Variables(ctx, e.ID); err != nil {
						return nil, err
					}
					loaded = true
				}
				out = append(out, orgVariableTarget{
					ServiceID: svc.ID, ServiceName: svc.Name, ProjectID: p.ID, ProjectName: p.Name,
					EnvironmentID: e.ID, EnvironmentName: e.Name, EnvironmentKind: e.Kind,
					Live:         liveSet[[2]string{svc.ID, e.ID}],
					OverriddenBy: overrideForKey(vars, svc.ID, cur.Key),
				})
			}
		}
	}
	return out, nil
}
