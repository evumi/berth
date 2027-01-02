package waf

import (
	"context"
	"log/slog"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
)

// Trusted gateways (docs/WAF.md "Trusted gateway"): the panel keeps the keys and gives them to the
// edge; the edge alone verifies.

type gatewayKeys struct {
	m        *Manager
	projects map[[2]string]map[[2]string][]core.WAFEventKey
}

// of is the gateway profile of a service in an environment, nil without a key.
func (g gatewayKeys) of(ctx context.Context, os store.OrgStore, env *core.Environment, service string) (*core.WAFGatewayProfile, error) {
	if g.m.c.Box == nil {
		return nil, nil
	}
	p := [2]string{os.OrgID(), env.ProjectID}
	byHost, seen := g.projects[p]
	if !seen {
		keys, err := os.WAFGatewayKeys(ctx, env.ProjectID)
		if err != nil {
			return nil, err
		}
		byHost = map[[2]string][]core.WAFEventKey{}
		for _, k := range keys {
			v, err := envsecrets.OpenGatewayKey(ctx, g.m.c.Box, k)
			if err != nil {
				// Routes must not fail for it: what this key signed is not trusted.
				slog.Warn("waf: open a gateway key", "key", k.ID, "err", err)
				continue
			}
			h := [2]string{k.EnvironmentID, k.ServiceID}
			byHost[h] = append(byHost[h], v)
		}
		g.projects[p] = byHost
	}
	if ks := byHost[[2]string{env.ID, service}]; len(ks) > 0 {
		return &core.WAFGatewayProfile{Keys: ks}, nil
	}
	return nil, nil
}

// CreateGatewayKey makes a key for a service in an environment. The value is shown this once.
func (m *Manager) CreateGatewayKey(ctx context.Context, os store.OrgStore, envID, serviceID, by string) (*store.WAFGatewayKey, string, error) {
	return envsecrets.NewGatewayKey(ctx, m.c.Box, os, envID, serviceID, by)
}

type apiRouteCaps interface {
	SupportsWAFAPIRoutes(nodeID string) bool
}

// APIRoutesUnsupported lists the connected ingress nodes whose agent understands neither API
// routes, exact exclusion paths nor gateway keys. They get the profile without them.
func (m *Manager) APIRoutesUnsupported(ctx context.Context) ([]string, error) {
	c, ok := m.c.Agents.(apiRouteCaps)
	if !ok {
		return nil, nil
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Ingress && m.c.Agents.Connected(n.ID) && !c.SupportsWAFAPIRoutes(n.ID) {
			out = append(out, n.ID)
		}
	}
	return out, nil
}
