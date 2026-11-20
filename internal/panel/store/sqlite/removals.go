package sqlite

import (
	"context"

	"github.com/evumi/berth/internal/core"
)

// The durable cleanup queue (migration 0017). A system table: entries are written by the
// orchestrator from server-side data (an instance or service it loaded through Org), never from
// request input, and each names its org.

const removalCols = `id, org_id, node_id, kind, container_id, instance_id, service_id, environment_id, to_state, attempts, last_error, created_at`

func (s *systemStore) PutRemoval(ctx context.Context, r *core.Removal) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO removals(`+removalCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (id) DO UPDATE SET org_id = excluded.org_id, container_id = excluded.container_id,
			instance_id = excluded.instance_id, service_id = excluded.service_id,
			environment_id = excluded.environment_id, to_state = excluded.to_state,
			attempts = excluded.attempts, last_error = excluded.last_error`,
		r.ID, r.OrgID, r.NodeID, string(r.Kind), r.ContainerID, r.InstanceID, r.ServiceID, r.EnvironmentID,
		string(r.To), r.Attempts, r.LastError, ts(r.CreatedAt))
	return mapErr(err, "removal")
}

func (s *systemStore) DeleteRemoval(ctx context.Context, id string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM removals WHERE id = ?`, id)
	return err
}

func (s *systemStore) Removals(ctx context.Context, nodeID string) ([]core.Removal, error) {
	q, args := `SELECT `+removalCols+` FROM removals ORDER BY created_at, id`, []any{}
	if nodeID != "" {
		q, args = `SELECT `+removalCols+` FROM removals WHERE node_id = ? ORDER BY created_at, id`, []any{nodeID}
	}
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Removal
	for rows.Next() {
		var r core.Removal
		var kind, to string
		var created int64
		if err := rows.Scan(&r.ID, &r.OrgID, &r.NodeID, &kind, &r.ContainerID, &r.InstanceID, &r.ServiceID,
			&r.EnvironmentID, &to, &r.Attempts, &r.LastError, &created); err != nil {
			return nil, err
		}
		r.Kind, r.To, r.CreatedAt = core.RemovalKind(kind), core.InstanceState(to), fromTS(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *systemStore) DeletingServices(ctx context.Context) ([][2]string, error) {
	return s.pairs(ctx, `SELECT org_id, id FROM services WHERE deleting_at <> 0 ORDER BY deleting_at, id`)
}

func (s *systemStore) PausedServices(ctx context.Context) ([][2]string, error) {
	return s.pairs(ctx, `SELECT org_id, id FROM services WHERE paused_at <> 0 AND deleting_at = 0 ORDER BY paused_at, id`)
}

func (s *systemStore) DeletingProjects(ctx context.Context) ([][2]string, error) {
	return s.pairs(ctx, `SELECT org_id, id FROM projects WHERE deleting_at <> 0 ORDER BY deleting_at, id`)
}

func (s *systemStore) pairs(ctx context.Context, q string) ([][2]string, error) {
	rows, err := s.d.q.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
