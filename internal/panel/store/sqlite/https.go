package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *orgStore) ProjectHTTPS(ctx context.Context, id string) (*store.HTTPSConfig, error) {
	if _, err := s.Project(ctx, id); err != nil {
		return nil, err
	}
	out := &store.HTTPSConfig{OrgID: s.org, ProjectID: id}
	var raw string
	err := s.d.q.QueryRowContext(ctx, `SELECT version,data FROM project_https WHERE org_id=? AND project_id=?`, s.org, id).Scan(&out.Version, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	version := out.Version
	if err = json.Unmarshal([]byte(raw), out); err != nil {
		return nil, err
	}
	out.OrgID, out.ProjectID, out.Version = s.org, id, version
	return out, nil
}
func (s *orgStore) PutProjectHTTPS(ctx context.Context, c *store.HTTPSConfig) error {
	if _, err := s.Project(ctx, c.ProjectID); err != nil {
		return err
	}
	c.OrgID = s.org
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if c.Version == 0 {
		res, err := s.d.q.ExecContext(ctx, `INSERT INTO project_https(org_id,project_id,version,data) VALUES(?,?,1,?) ON CONFLICT(project_id) DO NOTHING`, s.org, c.ProjectID, string(raw))
		if err != nil {
			return mapErr(err, "project HTTPS")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return core.ErrConflict
		}
	} else {
		res, err := s.d.q.ExecContext(ctx, `UPDATE project_https SET data=?,version=version+1 WHERE org_id=? AND project_id=? AND version=?`, string(raw), s.org, c.ProjectID, c.Version)
		if err != nil {
			return mapErr(err, "project HTTPS")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return core.ErrConflict
		}
	}
	c.Version++
	return nil
}
func (s *systemStore) HTTPSProjects(ctx context.Context) ([][2]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id,project_id FROM project_https ORDER BY org_id,project_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := [][2]string{}
	for rows.Next() {
		var v [2]string
		if err := rows.Scan(&v[0], &v[1]); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
