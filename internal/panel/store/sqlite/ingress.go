package sqlite

import (
	"context"
	"encoding/json"

	"github.com/evumi/berth/internal/core"
)

func (s *systemStore) SetNodeIngressPhase(ctx context.Context, id, expected, phase, message string) error {
	if !core.ValidIngressPhase(phase) || phase == "" || len(message) > 1024 {
		return core.ErrInvalid
	}
	// The admin-owned ingress flag is set by "ready" alone: only then has the Agent acknowledged
	// the commit of its public listener. Until then the node is a candidate (PreparingIngress),
	// outside the scheduled ingress set, so a rollback never has an early flag to revert. A node
	// that is already an ingress member never changes phase through here. Backend verification
	// results belong to one promotion attempt: a fresh start, a rollback or a failure clears them.
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET ingress_phase=?, ingress_error=?,
		ingress=CASE WHEN ?='ready' THEN 1 ELSE ingress END,
		ingress_backends=CASE WHEN ? IN ('preparing','rolling_back','failed') THEN '' ELSE ingress_backends END
		WHERE id=? AND ingress_phase=? AND (offline_state='' OR ?='rolling_back' OR ?='failed') AND ingress=0`,
		phase, message, phase, phase, id, expected, phase, phase)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.Node(ctx, id); err != nil {
			return err
		}
		return core.ErrConflict
	}
	return nil
}

func (s *systemStore) SetNodeIngressBackends(ctx context.Context, id string, hosts []core.IngressHostname) error {
	data := ""
	if len(hosts) > 0 {
		b, err := json.Marshal(hosts)
		if err != nil {
			return err
		}
		data = string(b)
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET ingress_backends = ? WHERE id = ?`, data, id)
	return affected(res, err, "node")
}
