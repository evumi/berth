package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
)

func cpPublicPort(p core.ServicePublicPort) core.ServicePublicPort {
	c := p
	c.AllowCIDRs = append([]string{}, p.AllowCIDRs...)
	return c
}

func (s *Store) livePublicPortHolds() []core.PublicPortHold {
	var out []core.PublicPortHold
	for id, hs := range s.publicPortHolds {
		inst, ok := s.instances[id]
		if !ok {
			continue
		}
		switch inst.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			for _, h := range hs {
				if _, live := s.services[h.ServiceID]; live {
					out = append(out, h)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].InstanceID != out[j].InstanceID {
			return out[i].InstanceID < out[j].InstanceID
		}
		if out[i].Protocol != out[j].Protocol {
			return out[i].Protocol < out[j].Protocol
		}
		return out[i].HostPort < out[j].HostPort
	})
	return out
}

func (s *Store) portHeldProto(serviceID string, proto core.PublicPortProtocol, port int, nodeID string) bool {
	if nodeID == "" || port <= 0 {
		return false
	}
	if proto == core.PublicPortTCP {
		for id, x := range s.externalRows() {
			if _, live := s.services[id]; live && id != serviceID && x.Enabled && x.Port == port && x.NodeID == nodeID {
				return true
			}
		}
		for _, h := range s.liveHolds() {
			if h.ServiceID != serviceID && h.NodeID == nodeID && h.Port == port {
				return true
			}
		}
		if s.ingressHolds(serviceID, port, nodeID) {
			return true
		}
	}
	for id, ps := range s.publicPorts {
		if _, live := s.services[id]; !live || id == serviceID {
			continue
		}
		for _, p := range ps {
			if p.ListenerNodeID == nodeID && p.Protocol == proto && p.HostPort == port {
				return true
			}
		}
	}
	for _, h := range s.livePublicPortHolds() {
		if h.ServiceID != serviceID && h.NodeID == nodeID && h.Protocol == proto && h.HostPort == port {
			return true
		}
	}
	return false
}

func (o *orgStore) ServicePublicPorts(ctx context.Context, serviceID string) ([]core.ServicePublicPort, error) {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return nil, err
	}
	ps := o.s.publicPorts[serviceID]
	out := make([]core.ServicePublicPort, 0, len(ps))
	for _, p := range ps {
		if p.OrgID == o.org {
			out = append(out, cpPublicPort(p))
		}
	}
	return out, nil
}

