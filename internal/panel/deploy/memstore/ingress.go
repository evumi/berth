package memstore

import (
	"context"
	"slices"

	"github.com/evumi/berth/internal/core"
)

func (y *system) SetNodeIngressPhase(ctx context.Context, id, expected, phase, message string) error {
	if !core.ValidIngressPhase(phase) || phase == "" || len(message) > 1024 {
		return core.ErrInvalid
	}
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return core.ErrNotFound
	}
	if n.Ingress || n.IngressPhase != expected || (n.OfflineState != core.NodeInService && phase != "rolling_back" && phase != "failed") {
		return core.ErrConflict
	}
	n.IngressPhase, n.IngressError = phase, message
	switch phase {
	case "ready":
		// Only the Agent's acknowledged commit makes the node an ingress member (sqlite CAS).
		n.Ingress = true
	case "preparing", "rolling_back", "failed":
		n.IngressBackends = nil
	}
	return nil
}

func (y *system) SetNodeIngressBackends(ctx context.Context, id string, hosts []core.IngressHostname) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.IngressBackends = nil
	if len(hosts) > 0 {
		n.IngressBackends = slices.Clone(hosts)
		for i := range n.IngressBackends {
			n.IngressBackends[i].Instances = slices.Clone(hosts[i].Instances)
		}
	}
	return nil
}
