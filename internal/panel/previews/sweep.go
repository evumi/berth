package previews

import (
	"context"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

// Run sweeps every SweepInterval until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	t := time.NewTicker(m.cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		m.Sweep(ctx)
	}
}

// Sweep records preview traffic from the ingress heartbeats, then reclaims preview containers and data that
// had neither traffic nor deployments for their project's preview_idle_hours, and keeps every
// org within its max_previews.
func (m *Manager) Sweep(ctx context.Context) {
	m.recordTraffic(ctx)
	m.reclaimIdle(ctx)
}

// recordTraffic turns the cumulative per-router request counters of every connected ingress
// agent into Environment.LastActive. The first sample of a router is only a baseline; a counter
// that went down (Traefik restarted) counts as traffic when it is above zero.
func (m *Manager) recordTraffic(ctx context.Context) {
	if m.d.Heartbeats == nil {
		return
	}
	type key struct{ org, env string }
	active := map[key]bool{}
	var domains map[string]core.Domain
	seen := map[string]int64{}
	m.mu.Lock()
	prev := m.counters
	m.mu.Unlock()
	for _, node := range m.d.Heartbeats.ConnectedNodes() {
		hb, ok := m.d.Heartbeats.LastHeartbeat(node)
		if !ok {
			continue
		}
		for router, count := range hb.GetRouterRequests() {
			k := node + "|" + router
			seen[k] = count
			last, had := prev[k]
			if !had || count == last || (count < last && count == 0) {
				continue
			}
			id := domainOfRouter(router)
			if id == "" {
				continue
			}
			if domains == nil {
				all, err := m.d.Store.System().AllDomains(ctx)
				if err != nil {
					m.log.Warn("preview traffic: load domains", "err", err)
					return
				}
				domains = make(map[string]core.Domain, len(all))
				for _, d := range all {
					domains[d.ID] = d
				}
			}
			if d, ok := domains[id]; ok {
				active[key{d.OrgID, d.EnvironmentID}] = true
			}
		}
	}
	m.mu.Lock()
	m.counters = seen
	m.mu.Unlock()
	now := m.now()
	for k := range active {
		os := m.d.Store.Org(k.org)
		env, err := os.Environment(ctx, k.env)
		if err != nil || env.Kind != core.EnvPreview {
			continue
		}
		if env.Status != core.EnvActive || now.Sub(env.LastActive) < 30*time.Second {
			continue
		}
		// Only last_active: a full-row write from this copy would undo a sleep, wake or
		// approval that happened since it was read.
		if err := os.UpdateEnvironmentLastActive(ctx, env.ID, now); err != nil {
			m.log.Warn("preview traffic: update environment", "environment", env.ID, "err", err)
		}
	}
}

// domainOfRouter maps a Traefik router name ("dom-<domain id>@file") to the domain id.
func domainOfRouter(router string) string {
	name, _, _ := strings.Cut(router, "@")
	if id, ok := strings.CutPrefix(name, routing.DomainRouterPrefix); ok {
		return id
	}
	return ""
}

func (m *Manager) reclaimIdle(ctx context.Context) {
	envs, err := m.d.Store.System().PreviewEnvironments(ctx)
	if err != nil {
		m.log.Warn("preview sweep: list environments", "err", err)
		return
	}
	now := m.now()
	idle := map[string]time.Duration{} // project id
	orgs := map[string]bool{}
	for _, e := range envs {
		orgs[e.OrgID] = true
		if e.Status == core.EnvArchiving {
			if err := m.archive(ctx, e.OrgID, e.ID, time.Time{}); err != nil {
				m.log.Warn("retry preview cleanup", "environment", e.ID, "err", err)
			}
			continue
		}
		if e.Status != core.EnvActive && e.Status != core.EnvSleeping && e.Status != core.EnvPending {
			continue
		}
		os := m.d.Store.Org(e.OrgID)
		limit, ok := idle[e.ProjectID]
		if !ok {
			p, err := os.Project(ctx, e.ProjectID)
			if err != nil {
				continue
			}
			h := p.PreviewIdleHours
			if h <= 0 {
				h = m.cfg.DefaultIdleHours
			}
			limit = time.Duration(h) * time.Hour
			idle[e.ProjectID] = limit
		}
		last := e.LastActive
		if e.CreatedAt.After(last) {
			last = e.CreatedAt
		}
		if now.Sub(last) < limit {
			continue
		}
		svcs, err := os.Services(ctx, e.ProjectID)
		if err != nil {
			continue
		}
		busy := false
		for _, s := range svcs {
			ds, err := os.Deployments(ctx, s.ID, e.ID, 1)
			if err != nil || len(ds) == 0 {
				continue
			}
			if !ds[0].Status.Terminal() || now.Sub(ds[0].CreatedAt) < limit {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		if err := m.archive(ctx, e.OrgID, e.ID, now.Add(-limit)); err != nil {
			m.log.Warn("reclaim idle preview", "environment", e.ID, "err", err)
		}
	}
	for org := range orgs {
		if err := m.enforceMaxPreviews(ctx, m.d.Store.Org(org), ""); err != nil {
			m.log.Warn("enforce max previews", "org", org, "err", err)
		}
	}
}
