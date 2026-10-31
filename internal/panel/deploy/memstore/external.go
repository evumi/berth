package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Database external access, mirroring store/sqlite/external.go (including the per-node unique
// port among enabled rows). Rows of deleted services are ignored, as the cascade would drop them.

func (s *Store) externalRows() map[string]*store.ExternalAccess {
	if s.external == nil {
		s.external = map[string]*store.ExternalAccess{}
	}
	return s.external
}

func cpAccess(a *store.ExternalAccess) *store.ExternalAccess {
	c := *a
	c.AllowCIDRs = append([]string{}, a.AllowCIDRs...)
	c.TLSHosts = append([]string{}, a.TLSHosts...)
	c.TLSKeySealed = append([]byte(nil), a.TLSKeySealed...)
	return &c
}

func (o *orgStore) ExternalAccess(ctx context.Context, serviceID string) (*store.ExternalAccess, error) {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return nil, notFound("external access", serviceID)
	}
	a, ok := o.s.externalRows()[serviceID]
	if !ok || a.OrgID != o.org {
		return nil, notFound("external access", serviceID)
	}
	return cpAccess(a), nil
}

func (o *orgStore) SetExternalAccess(ctx context.Context, a *store.ExternalAccess) error {
	defer o.lock()()
	if a.ServiceID == "" || a.Port < 0 || a.Port > 65535 || a.RequestedPort < 0 || a.RequestedPort > 65535 {
		return fmt.Errorf("external access: %w", core.ErrInvalid)
	}
	if _, err := o.svc(a.ServiceID); err != nil {
		return err
	}
	rows := o.s.externalRows()
	if a.Enabled && a.Port > 0 && a.NodeID != "" {
		for id, x := range rows {
			if _, live := o.s.services[id]; !live || id == a.ServiceID {
				continue
			}
			if x.Enabled && x.Port == a.Port && x.NodeID == a.NodeID {
				return fmt.Errorf("external port already exists: %w", core.ErrConflict)
			}
		}
		for _, h := range o.s.liveHolds() {
			if h.ServiceID != a.ServiceID && h.NodeID == a.NodeID && h.Port == a.Port {
				return fmt.Errorf("external port is closing on the node: %w", core.ErrConflict)
			}
		}
	}
	a.OrgID = o.org
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = time.Now().UTC()
	}
	rows[a.ServiceID] = cpAccess(a)
	return nil
}

// liveHolds are the holds of live instances (of services that still exist).
func (s *Store) liveHolds() []store.ExternalHold {
	var out []store.ExternalHold
	for id, h := range s.holds {
		inst, ok := s.instances[id]
		if !ok {
			continue
		}
		if _, live := s.services[h.ServiceID]; !live {
			continue
		}
		switch inst.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			out = append(out, *h)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].InstanceID < out[j].InstanceID
	})
	return out
}

func (o *orgStore) HoldExternalPort(ctx context.Context, h *store.ExternalHold) error {
	defer o.lock()()
	if h.InstanceID == "" || h.NodeID == "" || h.Port <= 0 || h.Port > 65535 || h.ContainerPort <= 0 || h.ContainerPort > 65535 {
		return fmt.Errorf("external hold: %w", core.ErrInvalid)
	}
	inst, ok := o.s.instances[h.InstanceID]
	if !ok || inst.OrgID != o.org {
		return notFound("instance", h.InstanceID)
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now().UTC()
	}
	h.ServiceID = inst.ServiceID
	if o.s.holds == nil {
		o.s.holds = map[string]*store.ExternalHold{}
	}
	c := *h
	o.s.holds[h.InstanceID] = &c
	return nil
}

func (o *orgStore) ExternalHolds(ctx context.Context, serviceID string) ([]store.ExternalHold, error) {
	defer o.lock()()
	out := []store.ExternalHold{}
	for _, h := range o.s.liveHolds() {
		if inst := o.s.instances[h.InstanceID]; inst.OrgID == o.org && h.ServiceID == serviceID {
			out = append(out, h)
		}
	}
	return out, nil
}

func (y *system) ExternalPortsBetween(ctx context.Context, lo, hi int) ([]int, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[int]bool{}
	var out []int
	add := func(p int) {
		if p >= lo && p <= hi && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, x := range s.externalRows() {
		add(x.Port)
		add(x.RequestedPort)
	}
	for _, h := range s.liveHolds() {
		add(h.Port)
	}
	sort.Ints(out)
	return out, nil
}

func (y *system) ExternalPortsInUse(ctx context.Context, nodeID, exceptServiceID string) ([]int, error) {
	if nodeID == "" {
		return nil, nil
	}
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[int]bool{}
	var out []int
	add := func(p int) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for id, x := range s.externalRows() {
		if _, live := s.services[id]; !live || id == exceptServiceID || !x.Enabled || x.Port <= 0 || x.NodeID != nodeID {
			continue
		}
		add(x.Port)
	}
	for _, h := range s.liveHolds() {
		if h.ServiceID != exceptServiceID && h.NodeID == nodeID {
			add(h.Port)
		}
	}
	sort.Ints(out)
	return out, nil
}
