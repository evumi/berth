package sqlite

import (
	"context"

	"github.com/evumi/berth/internal/core"
)

func (s *systemStore) SetNodeIngressPhase(ctx context.Context, id, expected, phase, message string) error {
	if !core.ValidIngressPhase(phase) || phase == "" || len(message) > 1024 {
		return core.ErrInvalid
	}
	// The node never got the Agent's commit ACK while leaving "activating" for rolling_back or
	// failed: revert the early admin-owned flag so it stops being treated as a route/WAF/geo
	// member of the ingress set. Otherwise the usual rule applies: activating/ready sets it,
	// anything else leaves it alone.
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET ingress_phase=?, ingress_error=?, ingress=CASE WHEN ?='activating' AND ? IN ('rolling_back','failed') THEN 0 WHEN ? IN ('activating','ready') THEN 1 ELSE ingress END WHERE id=? AND ingress_phase=? AND (offline_state='' OR ?='rolling_back' OR ?='failed') AND (ingress=0 OR ingress_phase='activating')`, phase, message, expected, phase, phase, id, expected, phase, phase)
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