func (o *orgStore) SetServicePublicPorts(ctx context.Context, serviceID string, ports []core.ServicePublicPort) error {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return err
	}
	if len(ports) > core.MaxPublicPortsPerService {
		return fmt.Errorf("public ports: %w", core.ErrInvalid)
	}
	type key struct {
		node  string
		proto core.PublicPortProtocol
		port  int
	}
	seen := map[key]bool{}
	now := time.Now().UTC()
	cp := make([]core.ServicePublicPort, len(ports))
	for i, p := range ports {
		if p.ID == "" || p.ContainerPort <= 0 || p.ContainerPort > 65535 || p.HostPort < 0 || p.HostPort > 65535 || p.RequestedPort < 0 || p.RequestedPort > 65535 {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		if !core.ValidPublicPortProtocol(p.Protocol) || !core.ValidPublicPortMode(p.Mode) {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		if p.Mode == core.PublicPortForwarded && p.Protocol != core.PublicPortTCP {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		if p.ListenerNodeID != "" && p.HostPort > 0 {
			k := key{p.ListenerNodeID, p.Protocol, p.HostPort}
			if seen[k] || o.s.portHeldProto(serviceID, p.Protocol, p.HostPort, p.ListenerNodeID) {
				return fmt.Errorf("public port: %w", core.ErrConflict)
			}
			seen[k] = true
		}
		p.OrgID, p.ServiceID = o.org, serviceID
		if p.CreatedAt.IsZero() {
			p.CreatedAt = now
		}
		if p.UpdatedAt.IsZero() {
			p.UpdatedAt = now
		}
		if p.AllowCIDRs == nil {
			p.AllowCIDRs = []string{}
		}
		cp[i] = cpPublicPort(p)
	}
	if o.s.publicPorts == nil {
		o.s.publicPorts = map[string][]core.ServicePublicPort{}
	}
	if len(cp) == 0 {
		delete(o.s.publicPorts, serviceID)
	} else {
		o.s.publicPorts[serviceID] = cp
	}
	return nil
}

func (o *orgStore) HoldPublicPort(ctx context.Context, h *core.PublicPortHold) error {
	defer o.lock()()
	if h.InstanceID == "" || h.NodeID == "" || h.HostPort <= 0 || h.HostPort > 65535 || h.ContainerPort <= 0 || h.ContainerPort > 65535 || !core.ValidPublicPortProtocol(h.Protocol) {
		return fmt.Errorf("public port hold: %w", core.ErrInvalid)
	}
	inst, ok := o.s.instances[h.InstanceID]
	if !ok || inst.OrgID != o.org {
		return notFound("instance", h.InstanceID)
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now().UTC()
	}
	h.OrgID, h.ServiceID = o.org, inst.ServiceID
	if o.s.publicPortHolds == nil {
		o.s.publicPortHolds = map[string][]core.PublicPortHold{}
	}
	hs := o.s.publicPortHolds[h.InstanceID]
	replaced := false
	for i := range hs {
		if hs[i].Protocol == h.Protocol && hs[i].HostPort == h.HostPort {
			hs[i] = *h
			replaced = true
			break
		}
	}
	if !replaced {
		hs = append(hs, *h)
	}
	o.s.publicPortHolds[h.InstanceID] = hs
	return nil
}

func (o *orgStore) PublicPortHolds(ctx context.Context, serviceID string) ([]core.PublicPortHold, error) {
	defer o.lock()()
	out := []core.PublicPortHold{}
	for _, h := range o.s.livePublicPortHolds() {
		if h.OrgID == o.org && h.ServiceID == serviceID {
			out = append(out, h)
		}
	}
	return out, nil
}

func (o *orgStore) CountOrgPublicPorts(ctx context.Context, exceptServiceID string) (int, error) {
	defer o.lock()()
	n := 0
	for id, a := range o.s.externalRows() {
		if svc, live := o.s.services[id]; live && svc.OrgID == o.org && a.Enabled && id != exceptServiceID {
			n++
		}
	}
	for id, ps := range o.s.publicPorts {
		if svc, live := o.s.services[id]; live && svc.OrgID == o.org && id != exceptServiceID {
			n += len(ps)
		}
	}
	return n, nil
}

func (y *system) PortsInUse(ctx context.Context, nodeID string, protocol core.PublicPortProtocol, exceptServiceID string) ([]int, error) {
	if nodeID == "" {
		return nil, nil
	}
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[int]bool{}
	var out []int
	add := func(p int) {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if protocol == core.PublicPortTCP {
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
		for svc, nodes := range s.ingress {
			x, ok := s.externalRows()[svc]
			if _, live := s.services[svc]; ok && live && svc != exceptServiceID && x.Enabled && x.MultiIngress && x.Port > 0 && slices.Contains(nodes, nodeID) {
				add(x.Port)
			}
		}
	}
	for id, ps := range s.publicPorts {
		if _, live := s.services[id]; !live || id == exceptServiceID {
			continue
		}
		for _, p := range ps {
			if p.ListenerNodeID == nodeID && p.Protocol == protocol && p.HostPort > 0 {
				add(p.HostPort)
			}
		}
	}
	for _, h := range s.livePublicPortHolds() {
		if h.ServiceID != exceptServiceID && h.NodeID == nodeID && h.Protocol == protocol {
			add(h.HostPort)
		}
	}
	sort.Ints(out)
	return out, nil
}

func (y *system) AllServicePublicPorts(ctx context.Context) ([]core.ServicePublicPort, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.ServicePublicPort
	for id, ps := range s.publicPorts {
		if _, live := s.services[id]; !live {
			continue
		}
		for _, p := range ps {
			out = append(out, cpPublicPort(p))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceID != out[j].ServiceID {
			return out[i].ServiceID < out[j].ServiceID
		}
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
