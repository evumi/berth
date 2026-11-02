// Package deploymentvars resolves public deployment metadata through an org-scoped store.
package deploymentvars

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
)

type Store interface {
	Domains(context.Context, string, string) ([]core.Domain, error)
	Environments(context.Context, string) ([]core.Environment, error)
}

// Resolve returns available metadata even on lookup failure. Builds fail on errors;
// runtime callers may retain identity metadata while omitting unavailable URLs.
func Resolve(ctx context.Context, os Store, d *core.Deployment, s *core.Service, e *core.Environment) (map[string]string, error) {
	vars := core.DeploymentVariables(d, s, e, nil)
	if !s.Public {
		return vars, nil
	}
	domains, err := os.Domains(ctx, s.ID, e.ID)
	if err != nil {
		return vars, fmt.Errorf("load deployment domains: %w", err)
	}
	vars = core.DeploymentVariables(d, s, e, domains)
	if e.Kind == core.EnvProduction {
		return vars, nil
	}
	envs, err := os.Environments(ctx, s.ProjectID)
	if err != nil {
		return vars, fmt.Errorf("load production environment: %w", err)
	}
	for _, production := range envs {
		if production.ProjectID != s.ProjectID || production.Kind != core.EnvProduction || production.CapabilityScope {
			continue
		}
		domains, err := os.Domains(ctx, s.ID, production.ID)
		if err != nil {
			return vars, fmt.Errorf("load production domains: %w", err)
		}
		productionVars := core.DeploymentVariables(d, s, &production, domains)
		if url := productionVars["BERTH_PROJECT_PRODUCTION_URL"]; url != "" {
			vars["BERTH_PROJECT_PRODUCTION_URL"] = url
		}
		break
	}
	return vars, nil
}
