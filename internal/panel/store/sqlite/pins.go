package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/evumi/berth/internal/core"
)

// SetNodeWarning rewrites only the warnings column, inside one IMMEDIATE transaction, so a
// concurrent whole-row node write (status, Hello) is never undone by it.
func (s *systemStore) SetNodeWarning(ctx context.Context, id, warning string, on bool) error {
	return s.d.atomic(ctx, func(t *DB) error {
		var raw string
		err := t.q.QueryRowContext(ctx, `SELECT warnings FROM nodes WHERE id = ?`, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("node %s: %w", id, core.ErrNotFound)
		}
		if err != nil {
			return err
		}
		var ws []string
		_ = json.Unmarshal([]byte(raw), &ws)
		has := slices.Contains(ws, warning)
		switch {
		case on == has:
			return nil
		case on:
			ws = append(ws, warning)
		default:
			ws = slices.DeleteFunc(ws, func(w string) bool { return w == warning })
		}
		if ws == nil {
			ws = []string{}
		}
		b, err := json.Marshal(ws)
		if err != nil {
			return err
		}
		_, err = t.q.ExecContext(ctx, `UPDATE nodes SET warnings = ? WHERE id = ?`, string(b), id)
		return err
	})
}

func (s *orgStore) UpdateEnvironmentIf(ctx context.Context, e *core.Environment, status core.EnvStatus, head string) error {
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE environments SET name = ?, status = ?, pr_number = ?, branch = ?, head_sha = ?, from_fork = ?,
			last_active = ?, pr_repo_id = ?, pr_connection_id = ? WHERE org_id = ? AND id = ? AND status = ? AND head_sha = ?`,
			e.Name, e.Status, e.PRNumber, e.Branch, e.HeadSHA, b2i(e.FromFork), ts(e.LastActive), e.PRRepoID, e.PRConnectionID, t.org, e.ID, status, head)
		if err != nil {
			return mapErr(err, "environment")
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		if _, err := t.Environment(ctx, e.ID); err != nil {
			return err
		}
		return fmt.Errorf("environment %s changed meanwhile: %w", e.ID, core.ErrConflict)
	})
}

func (s *orgStore) VolumeNode(ctx context.Context, serviceID, environmentID string) (string, error) {
	var node string
	err := s.d.q.QueryRowContext(ctx, `SELECT node_id FROM volume_nodes WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
		s.org, serviceID, environmentID).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return node, err
}

