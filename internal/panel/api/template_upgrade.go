package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/templates"
)

// The Evumi multi-node upgrade (templates/evumi_upgrade.go): GET reads the steps, POST runs the
// next one. Running a step changes where data lives, so it is for owners only.
func (s *server) templateUpgradeRoutes(r chi.Router) {
	r.Get("/projects/{project}/template/upgrade", s.getTemplateUpgrade)
	r.With(s.mw.RequireRole(core.RoleOwner)).Post("/projects/{project}/template/upgrade", s.postTemplateUpgrade)
	r.Get("/projects/{project}/evumi/adoption", s.getEvumiAdoption)
	r.With(s.mw.RequireRole(core.RoleOwner)).Post("/projects/{project}/evumi/adoption", s.postEvumiAdoption)
}

func (s *server) loadTemplateUpgrade(r *http.Request, os store.OrgStore) (*templates.EvumiUpgrade, error) {
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		return nil, err
	}
	return templates.PlanEvumiUpgrade(r.Context(), os, p.ID)
}

func (s *server) getTemplateUpgrade(w http.ResponseWriter, r *http.Request) {
	u, err := s.loadTemplateUpgrade(r, s.org(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

type templateUpgradeReq struct {
	DryRun bool   `json:"dry_run"`
	Step   string `json:"step"`
	// Variables holds values for the missing settings without a default (variables step).
	Variables map[string]string `json:"variables"`
	// Analytics names where a volume installation's DuckDB data was migrated (analytics step).
	Analytics *struct {
		Bucket          string `json:"bucket"`
		Endpoint        string `json:"endpoint"`
		Region          string `json:"region"`
		Prefix          string `json:"prefix"`
		ConfirmMigrated bool   `json:"confirm_migrated"`
	} `json:"analytics"`
}

// upgradeChange describes what a step does, without any variable value.
type upgradeChange struct {
	Step          string   `json:"step"`
	ServiceID     string   `json:"service_id,omitempty"`
	Image         string   `json:"image,omitempty"`
	Replicas      int      `json:"replicas,omitempty"`
	Strategy      string   `json:"strategy,omitempty"`
	RemoveVolumes []string `json:"remove_volumes,omitempty"`
	Storage       string   `json:"storage,omitempty"`
	AddVariables  []string `json:"add_variables,omitempty"`
	// CopyVariables are service settings set from project settings (target -> source key).
	CopyVariables map[string]string `json:"copy_variables,omitempty"`
	DeploymentID  string            `json:"deployment_id,omitempty"`
}

type templateUpgradeResp struct {
	Upgrade *templates.EvumiUpgrade `json:"upgrade"`
	Change  upgradeChange           `json:"change"`
}

func (s *server) postTemplateUpgrade(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	os := s.org(r)
	var req templateUpgradeReq
	if err := decode(w, r, &req, variablesBodySize); err != nil {
		s.writeError(w, r, err)
		return
	}
	u, err := s.loadTemplateUpgrade(r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if u.Release == nil {
		s.writeError(w, r, conflict("no reviewed multi-node Evumi release is available yet"))
		return
	}
	if !u.Runnable(req.Step) {
		// Names the step the caller saw, so a stale page or a double click runs nothing.
		s.writeError(w, r, conflict("the next upgrade step is "+orNone(u.Next)+", not "+orNone(req.Step)))
		return
	}
	env, user := u.Environment, s.user(r).ID
	step := req.Step
	change := upgradeChange{Step: step}
	var next *core.Service
	var vars []*core.Variable
	copies := map[*core.Variable]string{}

	if step == templates.StepAppSeed || step == templates.StepAppSpread || step == templates.StepAnalytics {
		if err := s.instanceProxiesEverywhere(ctx); err != nil {
			s.writeError(w, r, err)
			return
		}
	}

	switch step {
	case templates.StepRedis:
		svc := templates.LeaseRedis(u.Redis)
		next = &svc
	case templates.StepVariables:
		for key := range req.Variables {
			if !slices.Contains(u.MissingVariables, key) {
				s.writeError(w, r, invalid("variables."+key, key+" is already set or not an upgrade setting; the upgrade never replaces a value"))
				return
			}
		}
		given := map[string]string{}
		for _, lv := range templates.LeaseVariables {
			if !slices.Contains(u.MissingVariables, lv.Key) {
				continue
			}
			value := req.Variables[lv.Key]
			if value == "" {
				value = lv.Default
			}
			if value == "" {
				s.writeError(w, r, invalid("variables."+lv.Key, lv.Key+" is required"))
				return
			}
			if len(value) > maxValueLen {
				s.writeError(w, r, invalid("variables."+lv.Key, "values are limited to 64 KiB"))
				return
			}
			given[lv.Key] = value
			v := &core.Variable{ID: ids.New(ids.Variable), OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, Key: lv.Key, UpdatedBy: user, UpdatedAt: s.now()}
			if err := s.d.Secrets.EncryptVariable(ctx, v, []byte(value)); err != nil {
				s.writeError(w, r, err)
				return
			}
			vars = append(vars, v)
			change.AddVariables = append(change.AddVariables, lv.Key)
		}
		if b, e := given["EVUMI_S3_BUCKET"], given["EVUMI_S3_ENDPOINT"]; b != "" && e != "" {
			// The same bucket, endpoint and prefix rules as DuckDB object storage.
			probe := core.Service{DuckDB: &core.DuckDB{Storage: core.DuckDBStorageR2, R2: &core.DuckDBR2{Bucket: b, Endpoint: e, Region: given["EVUMI_S3_REGION"], Prefix: orDefault(given["EVUMI_S3_PREFIX"], "evumi")}}}
			if err := duckdb.Normalize(&probe); err != nil {
				var ie *duckdb.InvalidError
				if errors.As(err, &ie) {
					err = invalid("variables", "EVUMI_S3_*: "+ie.Message)
				}
				s.writeError(w, r, err)
				return
			}
		}
	case templates.StepAppSeed, templates.StepAppSpread:
		svc := templates.LeaseApp(u.App, u.Release, step)
		next = &svc
		if step == templates.StepAppSeed && !u.Ownership {
			// With the app's first lease deployment, in the same transaction.
			v := &core.Variable{ID: ids.New(ids.Variable), OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, Key: duckdb.OwnershipKey, UpdatedBy: user, UpdatedAt: s.now()}
			if err := s.d.Secrets.EncryptVariable(ctx, v, []byte(templates.OwnershipVariable)); err != nil {
				s.writeError(w, r, err)
				return
			}
			vars = append(vars, v)
			change.AddVariables = append(change.AddVariables, duckdb.OwnershipKey)
		}
		for _, v := range u.App.Volumes {
			if step == templates.StepAppSpread {
				change.RemoveVolumes = append(change.RemoveVolumes, v.Name)
			}
		}
	case templates.StepAnalytics:
		r2 := u.Analytics.DuckDB.R2
		if u.AnalyticsStorage != core.DuckDBStorageR2 {
			a := req.Analytics
			if a == nil || !a.ConfirmMigrated {
				s.writeError(w, r, invalid("analytics.confirm_migrated", "analytics keeps DuckDB on a volume: migrate it to object storage first (native migration), then confirm where it went"))
				return
			}
			if strings.HasSuffix(strings.TrimRight(a.Prefix, "/"), "/production") {
				// Berth appends /production itself; this prefix would open an empty database.
				s.writeError(w, r, invalid("analytics.prefix", "give the base prefix without /production: Berth appends it"))
				return
			}
			r2 = &core.DuckDBR2{Bucket: a.Bucket, Endpoint: a.Endpoint, Region: a.Region, Prefix: a.Prefix}
			scoped, err := os.Variables(ctx, env.ID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			// The data now lives in object storage; its credentials are the project's.
			for target, source := range templates.AnalyticsCredentials {
				if slices.ContainsFunc(scoped, func(v core.Variable) bool { return v.ServiceID == u.Analytics.ID && v.Key == target }) {
					s.writeError(w, r, conflict("analytics already has its own "+target+"; the upgrade never replaces a value"))
					return
				}
				v := &core.Variable{ID: ids.New(ids.Variable), OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, ServiceID: u.Analytics.ID, Key: target, UpdatedBy: user, UpdatedAt: s.now()}
				copies[v] = source
				if change.CopyVariables == nil {
					change.CopyVariables = map[string]string{}
				}
				change.CopyVariables[target] = source
			}
		}
		svc := templates.LeaseAnalytics(u.Analytics, u.Release, r2)
		if duckdb.Locked(u.Analytics.DuckDB, svc.DuckDB) && !duckdb.LeaseUpgrade(u.Analytics.DuckDB, svc.DuckDB) && u.Analytics.DuckDB.Handoff != duckdb.LeaseHandoff {
			s.writeError(w, r, conflict("analytics storage cannot move this way"))
			return
		}
		next = &svc
		for _, v := range u.Analytics.Volumes {
			change.RemoveVolumes = append(change.RemoveVolumes, v.Name)
		}
	}
	// After the request's own checks, before anything commits.
	if step == templates.StepAppSpread || step == templates.StepAnalytics {
		if err := s.leaseSettingsReady(ctx, os, u, step); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if next != nil {
		next.Defaults()
		if err := s.normalize(next); err != nil {
			s.writeError(w, r, err)
			return
		}
		change.ServiceID, change.Image, change.Replicas, change.Strategy = next.ID, next.Source.Image, next.Replicas, string(next.Strategy)
		if next.DuckDB != nil {
			change.Storage = next.DuckDB.Storage
		}
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, templateUpgradeResp{Upgrade: u, Change: change})
		return
	}

	if len(copies) > 0 {
		scoped, err := os.Variables(ctx, env.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for dst, source := range copies {
			i := slices.IndexFunc(scoped, func(v core.Variable) bool { return v.ServiceID == "" && v.Key == source })
			if i < 0 {
				s.writeError(w, r, conflict(source+" is missing from the production project settings"))
				return
			}
			if err := s.d.Secrets.Reencrypt(ctx, &scoped[i], dst); err != nil {
				s.writeError(w, r, err)
				return
			}
			vars = append(vars, dst)
		}
	}
	unlock := lockQuota(os.OrgID())
	// Planned again under the lock: of two requests for the same step, the second finds it
	// applied and runs nothing.
	err = nil
	if again, perr := s.loadTemplateUpgrade(r, os); perr != nil {
		err = perr
	} else if !again.Runnable(step) {
		err = conflict("the next upgrade step is " + orNone(again.Next) + ", not " + orNone(req.Step))
	}
	if err == nil && next != nil {
		err = s.checkQuota(ctx, os, next, false)
	}
	if err == nil && next != nil {
		err = s.checkDeployQuota(ctx, os, next.ID)
	}
	var d *core.Deployment
	if err == nil {
		// The new configuration and its deployment commit together: a step whose service changed
		// always has a deployment of that change, so its state cannot read as done from an older one.
		// Under the lock too, so a second request already sees this deployment.
		err = s.d.Store.Tx(ctx, func(st store.Store) error {
			tos := st.Org(os.OrgID())
			for _, v := range vars {
				if err := tos.SetVariable(ctx, v); err != nil {
					return err
				}
			}
			if next == nil {
				return nil
			}
			if err := tos.UpdateService(ctx, next); err != nil {
				return err
			}
			d = &core.Deployment{ServiceID: next.ID, EnvironmentID: env.ID, Trigger: "manual", CreatedBy: user}
			return s.queueDeployment(ctx, tos, d)
		})
	}
	if err == nil && d != nil {
		change.DeploymentID = d.ID
		s.kick()
	}
	unlock()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	keys := make([]string, 0, len(vars))
	for _, v := range vars {
		keys = append(keys, v.Key)
	}
	s.audit(r, os, "template.upgrade", "project:"+env.ProjectID, map[string]any{"template": "evumi", "release": u.Release.Version, "step": change.Step,
		"service_id": change.ServiceID, "variable_keys": keys, "remove_volumes": change.RemoveVolumes})
	after, err := s.loadTemplateUpgrade(r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, templateUpgradeResp{Upgrade: after, Change: change})
}

// instanceProxies is the agent capability the lease steps need (*agentsrv.Registry).
type instanceProxies interface {
	SupportsInstanceProxies(nodeID string) bool
}

// instanceProxiesEverywhere fails closed unless every online node's agent keeps instance aliases
// in proxies of their own: an older agent drops them, so a lease holder elsewhere is unreachable
// from that node and its requests wait out the lease instead of reaching the holder.
func (s *server) instanceProxiesEverywhere(ctx context.Context) error {
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		return err
	}
	caps, _ := s.d.NodeControl.(instanceProxies)
	old := 0
	for _, n := range nodes {
		if n.Status == core.NodeOnline && (caps == nil || !caps.SupportsInstanceProxies(n.ID)) {
			old++
		}
	}
	if old > 0 {
		// Nodes are platform-wide: an org owner learns how many, not which.
		return conflict(fmt.Sprintf("multi-node Evumi needs every online node's agent to keep per-instance proxies (Berth v0.0.70 or later, connected); %d node(s) do not: ask your platform admin to upgrade or reconnect them", old))
	}
	return nil
}

// leaseSettingsReady checks, before anything commits, the settings a lease deployment of the
// step's service needs, so a step never commits a configuration its deployment then refuses.
// Only key names leave this function.
func (s *server) leaseSettingsReady(ctx context.Context, os store.OrgStore, u *templates.EvumiUpgrade, step string) error {
	rs, ok := s.d.Secrets.(templates.SettingsResolver)
	if !ok {
		return unavailable("secrets")
	}
	svc := u.App
	if step == templates.StepAnalytics {
		svc = u.Analytics
	}
	vars, err := rs.ResolveSettings(ctx, os, u.Environment.ID, svc.ID)
	if err != nil {
		return err
	}
	var bad []string
	if vars[duckdb.OwnershipKey] != templates.OwnershipVariable {
		bad = append(bad, duckdb.OwnershipKey+"="+templates.OwnershipVariable)
	}
	if step == templates.StepAnalytics {
		long, err := rs.SecretAtLeast(ctx, os, u.Environment.ID, svc.ID, "INTERNAL_API_SECRET", 32)
		if err != nil {
			return err
		}
		// Each value against the lease contract with the others held valid, so the message names it.
		valid := map[string]string{duckdb.OwnershipKey: "redis", "EVUMI_HANDOFF_COMPATIBILITY": "evumi", "INTERNAL_API_SECRET": strings.Repeat("x", 32)}
		for _, key := range []string{"EVUMI_HANDOFF_COMPATIBILITY", "EVUMI_MIGRATION_MODE", "EVUMI_HANDOFF_HOST"} {
			probe := maps.Clone(valid)
			probe[key] = vars[key]
			if duckdb.ValidateLeaseSettings(probe) != nil {
				bad = append(bad, key)
			}
		}
		if !long {
			bad = append(bad, "INTERNAL_API_SECRET")
		}
	}
	if len(bad) > 0 {
		return conflict("the " + step + " step needs project settings it does not have yet: " + strings.Join(bad, ", ") +
			" (EVUMI_HANDOFF_COMPATIBILITY: letters, digits, '.', '_' or '-'; INTERNAL_API_SECRET: at least 32 characters; no EVUMI_MIGRATION_MODE or EVUMI_HANDOFF_HOST override)")
	}
	return nil
}

func orNone(s string) string { return orDefault(s, "none") }

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
