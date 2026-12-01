package otel

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

var _ routing.EdgeSource = (*Manager)(nil)

// EdgeInput attaches verified Browser RUM OTLP ingestion profiles to edge hosts whose
// service opted into BrowserRUM while both the platform OTel plugin and the project's
// otel capability are active.
func (m *Manager) EdgeInput(ctx context.Context, domains []core.Domain) (*routing.EdgeInput, error) {
	if m.cfg.Edge == nil {
		return nil, nil
	}
	out, err := m.cfg.Edge.EdgeInput(ctx, domains)
	if err != nil || out == nil {
		return out, err
	}
	st, err := m.Settings(ctx)
	if err != nil || !st.Enabled {
		return out, err
	}

	orgs := map[string]*core.Org{}
	projCaps := map[[2]string]bool{}
	projects := map[[2]string]*core.Project{}
	envs := map[[2]string]*core.Environment{}
	svcs := map[[2]string]*core.Service{}

	for _, d := range domains {
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		eh, ok := out.Hosts[d.ID]
		if !ok {
			continue
		}
		os := m.cfg.Store.Org(d.OrgID)
		org, ok := orgs[d.OrgID]
		if !ok {
			org, err = os.Get(ctx)
			if errors.Is(err, core.ErrNotFound) {
				orgs[d.OrgID] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			orgs[d.OrgID] = org
		}
		if org == nil {
			continue
		}
		ek := [2]string{d.OrgID, d.EnvironmentID}
		env, ok := envs[ek]
		if !ok {
			env, err = os.Environment(ctx, d.EnvironmentID)
			if errors.Is(err, core.ErrNotFound) {
				envs[ek] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			envs[ek] = env
		}
		if env == nil || env.Status == core.EnvDeleted {
			continue
		}
		sk := [2]string{d.OrgID, d.ServiceID}
		svc, ok := svcs[sk]
		if !ok {
			svc, err = os.Service(ctx, d.ServiceID)
			if errors.Is(err, core.ErrNotFound) {
				svcs[sk] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			svcs[sk] = svc
		}
		if svc == nil || svc.Deleting || svc.Platform != "" {
			continue
		}
		eff := resolveEffectiveServiceOTel(ctx, os, svc, env)
		if eff == nil || (!eff.BrowserRUM && !eff.EdgeTracing) || eff.Mode == core.OTelModeOff {
			continue
		}
		mode := eff.Mode
		if mode == "" {
			mode = core.OTelModeAuto
		}
		if svc.Source.Type == core.SourceDatabase && mode != core.OTelModeOn {
			continue
		}
		pk := [2]string{d.OrgID, env.ProjectID}
		if mode != core.OTelModeOn {
			hasCap, ok := projCaps[pk]
			if !ok {
				caps, err := os.ProjectCapabilities(ctx, env.ProjectID)
				if errors.Is(err, core.ErrNotFound) {
					projCaps[pk] = false
					continue
				}
				if err != nil {
					return nil, err
				}
				hasCap = slices.Contains(caps, core.CapabilityOTel)
				projCaps[pk] = hasCap
			}
			if !hasCap {
				continue
			}
		}
		if env.Kind == core.EnvPreview && !eff.IncludePreviews {
			continue
		}
		proj, ok := projects[pk]
		if !ok {
			proj, err = os.Project(ctx, env.ProjectID)
			if errors.Is(err, core.ErrNotFound) {
				projects[pk] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			projects[pk] = proj
		}
		if proj == nil {
			continue
		}

		var origins []string
		if eff.BrowserRUM {
			// Always allow the domain's own first-party https origin plus any explicit allowlist entries.
			seen := map[string]bool{}
			addOrigin := func(raw string) {
				norm, err := core.NormalizeBrowserOrigin(raw)
				if err != nil || seen[norm] {
					return
				}
				seen[norm] = true
				origins = append(origins, norm)
			}
			host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d.Hostname), "."))
			if host != "" {
				addOrigin("https://" + host)
			}
			for _, o := range eff.BrowserAllowedOrigins {
				addOrigin(o)
			}
		}
		if !eff.EdgeTracing && len(origins) == 0 {
			continue
		}

		svcName := effectiveServiceName(withEffectiveOTel(svc, eff))
		depID := ""
		if eh.Deployment != nil {
			depID = eh.Deployment.GetDeploymentId()
		}
		samplerRatio := eff.EffectiveTracesSamplerRatio(env.Kind)
		if ov, ok := m.getDynamicOverride(svc.ID+":"+env.ID, m.now()); ok && ov.tracesSamplerRatio != nil {
			samplerRatio = *ov.tracesSamplerRatio
		}
		eh.OTelRUM = &core.OTelRUMProfile{
			OrgID:              d.OrgID,
			OrgSlug:            org.Slug,
			ProjectID:          proj.ID,
			ProjectSlug:        proj.Slug,
			EnvironmentID:      env.ID,
			Environment:        env.Name,
			EnvironmentKind:    string(env.Kind),
			ServiceID:          svc.ID,
			ServiceSlug:        svc.Slug,
			ServiceName:        svcName,
			DeploymentID:       depID,
			BrowserRUM:         eff.BrowserRUM && len(origins) > 0,
			EdgeTracing:        eff.EdgeTracing,
			TracesSamplerRatio: &samplerRatio,
			AllowedOrigins:     origins,
		}
		out.Hosts[d.ID] = eh
	}
	return out, nil
}
