package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

type buildIntegrationReader interface {
	BuildIntegration(context.Context, store.OrgStore, *core.Service) (*github.BuildIntegration, error)
}

func (s *server) buildIntegration(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	ctx := r.Context()
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	app, ok := s.d.GitHub.(buildIntegrationReader)
	if !ok {
		s.writeError(w, r, unavailable("the GitHub App"))
		return
	}
	info, err := app.BuildIntegration(ctx, os, svc)
	if err != nil {
		s.writeError(w, r, githubErr(err))
		return
	}
	trusted := false
	for _, use := range info.ReusableWorkflows {
		for _, ref := range s.d.ActionsWorkflowRefs {
			if workflowUses(ref) == use {
				trusted = true
			}
		}
	}
	keys := []string{}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	seen := map[string]bool{}
	for _, env := range envs {
		if env.Kind != core.EnvProduction {
			continue
		}
		vars, err := os.Variables(ctx, env.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, v := range vars {
			if v.BuildTime && (v.ServiceID == "" || v.ServiceID == svc.ID) && !seen[v.Key] {
				keys = append(keys, v.Key)
				seen[v.Key] = true
			}
		}
		// Build-time org variables the service inherits are build secrets too (keys only).
		orgVars, err := os.OrgVariables(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for i := range orgVars {
			if v := &orgVars[i]; v.BuildTime && v.AppliesTo(&env, svc) && !seen[v.Key] {
				keys = append(keys, v.Key)
				seen[v.Key] = true
			}
		}
	}
	sort.Strings(keys)
	writeJSON(w, http.StatusOK, struct {
		*github.BuildIntegration
		Enabled bool     `json:"enabled"`
		Trusted bool     `json:"trusted"`
		Keys    []string `json:"build_secret_keys"`
	}{info, len(s.d.ActionsWorkflowRefs) > 0, trusted, keys})
}

func workflowUses(ref string) string {
	p, r, ok := strings.Cut(ref, "@")
	if !ok {
		return ref
	}
	r = strings.TrimPrefix(r, "refs/tags/")
	r = strings.TrimPrefix(r, "refs/heads/")
	return p + "@" + r
}

func (s *server) buildWorkflow(w http.ResponseWriter, r *http.Request) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(s.d.ActionsWorkflowRefs) == 0 {
		s.writeError(w, r, unavailable("trusted Actions workflow configuration"))
		return
	}
	// JSON strings are also YAML scalars, so configured values cannot introduce YAML keys.
	use, _ := json.Marshal(workflowUses(s.d.ActionsWorkflowRefs[0]))
	content := `name: Berth build
run-name: berth ${{ inputs.berth_build_id }}
on:
  workflow_dispatch:
    inputs:
      berth_build_id:
        required: true
        type: string
      config:
        required: true
        type: string
permissions: {}
jobs:
  berth:
    uses: ` + string(use) + `
    permissions:
      contents: read
      packages: write
      id-token: write
    with:
      berth_build_id: ${{ inputs.berth_build_id }}
      config: ${{ inputs.config }}
`
	path := defaultBuildWorkflow
	if svc.Build.Actions != nil && svc.Build.Actions.Workflow != "" {
		path = svc.Build.Actions.Workflow
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path, "content": content})
}
