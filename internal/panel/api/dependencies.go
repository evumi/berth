package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// serviceRefDiscoverer scans encrypted variables inside internal/panel/secrets and returns only
// non-secret (source, target, variable key) references; plaintext never leaves secrets.Box.
type serviceRefDiscoverer interface {
	DiscoverServiceReferences(ctx context.Context, os store.OrgStore, envID string, sources []core.Service, targets []secrets.ServiceRefTarget) ([]secrets.ServiceReference, error)
}

type projectDependenciesView struct {
	EnvironmentID string                     `json:"environment_id"`
	Declared      []store.ServiceDependency  `json:"declared"`
	Inferred      []secrets.ServiceReference `json:"inferred"`
}

// listProjectDependencies returns both explicitly declared app-to-app dependencies and
// dependencies automatically inferred from environment variable hostname references in one
// environment of the project. Variable values are never returned.
func (s *server) listProjectDependencies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveProjectDepEnv(ctx, os, p.ID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	svcs, err := os.Services(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	activeIDs := make(map[string]bool, len(svcs))
	for i := range svcs {
		if !svcs[i].Deleting && svcs[i].Platform == "" {
			activeIDs[svcs[i].ID] = true
		}
	}

	rawDeclared, err := os.ServiceDependencies(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	declared := make([]store.ServiceDependency, 0, len(rawDeclared))
	for _, d := range rawDeclared {
		if activeIDs[d.SourceServiceID] && activeIDs[d.TargetServiceID] {
			declared = append(declared, d)
		}
	}

	inferred := []secrets.ServiceReference{}
	if disc, ok := s.d.Secrets.(serviceRefDiscoverer); ok && s.d.Secrets != nil && s.bearerNeeds(r, oauth.ScopeVariablesRead) == nil {
		targets, err := buildServiceRefTargets(ctx, os, p.ID, env, svcs)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		refs, err := disc.DiscoverServiceReferences(ctx, os, env.ID, svcs, targets)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if refs != nil {
			inferred = refs
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectDependenciesView{
		EnvironmentID: env.ID,
		Declared:      declared,
		Inferred:      inferred,
	})
}

func (s *server) resolveProjectDepEnv(ctx context.Context, os store.OrgStore, projectID, envID string) (*core.Environment, error) {
	if envID != "" {
		e, err := os.Environment(ctx, envID)
		if err != nil {
			return nil, err
		}
		if e.ProjectID != projectID || e.Status == core.EnvDeleted || e.CapabilityScope {
			return nil, notFound("environment")
		}
		return e, nil
	}
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction && envs[i].Status != core.EnvDeleted && !envs[i].CapabilityScope {
			return &envs[i], nil
		}
	}
	return nil, notFound("environment")
}

func buildServiceRefTargets(ctx context.Context, os store.OrgStore, projectID string, env *core.Environment, svcs []core.Service) ([]secrets.ServiceRefTarget, error) {
	var previewScopeID string
	if env.Kind == core.EnvPreview {
		// Pure read-only lookup: never lazily create env_resources_<project> during a GET.
		if scope, err := os.Environment(ctx, "env_resources_"+projectID); err == nil && scope.CapabilityScope && scope.ProjectID == projectID {
			previewScopeID = scope.ID
		}
	}
	targets := make([]secrets.ServiceRefTarget, 0, len(svcs))
	for i := range svcs {
		svc := &svcs[i]
		if svc.Deleting || (svc.Platform != "" && svc.Platform != core.PlatformD2) {
			continue
		}
		hosts := svc.ServiceHostnames(*env)
		if svc.Slug != "" {
			hosts = append(hosts, svc.Slug+".agent.berth.internal")
		}
		isDB := databases.IsDatabase(svc)
		if isDB && previewScopeID != "" {
			if _, shared, err := databases.SharedPreview(ctx, os, svc); err == nil && shared {
				hosts = append(hosts, databases.GatewayHost(svc.ID, previewScopeID))
			}
		}
		port := svc.Port
		if port == 0 && isDB {
			if k, ok := databases.Lookup(svc.Source.DatabaseKind); ok {
				port = k.Port
			}
		}
		doms, err := os.Domains(ctx, svc.ID, env.ID)
		if err != nil {
			return nil, err
		}
		publicHosts := make([]string, 0, len(doms))
		for _, dom := range doms {
			if dom.Hostname == "" {
				continue
			}
			// Only match platform-generated domains or custom domains with an issued certificate so
			// an unverified custom domain cannot be attached to probe another service's variables.
			if !dom.Generated && dom.CertStatus != "issued" {
				continue
			}
			publicHosts = append(publicHosts, dom.Hostname)
		}
		targets = append(targets, secrets.ServiceRefTarget{
			ServiceID:     svc.ID,
			Slug:          svc.Slug,
			Port:          port,
			IsDatabase:    isDB,
			InternalHosts: hosts,
			PublicHosts:   publicHosts,
		})
	}

	// Include org-shared databases from other projects reachable in production (never slugs,
	// since other projects' slugs are not on this project's environment network; preview
	// environments do not mount org-shared database gateways).
	if env.Kind == core.EnvProduction {
		sharedRows, err := os.SharedDatabases(ctx)
		if err == nil {
			for _, sd := range sharedRows {
				if sd.ProjectID == projectID {
					continue
				}
				db, err := os.Service(ctx, sd.ServiceID)
				if err != nil || db.Deleting {
					continue
				}
				otherEnvs, err := os.Environments(ctx, db.ProjectID)
				if err != nil {
					continue
				}
				for j := range otherEnvs {
					if otherEnvs[j].Kind == core.EnvProduction && !otherEnvs[j].CapabilityScope {
						targets = append(targets, secrets.ServiceRefTarget{
							ServiceID:     db.ID,
							Port:          sd.GatewayPort,
							IsDatabase:    true,
							InternalHosts: []string{databases.GatewayHost(db.ID, otherEnvs[j].ID)},
						})
						break
					}
				}
			}
		}
	}
	return targets, nil
}

func formatInternalURL(host string, port int) string {
	switch port {
	case 0:
		return host
	case 80:
		return "http://" + host
	default:
		return "http://" + host + ":" + strconv.Itoa(port)
	}
}

// addProjectDependency declares an explicit app-to-app dependency within one project,
// optionally writing the target's internal address to env_key across active environments.
func (s *server) addProjectDependency(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		SourceServiceID string `json:"source_service_id"`
		TargetServiceID string `json:"target_service_id"`
		EnvKey          string `json:"env_key"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	req.SourceServiceID = strings.TrimSpace(req.SourceServiceID)
	req.TargetServiceID = strings.TrimSpace(req.TargetServiceID)
	req.EnvKey = strings.TrimSpace(req.EnvKey)
	if req.SourceServiceID == "" {
		s.writeError(w, r, invalid("source_service_id", "source_service_id is required"))
		return
	}
	if req.TargetServiceID == "" {
		s.writeError(w, r, invalid("target_service_id", "target_service_id is required"))
		return
	}
	if req.SourceServiceID == req.TargetServiceID {
		s.writeError(w, r, invalid("target_service_id", "a service cannot depend on itself"))
		return
	}
	if req.EnvKey != "" {
		if err := s.bearerNeeds(r, oauth.ScopeVariablesWrite); err != nil {
			s.writeError(w, r, err)
			return
		}
		if !validVarKey(req.EnvKey) {
			s.writeError(w, r, invalid("env_key", "keys match ^[A-Za-z_][A-Za-z0-9_.-]{0,127}$ and must not start with BERTH_"))
			return
		}
		if s.d.Secrets == nil {
			s.writeError(w, r, unavailable("secrets"))
			return
		}
	}

	src, err := os.Service(ctx, req.SourceServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if src.ProjectID != p.ID || src.Deleting || (src.Platform != "" && src.Platform != core.PlatformD2) {
		s.writeError(w, r, notFound("service"))
		return
	}
	dst, err := os.Service(ctx, req.TargetServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if dst.ProjectID != p.ID || dst.Deleting || (dst.Platform != "" && dst.Platform != core.PlatformD2) {
		s.writeError(w, r, notFound("service"))
		return
	}
	if databases.IsDatabase(src) {
		s.writeError(w, r, invalid("source_service_id", "database services cannot declare outgoing service dependencies"))
		return
	}
	if dst.Platform == core.PlatformD2 {
		s.writeError(w, r, invalid("target_service_id", "target is a D2 database; use /projects/{project}/d2/{database}/bindings to bind it"))
		return
	}
	if databases.IsDatabase(dst) {
		s.writeError(w, r, invalid("target_service_id", "target is a database; use /services/{database}/links to link databases"))
		return
	}
	if req.EnvKey != "" && dst.Kind == core.ServiceKindStatic {
		s.writeError(w, r, invalid("env_key", "static services have no internal container address; omit env_key to declare a topology link only"))
		return
	}

	userID := s.user(r).ID
	dep := &store.ServiceDependency{
		OrgID:           os.OrgID(),
		ProjectID:       p.ID,
		SourceServiceID: src.ID,
		TargetServiceID: dst.ID,
		EnvKey:          req.EnvKey,
		CreatedBy:       userID,
		CreatedAt:       s.now(),
	}

	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		if _, err := tos.AddServiceDependency(ctx, dep); err != nil {
			return err
		}
		if req.EnvKey == "" {
			return nil
		}
		envs, err := tos.Environments(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, e := range envs {
			if e.Status == core.EnvDeleted || e.CapabilityScope {
				continue
			}
			host, err := serviceaddress.Hostname(ctx, tos, st.System(), dst.ID, &e)
			if err != nil {
				return err
			}
			v := &core.Variable{
				ID:            ids.New(ids.Variable),
				OrgID:         os.OrgID(),
				ProjectID:     p.ID,
				EnvironmentID: e.ID,
				ServiceID:     src.ID,
				Key:           req.EnvKey,
				UpdatedBy:     userID,
				UpdatedAt:     s.now(),
			}
			if err := s.d.Secrets.EncryptVariable(ctx, v, []byte(formatInternalURL(host, dst.Port))); err != nil {
				return err
			}
			if err := tos.SetVariable(ctx, v); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, core.ErrInvalid) {
			s.writeError(w, r, invalid("", fmt.Sprintf("invalid service dependency: %v", err)))
			return
		}
		s.writeError(w, r, err)
		return
	}

	s.audit(r, os, "service.dependency.add", "service:"+src.ID, map[string]any{
		"project_id":        p.ID,
		"target_service_id": dst.ID,
		"env_key":           dep.EnvKey,
	})
	writeJSON(w, http.StatusOK, dep)
}

// deleteProjectDependency removes a declared app-to-app dependency. Any environment variable
// previously written is left in place so running containers are not disrupted.
func (s *server) deleteProjectDependency(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	sourceID := chi.URLParam(r, "source")
	targetID := chi.URLParam(r, "target")
	if err := os.DeleteServiceDependency(ctx, p.ID, sourceID, targetID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "service.dependency.delete", "service:"+sourceID, map[string]any{
		"project_id":        p.ID,
		"target_service_id": targetID,
	})
	noContent(w)
}