// SetVolumeNode upserts the pin. The service and environment are checked to be the org's
// (rule 2): an id of another org is core.ErrNotFound.
func (s *orgStore) SetVolumeNode(ctx context.Context, serviceID, environmentID, nodeID string) error {
	if nodeID == "" {
		_, err := s.d.q.ExecContext(ctx, `DELETE FROM volume_nodes WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
			s.org, serviceID, environmentID)
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `INSERT INTO volume_nodes (org_id, service_id, environment_id, node_id)
		SELECT ?, s.id, e.id, ? FROM services s JOIN environments e ON e.org_id = s.org_id
		WHERE s.org_id = ? AND s.id = ? AND e.id = ?
		ON CONFLICT (service_id, environment_id) DO UPDATE SET node_id = excluded.node_id`,
		s.org, nodeID, s.org, serviceID, environmentID)
	if err != nil {
		return mapErr(err, "volume node")
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("service %s in environment %s: %w", serviceID, environmentID, core.ErrNotFound)
	}
	return nil
}

// Stopped services, database members, and persistent or volume-backed sandboxes keep their data
// even without a live container.
func (s *orgStore) DataNodeIDs(ctx context.Context) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT DISTINCT node_id FROM (
		SELECT p.node_id AS node_id FROM (
			SELECT org_id, service_id, environment_id, node_id FROM volume_nodes WHERE org_id = ?
			UNION ALL
			SELECT org_id, service_id, environment_id, node_id FROM db_members WHERE org_id = ?
		) p
		JOIN services s ON s.org_id = p.org_id AND s.id = p.service_id
		JOIN environments e ON e.org_id = p.org_id AND e.id = p.environment_id
		WHERE p.node_id <> '' AND s.deleting_at = 0 AND e.status NOT IN ('deleted','archiving','archived')
		UNION
		SELECT node_id FROM sandboxes
		WHERE org_id = ? AND node_id <> ''
		  AND (storage_mode = 'volume' OR lifecycle_mode = 'persistent')
		  AND status NOT IN ('deleted','expired','failed')
	) d
	ORDER BY node_id`, s.org, s.org, s.org)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

// ---- database cluster members ----

func (s *orgStore) DBMembers(ctx context.Context, serviceID, environmentID string) ([]core.DBMember, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT ordinal, node_id, role, created_at, promotion_pending FROM db_members
		WHERE org_id = ? AND service_id = ? AND environment_id = ? ORDER BY ordinal`, s.org, serviceID, environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.DBMember
	for rows.Next() {
		m := core.DBMember{OrgID: s.org, ServiceID: serviceID, EnvironmentID: environmentID}
		var role string
		var created int64
		if err := rows.Scan(&m.Ordinal, &m.NodeID, &role, &created, &m.PromotionPending); err != nil {
			return nil, err
		}
		m.Role, m.CreatedAt = core.DBRole(role), fromTS(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *orgStore) ProjectDBMembers(ctx context.Context, projectID string) ([]core.DBMember, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT service_id, environment_id, ordinal, node_id, role, created_at, promotion_pending FROM db_members
		WHERE org_id = ? AND `+projectServices+` ORDER BY service_id, environment_id, ordinal`, s.org, s.org, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.DBMember
	for rows.Next() {
		m := core.DBMember{OrgID: s.org}
		var role string
		var created int64
		if err := rows.Scan(&m.ServiceID, &m.EnvironmentID, &m.Ordinal, &m.NodeID, &role, &created, &m.PromotionPending); err != nil {
			return nil, err
		}
		m.Role, m.CreatedAt = core.DBRole(role), fromTS(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

// PutDBMember upserts the member. The service and environment are checked to be the org's
// (rule 2): an id of another org is core.ErrNotFound.
func (s *orgStore) PutDBMember(ctx context.Context, m *core.DBMember) error {
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now()
	}
	m.OrgID = s.org
	res, err := s.d.q.ExecContext(ctx, `INSERT INTO db_members (org_id, service_id, environment_id, ordinal, node_id, role, created_at, promotion_pending)
		SELECT ?, s.id, e.id, ?, ?, ?, ?, ? FROM services s JOIN environments e ON e.org_id = s.org_id
		WHERE s.org_id = ? AND s.id = ? AND e.id = ?
		ON CONFLICT (service_id, environment_id, ordinal) DO UPDATE SET node_id = excluded.node_id, role = excluded.role, promotion_pending = excluded.promotion_pending`,
		s.org, m.Ordinal, m.NodeID, m.Role, ts(m.CreatedAt), m.PromotionPending, s.org, m.ServiceID, m.EnvironmentID)
	if err != nil {
		return mapErr(err, "database member")
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("service %s in environment %s: %w", m.ServiceID, m.EnvironmentID, core.ErrNotFound)
	}
	return nil
}

func (s *orgStore) SetDBPrimary(ctx context.Context, serviceID, environmentID string, ordinal int) error {
	return s.tx(ctx, func(t *orgStore) error {
		var one int
		err := t.d.q.QueryRowContext(ctx, `SELECT 1 FROM db_members WHERE org_id = ? AND service_id = ? AND environment_id = ? AND ordinal = ?`,
			t.org, serviceID, environmentID, ordinal).Scan(&one)
		if err != nil {
			return mapErr(err, "database member")
		}
		// Demote first: the partial unique index allows one primary at any moment.
		if _, err := t.d.q.ExecContext(ctx, `UPDATE db_members SET role = 'replica'
			WHERE org_id = ? AND service_id = ? AND environment_id = ? AND role = 'primary' AND ordinal <> ?`,
			t.org, serviceID, environmentID, ordinal); err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `UPDATE db_members SET role = 'primary', promotion_pending = 0 WHERE org_id = ? AND service_id = ? AND environment_id = ? AND ordinal = ?`,
			t.org, serviceID, environmentID, ordinal)
		return err
	})
}

func (s *orgStore) DeleteDBMember(ctx context.Context, serviceID, environmentID string, ordinal int) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM db_members WHERE org_id = ? AND service_id = ? AND environment_id = ? AND ordinal = ?`,
		s.org, serviceID, environmentID, ordinal)
	return err
}
