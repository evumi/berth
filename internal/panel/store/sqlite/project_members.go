package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
)

func (s *orgStore) ProjectMembers(ctx context.Context, projectID string) ([]core.ProjectMembership, []core.User, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT pm.org_id, pm.project_id, pm.user_id, pm.role, pm.created_by, pm.created_at, pm.updated_at,
		u.id, u.email, u.name, u.password_hash, u.created_at
		FROM project_memberships pm JOIN users u ON u.id = pm.user_id
		WHERE pm.org_id = ? AND pm.project_id = ? ORDER BY pm.created_at, u.email`, s.org, projectID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ms := []core.ProjectMembership{}
	us := []core.User{}
	for rows.Next() {
		var pm core.ProjectMembership
		var u core.User
		var role string
		var cr, up, uc int64
		if err := rows.Scan(&pm.OrgID, &pm.ProjectID, &pm.UserID, &role, &pm.CreatedBy, &cr, &up,
			&u.ID, &u.Email, &u.Name, &u.PasswordHash, &uc); err != nil {
			return nil, nil, err
		}
		pm.Role = core.NormalizeRole(core.Role(role))
		pm.CreatedAt, pm.UpdatedAt, u.CreatedAt = fromTS(cr), fromTS(up), fromTS(uc)
		ms = append(ms, pm)
		us = append(us, u)
	}
	return ms, us, rows.Err()
}

func (s *orgStore) AllProjectMemberships(ctx context.Context) ([]core.ProjectMembership, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, project_id, user_id, role, created_by, created_at, updated_at
		FROM project_memberships WHERE org_id = ? ORDER BY created_at, project_id, user_id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ProjectMembership{}
	for rows.Next() {
		var pm core.ProjectMembership
		var role string
		var cr, up int64
		if err := rows.Scan(&pm.OrgID, &pm.ProjectID, &pm.UserID, &role, &pm.CreatedBy, &cr, &up); err != nil {
			return nil, err
		}
		pm.Role = core.NormalizeRole(core.Role(role))
		pm.CreatedAt, pm.UpdatedAt = fromTS(cr), fromTS(up)
		out = append(out, pm)
	}
	return out, rows.Err()
}

func (s *orgStore) UserProjectMemberships(ctx context.Context, userID string) ([]core.ProjectMembership, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, project_id, user_id, role, created_by, created_at, updated_at
		FROM project_memberships WHERE org_id = ? AND user_id = ? ORDER BY created_at, project_id`, s.org, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ProjectMembership{}
	for rows.Next() {
		var pm core.ProjectMembership
		var role string
		var cr, up int64
		if err := rows.Scan(&pm.OrgID, &pm.ProjectID, &pm.UserID, &role, &pm.CreatedBy, &cr, &up); err != nil {
			return nil, err
		}
		pm.Role = core.NormalizeRole(core.Role(role))
		pm.CreatedAt, pm.UpdatedAt = fromTS(cr), fromTS(up)
		out = append(out, pm)
	}
	return out, rows.Err()
}

func (s *orgStore) ProjectMembership(ctx context.Context, projectID, userID string) (*core.ProjectMembership, error) {
	var pm core.ProjectMembership
	var role string
	var cr, up int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, project_id, user_id, role, created_by, created_at, updated_at
		FROM project_memberships WHERE org_id = ? AND project_id = ? AND user_id = ?`, s.org, projectID, userID).
		Scan(&pm.OrgID, &pm.ProjectID, &pm.UserID, &role, &pm.CreatedBy, &cr, &up)
	if err != nil {
		return nil, mapErr(err, "project membership")
	}
	pm.Role = core.NormalizeRole(core.Role(role))
	pm.CreatedAt, pm.UpdatedAt = fromTS(cr), fromTS(up)
	return &pm, nil
}

func (s *orgStore) PutProjectMembership(ctx context.Context, pm *core.ProjectMembership) error {
	role := core.NormalizeRole(pm.Role)
	if !core.ValidProjectRole(role) {
		return fmt.Errorf("project role: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Project(ctx, pm.ProjectID); err != nil {
			return err
		}
		// User must belong to this organization before receiving a project role.
		var orgRole string
		if err := t.d.q.QueryRowContext(ctx, `SELECT role FROM memberships WHERE org_id = ? AND user_id = ?`, t.org, pm.UserID).Scan(&orgRole); err != nil {
			return mapErr(err, "membership")
		}
		n := now()
		if pm.CreatedAt.IsZero() {
			pm.CreatedAt = n
		}
		if pm.UpdatedAt.IsZero() {
			pm.UpdatedAt = n
		}
		pm.OrgID = t.org
		pm.Role = role
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO project_memberships(org_id, project_id, user_id, role, created_by, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(org_id, project_id, user_id) DO UPDATE SET role = excluded.role, updated_at = excluded.updated_at`,
			t.org, pm.ProjectID, pm.UserID, role, pm.CreatedBy, ts(pm.CreatedAt), ts(pm.UpdatedAt))
		return mapErr(err, "project membership")
	})
}

func (s *orgStore) DeleteProjectMembership(ctx context.Context, projectID, userID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM project_memberships WHERE org_id = ? AND project_id = ? AND user_id = ?`, s.org, projectID, userID)
	return affected(res, err, "project membership")
}
