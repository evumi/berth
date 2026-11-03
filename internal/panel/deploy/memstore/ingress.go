package memstore

import (
	"context"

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
	if (n.Ingress && n.IngressPhase != "activating") || n.IngressPhase != expected || (n.OfflineState != core.NodeInService && phase != "rolling_back" && phase != "failed") {
		return core.ErrConflict
	}
	n.IngressPhase, n.IngressError = phase, message
	switch {
	case expected == "activating" && (phase == "rolling_back" || phase == "failed"):
		// The node never got the Agent's commit ACK: revert the early admin-owned flag so it
		// stops being treated as a route/WAF/geo member of the ingress set.
		n.Ingress = false
	case phase == "ready" || phase == "activating":
		n.Ingress = true
	}
	return nil
}
