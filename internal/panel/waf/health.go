package waf

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/evumi/berth/internal/core"
)

// What the inspections took, from the nodes' heartbeats: the last hour, kept nowhere else.

// ServiceHealth is one service's in one environment, over all ingress nodes.
type ServiceHealth struct {
	EnvironmentID string `json:"environment_id"`
	ServiceID     string `json:"service_id"`
	core.WAFHealthSummary
	Nodes []NodeHealth `json:"nodes"`
}

// NodeHealth is the part of one node.
type NodeHealth struct {
	Node string `json:"node"`
	core.WAFHealthSummary
}

// Health reports the services given of an organization, and the connected ingress nodes whose agent
// is too old to tell. What a node says about another organization's service is not looked at.
func (m *Manager) Health(ctx context.Context, orgID string, services []string) (rows []ServiceHealth, silent []string, err error) {
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	type key struct{ env, service string }
	total := map[key]*core.WAFHealth{}
	parts := map[key][]NodeHealth{}
	for _, n := range nodes {
		if !n.Ingress || m.c.Agents == nil || !m.c.Agents.Connected(n.ID) {
			continue
		}
		var s core.WAFPluginStatus
		if hb, ok := m.c.Agents.LastHeartbeat(n.ID); !ok || len(hb.WafStatusJson) == 0 || json.Unmarshal(hb.WafStatusJson, &s) != nil {
			continue
		}
		if s.Canceled == nil {
			silent = append(silent, n.ID)
			continue
		}
		for _, r := range s.Health[:min(len(s.Health), core.WAFMaxReportedHealthRows)] {
			if r.OrgID != orgID || !slices.Contains(services, r.ServiceID) {
				continue
			}
			k := key{r.EnvironmentID, r.ServiceID}
			if total[k] == nil {
				total[k] = &core.WAFHealth{}
			}
			total[k].Merge(r.WAFHealth)
			parts[k] = append(parts[k], NodeHealth{n.ID, r.Summary()})
		}
	}
	rows = []ServiceHealth{}
	for k, h := range total {
		rows = append(rows, ServiceHealth{k.env, k.service, h.Summary(), parts[k]})
	}
	slices.SortFunc(rows, func(a, b ServiceHealth) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), cmp.Compare(a.ServiceID, b.ServiceID), cmp.Compare(a.EnvironmentID, b.EnvironmentID))
	})
	return rows, silent, nil
}
