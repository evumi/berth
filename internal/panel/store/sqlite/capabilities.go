package sqlite

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *orgStore) ProjectCapabilities(ctx context.Context, projectID string) ([]string, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT name FROM project_capabilities WHERE org_id = ? AND project_id = ? ORDER BY name`, s.org, projectID)
	if err != nil {
		return nil, mapErr(err, "capabilities")
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *orgStore) SetProjectCapability(ctx context.Context, projectID, name string, enabled bool, by string, at time.Time) error {
	if !slices.Contains(core.Capabilities, name) {
		return fmt.Errorf("capability %q: %w", name, core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		p, err := t.Project(ctx, projectID)
		if err != nil {
			return err
		}
		if !enabled {
			_, err := t.d.q.ExecContext(ctx, `DELETE FROM project_capabilities WHERE org_id = ? AND project_id = ? AND name = ?`, t.org, p.ID, name)
			return mapErr(err, "capability")
		}
		if p.Deleting {
			return fmt.Errorf("project %s is being deleted: %w", p.ID, core.ErrNotFound)
		}
		if at.IsZero() {
			at = now()
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO project_capabilities(project_id, org_id, name, enabled_at, enabled_by) VALUES (?,?,?,?,?)
			ON CONFLICT(project_id, name) DO NOTHING`, p.ID, t.org, name, ts(at), by)
		return mapErr(err, "capability")
	})
}

const valkeyCols = `org_id, project_id, service_id, status, error, memory_limit_mb, used_bytes, created_at, updated_at`

func scanValkey(s scanner) (*store.ProjectValkey, error) {
	var v store.ProjectValkey
	var created, updated int64
	if err := s.Scan(&v.OrgID, &v.ProjectID, &v.ServiceID, &v.Status, &v.Error, &v.MemoryLimitMB, &v.UsedBytes, &created, &updated); err != nil {
		return nil, err
	}
	v.CreatedAt, v.UpdatedAt = fromTS(created), fromTS(updated)
	return &v, nil
}

func (s *orgStore) ProjectValkey(ctx context.Context, projectID string) (*store.ProjectValkey, error) {
	v, err := scanValkey(s.d.q.QueryRowContext(ctx, `SELECT `+valkeyCols+` FROM project_valkeys WHERE org_id = ? AND project_id = ?`, s.org, projectID))
	return v, mapErr(err, "project valkey")
}

