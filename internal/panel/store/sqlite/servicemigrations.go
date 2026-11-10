package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/evumi/berth/internal/core"
)

const migrationCols = `id, org_id, service_id, environment_id, from_node_id, to_node_id, state, phase, reason, volumes, created_by, created_at, finished_at, source_cleanup_at, source_removed_at, copied_bytes, dormant`

func scanMigrations(rows *sql.Rows) ([]core.ServiceMigration, error) {
	defer rows.Close()
	out := []core.ServiceMigration{}
	for rows.Next() {
		var m core.ServiceMigration
		var volumes string
		var created, finished, cleanup, removed int64
		var dormant int
		if err := rows.Scan(&m.ID, &m.OrgID, &m.ServiceID, &m.EnvironmentID, &m.FromNodeID, &m.ToNodeID, &m.State, &m.Phase, &m.Reason,
			&volumes, &m.CreatedBy, &created, &finished, &cleanup, &removed, &m.CopiedBytes, &dormant); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(volumes), &m.Volumes); err != nil {
			return nil, fmt.Errorf("service migration %s volumes: %w", m.ID, err)
		}
		if m.Volumes == nil {
			m.Volumes = []string{}
		}
		m.Dormant = dormant != 0
		m.CreatedAt, m.FinishedAt, m.SourceCleanupAt, m.SourceRemovedAt = fromTS(created), fromTS(finished), fromTS(cleanup), fromTS(removed)
		out = append(out, m)
	}
	return out, rows.Err()
}

func migrationVolumes(m *core.ServiceMigration) string {
	if m.Volumes == nil {
		return "[]"
	}
	return jsonCol(m.Volumes)
}

// CreateServiceMigration inserts the row only when the service and the environment are the
// org's (rule 2): an id of another org is core.ErrNotFound.
func (s *orgStore) CreateServiceMigration(ctx context.Context, m *core.ServiceMigration) error {
	res, err := s.d.q.ExecContext(ctx, `INSERT INTO service_migrations (`+migrationCols+`)
		SELECT ?, ?, sv.id, e.id, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		FROM services sv JOIN environments e ON e.org_id = sv.org_id
		WHERE sv.org_id = ? AND sv.id = ? AND e.id = ?`,
		m.ID, s.org, m.FromNodeID, m.ToNodeID, string(m.State), m.Phase, m.Reason, migrationVolumes(m), m.CreatedBy,
		ts(m.CreatedAt), ts(m.FinishedAt), ts(m.SourceCleanupAt), ts(m.SourceRemovedAt), m.CopiedBytes, b2i(m.Dormant),
		s.org, m.ServiceID, m.EnvironmentID)
	if err != nil {
		return mapErr(err, "service migration")
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("service %s in environment %s: %w", m.ServiceID, m.EnvironmentID, core.ErrNotFound)
	}
	m.OrgID = s.org
	return nil
}

func (s *orgStore) UpdateServiceMigration(ctx context.Context, m *core.ServiceMigration) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE service_migrations SET state = ?, phase = ?, reason = ?, volumes = ?,
		finished_at = ?, source_cleanup_at = ?, source_removed_at = ?, copied_bytes = ? WHERE org_id = ? AND id = ?`,
		string(m.State), m.Phase, m.Reason, migrationVolumes(m), ts(m.FinishedAt), ts(m.SourceCleanupAt), ts(m.SourceRemovedAt), m.CopiedBytes, s.org, m.ID)
	if err != nil {
		return mapErr(err, "service migration")
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("service migration %s: %w", m.ID, core.ErrNotFound)
	}
	return nil
}

func (s *orgStore) ServiceMigrations(ctx context.Context, serviceID string, limit int) ([]core.ServiceMigration, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+migrationCols+` FROM service_migrations
		WHERE org_id = ? AND service_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, s.org, serviceID, limit)
	if err != nil {
		return nil, err
	}
	return scanMigrations(rows)
}

func (s *systemStore) PendingServiceMigrations(ctx context.Context) ([]core.ServiceMigration, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+migrationCols+` FROM service_migrations
		WHERE state = 'moving' OR (state = 'done' AND source_removed_at = 0 AND source_cleanup_at > 0)
		ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	return scanMigrations(rows)
}
