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
			last_active = ?, pr_repo_id = ? WHERE org_id = ? AND id = ? AND status = ? AND head_sha = ?`,
			e.Name, e.Status, e.PRNumber, e.Branch, e.HeadSHA, b2i(e.FromFork), ts(e.LastActive), e.PRRepoID, t.org, e.ID, status, head)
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