func (s *orgStore) CreateProjectValkey(ctx context.Context, v *store.ProjectValkey) error {
	if v.ServiceID == "" || v.MemoryLimitMB <= 0 {
		return fmt.Errorf("project valkey: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		p, err := t.Project(ctx, v.ProjectID)
		if err != nil {
			return err
		}
		if p.Deleting {
			return fmt.Errorf("project %s is being deleted: %w", p.ID, core.ErrNotFound)
		}
		at := v.CreatedAt
		if at.IsZero() {
			at = now()
		}
		status := v.Status
		if status == "" {
			status = store.ValkeyProvisioning
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO project_valkeys(`+valkeyCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
			t.org, p.ID, v.ServiceID, status, v.Error, v.MemoryLimitMB, v.UsedBytes, ts(at), ts(at))
		if err != nil {
			return mapErr(err, "project valkey")
		}
		v.OrgID, v.Status, v.CreatedAt, v.UpdatedAt = t.org, status, at, at
		return nil
	})
}

func (s *orgStore) SetProjectValkeyStatus(ctx context.Context, projectID, serviceID string, from []string, status, errMsg string, at time.Time) error {
	if at.IsZero() {
		at = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		cur, err := t.ProjectValkey(ctx, projectID)
		if err != nil {
			return err
		}
		if cur.ServiceID != serviceID {
			return fmt.Errorf("project valkey of service %s: %w", serviceID, core.ErrNotFound)
		}
		if len(from) > 0 && !slices.Contains(from, cur.Status) {
			return fmt.Errorf("project valkey is %s: %w", cur.Status, core.ErrConflict)
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE project_valkeys SET status = ?, error = ?, updated_at = ? WHERE org_id = ? AND project_id = ? AND service_id = ?`,
			status, errMsg, ts(at), t.org, projectID, serviceID)
		return affected(res, err, "project valkey")
	})
}

func (s *orgStore) SetProjectValkeyUsage(ctx context.Context, projectID string, usedBytes int64, at time.Time) error {
	if at.IsZero() {
		at = now()
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE project_valkeys SET used_bytes = ?, updated_at = ? WHERE org_id = ? AND project_id = ?`,
		usedBytes, ts(at), s.org, projectID)
	return affected(res, err, "project valkey")
}

func (s *orgStore) DeleteProjectValkey(ctx context.Context, projectID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM valkey_users WHERE org_id = ? AND project_id = ?`, t.org, projectID); err != nil {
			return mapErr(err, "valkey users")
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM project_valkeys WHERE org_id = ? AND project_id = ?`, t.org, projectID)
		return affected(res, err, "project valkey")
	})
}

const valkeyUserCols = `org_id, project_id, environment_id, username, secret_cipher, secret_nonce, created_at`

func scanValkeyUser(s scanner) (*store.ValkeyUser, error) {
	var u store.ValkeyUser
	var created int64
	if err := s.Scan(&u.OrgID, &u.ProjectID, &u.EnvironmentID, &u.Username, &u.Cipher, &u.Nonce, &created); err != nil {
		return nil, err
	}
	u.CreatedAt = fromTS(created)
	return &u, nil
}

func (s *orgStore) ValkeyUser(ctx context.Context, environmentID string) (*store.ValkeyUser, error) {
	u, err := scanValkeyUser(s.d.q.QueryRowContext(ctx, `SELECT `+valkeyUserCols+` FROM valkey_users WHERE org_id = ? AND environment_id = ?`,
		s.org, environmentID))
	return u, mapErr(err, "valkey user")
}

func (s *orgStore) ValkeyUsers(ctx context.Context, projectID string) ([]store.ValkeyUser, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+valkeyUserCols+` FROM valkey_users WHERE org_id = ? AND project_id = ? ORDER BY environment_id`,
		s.org, projectID)
	if err != nil {
		return nil, mapErr(err, "valkey users")
	}
	defer rows.Close()
	var out []store.ValkeyUser
	for rows.Next() {
		u, err := scanValkeyUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (s *orgStore) CreateValkeyUser(ctx context.Context, u *store.ValkeyUser) (*store.ValkeyUser, error) {
	if u.Username == "" || len(u.Cipher) == 0 {
		return nil, fmt.Errorf("valkey user: %w", core.ErrInvalid)
	}
	var out *store.ValkeyUser
	err := s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, u.EnvironmentID)
		if err != nil {
			return err
		}
		if _, err := t.ProjectValkey(ctx, env.ProjectID); err != nil {
			return err
		}
		created := u.CreatedAt
		if created.IsZero() {
			created = now()
		}
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO valkey_users(`+valkeyUserCols+`) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(environment_id) DO NOTHING`, t.org, env.ProjectID, env.ID, u.Username, u.Cipher, u.Nonce, ts(created)); err != nil {
			return mapErr(err, "valkey user")
		}
		out, err = t.ValkeyUser(ctx, env.ID)
		return err
	})
	return out, err
}

func (s *orgStore) DeleteValkeyUser(ctx context.Context, environmentID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM valkey_users WHERE org_id = ? AND environment_id = ?`, s.org, environmentID)
	return affected(res, err, "valkey user")
}

func (s *systemStore) ProjectValkeys(ctx context.Context) ([]store.ProjectValkey, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+valkeyCols+` FROM project_valkeys ORDER BY org_id, project_id`)
	if err != nil {
		return nil, mapErr(err, "project valkeys")
	}
	defer rows.Close()
	var out []store.ProjectValkey
	for rows.Next() {
		v, err := scanValkey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}
