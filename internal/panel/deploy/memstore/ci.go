package memstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func cpMachineToken(t *store.MachineToken) *store.MachineToken {
	c := *t
	c.Scopes = slices.Clone(t.Scopes)
	if c.Scopes == nil {
		c.Scopes = []string{}
	}
	c.AllowCIDRs = slices.Clone(t.AllowCIDRs)
	if c.AllowCIDRs == nil {
		c.AllowCIDRs = []string{}
	}
	c.Hash = bytes.Clone(t.Hash)
	return &c
}

func (o *orgStore) CreateMachineToken(ctx context.Context, t *store.MachineToken, max int) error {
	defer o.lock()()
	t.Role = core.NormalizeRole(t.Role)
	if t.Name == "" || len(t.Hash) == 0 || len(t.Scopes) == 0 || t.ExpiresAt.IsZero() ||
		(t.Role != core.RoleViewer && t.Role != core.RoleEng && t.Role != core.RoleQA) {
		return fmt.Errorf("machine token: %w", core.ErrInvalid)
	}
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if t.ProjectID != "" {
		p, ok := o.s.projects[t.ProjectID]
		if !ok || p.OrgID != o.org || p.Deleting {
			return notFound("project", t.ProjectID)
		}
	}
	if o.s.machineTokens == nil {
		o.s.machineTokens = map[string]*store.MachineToken{}
	}
	n := 0
	for _, x := range o.s.machineTokens {
		if bytes.Equal(x.Hash, t.Hash) {
			return fmt.Errorf("machine token: %w", core.ErrConflict)
		}
		if x.OrgID == o.org && x.RevokedAt.IsZero() {
			n++
		}
	}
	if max > 0 && n >= max {
		return fmt.Errorf("at most %d machine tokens per organization: %w", max, core.ErrQuotaExceeded)
	}
	if t.ID == "" {
		t.ID = ids.New("mtk")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	t.OrgID = o.org
	o.s.machineTokens[t.ID] = cpMachineToken(t)
	return nil
}

func (o *orgStore) MachineTokens(ctx context.Context) ([]store.MachineToken, error) {
	defer o.lock()()
	out := []store.MachineToken{}
	for _, x := range o.s.machineTokens {
		if x.OrgID == o.org && x.RevokedAt.IsZero() {
			out = append(out, *cpMachineToken(x))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}

func (o *orgStore) MachineToken(ctx context.Context, id string) (*store.MachineToken, error) {
	defer o.lock()()
	if x, ok := o.s.machineTokens[id]; ok && x.OrgID == o.org {
		return cpMachineToken(x), nil
	}
	return nil, notFound("machine token", id)
}

func (o *orgStore) RevokeMachineToken(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	x, ok := o.s.machineTokens[id]
	if !ok || x.OrgID != o.org {
		return notFound("machine token", id)
	}
	if x.RevokedAt.IsZero() {
		x.RevokedAt = at
	}
	return nil
}

func (o *orgStore) TouchMachineToken(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	x, ok := o.s.machineTokens[id]
	if !ok || x.OrgID != o.org {
		return notFound("machine token", id)
	}
	x.LastUsedAt = at
	return nil
}

func (s *system) MachineTokenByHash(ctx context.Context, hash []byte) (*store.MachineToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.machineTokens {
		if bytes.Equal(x.Hash, hash) {
			return cpMachineToken(x), nil
		}
	}
	return nil, notFound("machine token", "")
}

func cpDeployHook(h *store.DeployHook) *store.DeployHook {
	c := *h
	c.Hash = bytes.Clone(h.Hash)
	return &c
}

func (o *orgStore) CreateDeployHook(ctx context.Context, h *store.DeployHook, max int) error {
	defer o.lock()()
	if h.Name == "" || len(h.Hash) == 0 || (h.Mode != "rebuild" && h.Mode != "redeploy" && h.Mode != "pull_image") {
		return fmt.Errorf("deploy hook: %w", core.ErrInvalid)
	}
	svc, ok := o.s.services[h.ServiceID]
	if !ok || svc.OrgID != o.org {
		return notFound("service", h.ServiceID)
	}
	env, ok := o.s.envs[h.EnvironmentID]
	if !ok || env.OrgID != o.org {
		return notFound("environment", h.EnvironmentID)
	}
	if env.ProjectID != svc.ProjectID || env.Kind != core.EnvProduction || env.Status == core.EnvDeleted {
		return fmt.Errorf("deploy hook requires a production environment of this service: %w", core.ErrInvalid)
	}
	if o.s.deployHooks == nil {
		o.s.deployHooks = map[string]*store.DeployHook{}
	}
	n := 0
	for _, x := range o.s.deployHooks {
		if bytes.Equal(x.Hash, h.Hash) {
			return fmt.Errorf("deploy hook: %w", core.ErrConflict)
		}
		if x.OrgID == o.org && x.ServiceID == svc.ID {
			n++
		}
	}
	if max > 0 && n >= max {
		return fmt.Errorf("at most %d deploy hooks per service: %w", max, core.ErrQuotaExceeded)
	}
	if h.ID == "" {
		h.ID = ids.New("dhk")
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now().UTC()
	}
	h.OrgID = o.org
	h.ProjectID = svc.ProjectID
	o.s.deployHooks[h.ID] = cpDeployHook(h)
	return nil
}

func (o *orgStore) DeployHooks(ctx context.Context, serviceID string) ([]store.DeployHook, error) {
	defer o.lock()()
	if svc, ok := o.s.services[serviceID]; !ok || svc.OrgID != o.org {
		return nil, notFound("service", serviceID)
	}
	out := []store.DeployHook{}
	for _, x := range o.s.deployHooks {
		if x.OrgID == o.org && x.ServiceID == serviceID {
			out = append(out, *cpDeployHook(x))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}

func (o *orgStore) DeployHook(ctx context.Context, id string) (*store.DeployHook, error) {
	defer o.lock()()
	if x, ok := o.s.deployHooks[id]; ok && x.OrgID == o.org {
		return cpDeployHook(x), nil
	}
	return nil, notFound("deploy hook", id)
}

func (o *orgStore) DeleteDeployHook(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.deployHooks[id]; ok && x.OrgID == o.org {
		delete(o.s.deployHooks, id)
		return nil
	}
	return notFound("deploy hook", id)
}

func (o *orgStore) RecordDeployHookTrigger(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	x, ok := o.s.deployHooks[id]
	if !ok || x.OrgID != o.org {
		return notFound("deploy hook", id)
	}
	x.LastTriggeredAt = at
	x.TriggerCount++
	return nil
}

func (s *system) DeployHookByHash(ctx context.Context, hash []byte) (*store.DeployHook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.deployHooks {
		if bytes.Equal(x.Hash, hash) {
			return cpDeployHook(x), nil
		}
	}
	return nil, notFound("deploy hook", "")
}

func (o *orgStore) CreateDeployTrust(ctx context.Context, t *store.DeployTrust, max int) error {
	defer o.lock()()
	if t.RepositoryID == "" || t.Ref == "" && t.GitHubEnvironment == "" {
		return fmt.Errorf("deploy trust: %w", core.ErrInvalid)
	}
	svc, ok := o.s.services[t.ServiceID]
	if !ok || svc.OrgID != o.org {
		return notFound("service", t.ServiceID)
	}
	env, ok := o.s.envs[t.EnvironmentID]
	if !ok || env.OrgID != o.org {
		return notFound("environment", t.EnvironmentID)
	}
	if env.ProjectID != svc.ProjectID || env.Kind != core.EnvProduction || env.Status == core.EnvDeleted {
		return fmt.Errorf("deploy trust requires a production environment of this service: %w", core.ErrInvalid)
	}
	n := 0
	for _, x := range o.s.deployTrusts {
		if x.OrgID != o.org || x.ServiceID != svc.ID {
			continue
		}
		n++
		if x.EnvironmentID == env.ID && x.RepositoryID == t.RepositoryID && x.Ref == t.Ref && x.GitHubEnvironment == t.GitHubEnvironment {
			return fmt.Errorf("deploy trust: %w", core.ErrConflict)
		}
	}
	if max > 0 && n >= max {
		return fmt.Errorf("at most %d deploy trusts per service: %w", max, core.ErrQuotaExceeded)
	}
	if t.ID == "" {
		t.ID = ids.New("dtr")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	t.OrgID, t.ProjectID = o.org, svc.ProjectID
	if o.s.deployTrusts == nil {
		o.s.deployTrusts = map[string]*store.DeployTrust{}
	}
	c := *t
	o.s.deployTrusts[t.ID] = &c
	return nil
}

func (o *orgStore) DeployTrusts(ctx context.Context, serviceID string) ([]store.DeployTrust, error) {
	defer o.lock()()
	if svc, ok := o.s.services[serviceID]; !ok || svc.OrgID != o.org {
		return nil, notFound("service", serviceID)
	}
	out := []store.DeployTrust{}
	for _, x := range o.s.deployTrusts {
		if x.OrgID == o.org && x.ServiceID == serviceID {
			out = append(out, *x)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}

func (o *orgStore) DeployTrust(ctx context.Context, id string) (*store.DeployTrust, error) {
	defer o.lock()()
	if x, ok := o.s.deployTrusts[id]; ok && x.OrgID == o.org {
		c := *x
		return &c, nil
	}
	return nil, notFound("deploy trust", id)
}

func (o *orgStore) DeleteDeployTrust(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.deployTrusts[id]; !ok || x.OrgID != o.org {
		return notFound("deploy trust", id)
	}
	delete(o.s.deployTrusts, id)
	for k, g := range o.s.deployGrants {
		if g.TrustID == id {
			delete(o.s.deployGrants, k)
		}
	}
	return nil
}

func (o *orgStore) CreateDeployGrant(ctx context.Context, g *store.DeployGrant, jti string, jtiExpires time.Time) error {
	defer o.lock()()
	if len(g.Hash) == 0 || jti == "" || !g.ExpiresAt.After(g.CreatedAt) {
		return fmt.Errorf("deploy grant: %w", core.ErrInvalid)
	}
	t, ok := o.s.deployTrusts[g.TrustID]
	if !ok || t.OrgID != o.org {
		return notFound("deploy trust", g.TrustID)
	}
	if exp, used := o.s.buildTokens[jti]; used && !exp.Before(g.CreatedAt) {
		return fmt.Errorf("deploy grant: %w", core.ErrConflict)
	}
	if o.s.buildTokens == nil {
		o.s.buildTokens = map[string]time.Time{}
	}
	if o.s.deployGrants == nil {
		o.s.deployGrants = map[string]*store.DeployGrant{}
	}
	if g.ID == "" {
		g.ID = ids.New("dgr")
	}
	g.OrgID = o.org
	o.s.buildTokens[jti] = jtiExpires
	c := *g
	c.Hash = bytes.Clone(g.Hash)
	o.s.deployGrants[g.ID] = &c
	t.LastUsedAt = g.CreatedAt
	return nil
}

func (s *system) DeployGrantByHash(ctx context.Context, hash []byte) (*store.DeployGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.deployGrants {
		if bytes.Equal(x.Hash, hash) {
			c := *x
			return &c, nil
		}
	}
	return nil, notFound("deploy grant", "")
}
