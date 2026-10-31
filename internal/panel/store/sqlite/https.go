package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *orgStore) OrgHTTPS(ctx context.Context) (*store.HTTPSConfig, error) {
	out := &store.HTTPSConfig{OrgID: s.org}
	var raw string
	err := s.d.q.QueryRowContext(ctx, `SELECT version,data FROM org_https WHERE org_id=?`, s.org).Scan(&out.Version, &raw)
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
	out.OrgID, out.Version = s.org, version
	return out, nil
}

func (s *orgStore) PutOrgHTTPS(ctx context.Context, c *store.HTTPSConfig) error {
	c.OrgID = s.org
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if c.Version == 0 {
		res, err := s.d.q.ExecContext(ctx, `INSERT INTO org_https(org_id,version,data) VALUES(?,1,?) ON CONFLICT(org_id) DO NOTHING`, s.org, string(raw))
		if err != nil {
			return mapErr(err, "org HTTPS")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return core.ErrConflict
		}
	} else {
		res, err := s.d.q.ExecContext(ctx, `UPDATE org_https SET data=?,version=version+1 WHERE org_id=? AND version=?`, string(raw), s.org, c.Version)
		if err != nil {
			return mapErr(err, "org HTTPS")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return core.ErrConflict
		}
	}
	c.Version++
	return nil
}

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

func (s *systemStore) HTTPSOrgs(ctx context.Context) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT DISTINCT org_id FROM org_https ORDER BY org_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			return nil, err
		}
		out = append(out, org)
	}
	return out, rows.Err()
}

// HTTPSProjects is deprecated; kept for backward compat in T1.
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

// backfillOrgHTTPS migrates project_https to org_https by merging all projects of the same org.
// Backfill is a schema operation; migration is implicit and idempotent.
func (d *DB) backfillOrgHTTPS(ctx context.Context) error {
	rows, err := d.q.QueryContext(ctx, `SELECT DISTINCT org_id FROM project_https ORDER BY org_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var orgs []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			return err
		}
		orgs = append(orgs, org)
	}
	if err = rows.Err(); err != nil {
		return err
	}

	for _, org := range orgs {
		var exists int
		if err := d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM org_https WHERE org_id = ?`, org).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}

		rows, err := d.q.QueryContext(ctx, `SELECT version, data FROM project_https WHERE org_id = ? ORDER BY project_id`, org)
		if err != nil {
			return err
		}

		merged := &store.HTTPSConfig{OrgID: org}
		seenProviders := map[string]bool{}
		for rows.Next() {
			var version int64
			var data string
			if err := rows.Scan(&version, &data); err != nil {
				rows.Close()
				return err
			}
			var cfg store.HTTPSConfig
			if err := json.Unmarshal([]byte(data), &cfg); err != nil {
				rows.Close()
				return err
			}
			// Providers keep their ids. Their credentials stay sealed under the project
			// AAD (the key box is not open during migrations), so LegacyProjectID records
			// the project for the decrypt fallback until the next credential rotation.
			for _, p := range cfg.Providers {
				if seenProviders[p.ID] {
					continue
				}
				if p.LegacyProjectID == "" {
					p.LegacyProjectID = cfg.ProjectID
				}
				merged.Providers = append(merged.Providers, p)
				seenProviders[p.ID] = true
			}
			// Requests remember the project they were made from, for display and filtering.
			for _, req := range cfg.Requests {
				if req.ProjectID == "" {
					req.ProjectID = cfg.ProjectID
				}
				merged.Requests = append(merged.Requests, req)
			}
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}

		merged.Version = 1
		rawData, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		_, err = d.q.ExecContext(ctx, `INSERT INTO org_https(org_id, version, data) VALUES (?, ?, ?)`,
			org, merged.Version, string(rawData))
		if err != nil {
			return err
		}
	}
	return nil
}
