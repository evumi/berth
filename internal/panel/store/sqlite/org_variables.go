package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

const orgVariableCols = `id, org_id, key, ciphertext, nonce, last4, build_time, production, previews, project_ids, service_ids, updated_by, updated_at`

func scanOrgVariable(s scanner) (*core.OrgVariable, error) {
	var v core.OrgVariable
	var bt, prod, prev int
	var projects, services string
	var up int64
	if err := s.Scan(&v.ID, &v.OrgID, &v.Key, &v.Ciphertext, &v.Nonce, &v.Last4, &bt, &prod, &prev, &projects, &services, &v.UpdatedBy, &up); err != nil {
		return nil, err
	}
	v.BuildTime, v.Production, v.Previews, v.UpdatedAt = bt == 1, prod == 1, prev == 1, fromTS(up)
	if err := json.Unmarshal([]byte(projects), &v.ProjectIDs); err != nil {
		return nil, fmt.Errorf("org variable %s: project_ids: %w", v.ID, err)
	}
	if err := json.Unmarshal([]byte(services), &v.ServiceIDs); err != nil {
		return nil, fmt.Errorf("org variable %s: service_ids: %w", v.ID, err)
	}
	if v.ProjectIDs == nil {
		v.ProjectIDs = []string{}
	}
	if v.ServiceIDs == nil {
		v.ServiceIDs = []string{}
	}
	return &v, nil
}

// SetOrgVariable upserts by key. Scoped projects and services are loaded through this org, so
// another org's id is "not found" and never becomes part of the scope.
func (s *orgStore) SetOrgVariable(ctx context.Context, v *core.OrgVariable) error {
	if v.Key == "" || len(v.Nonce) == 0 || v.Ciphertext == nil {
		return fmt.Errorf("org variable: key and ciphertext required: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		// Only ids this write adds are checked: a stored id whose project or service was
		// deleted stays (the scope never widens) and never blocks a rotation.
		had := map[string]bool{}
		if cur, err := scanOrgVariable(t.d.q.QueryRowContext(ctx, `SELECT `+orgVariableCols+` FROM org_variables WHERE org_id = ? AND key = ?`, t.org, v.Key)); err == nil {
			for _, id := range append(cur.ProjectIDs, cur.ServiceIDs...) {
				had[id] = true
			}
		} else if err = mapErr(err, "org variable"); !errors.Is(err, core.ErrNotFound) {
			return err
		}
		for _, id := range v.ProjectIDs {
			if had[id] {
				continue
			}
			if _, err := t.Project(ctx, id); err != nil {
				return err
			}
		}
		for _, id := range v.ServiceIDs {
			if had[id] {
				continue
			}
			if _, err := t.Service(ctx, id); err != nil {
				return err
			}
		}
		projects, err := json.Marshal(nonNil(v.ProjectIDs))
		if err != nil {
			return err
		}
		services, err := json.Marshal(nonNil(v.ServiceIDs))
		if err != nil {
			return err
		}
		v.OrgID = t.org
		v.ID = ids.New(ids.OrgVariable) // identity is (org, key); a caller-supplied id is never trusted
		if v.UpdatedAt.IsZero() {
			v.UpdatedAt = now()
		}
		err = t.d.q.QueryRowContext(ctx, `INSERT INTO org_variables(`+orgVariableCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id, key) DO UPDATE SET ciphertext=excluded.ciphertext, nonce=excluded.nonce, last4=excluded.last4,
			build_time=excluded.build_time, production=excluded.production, previews=excluded.previews,
			project_ids=excluded.project_ids, service_ids=excluded.service_ids, updated_by=excluded.updated_by, updated_at=excluded.updated_at
			RETURNING id`,
			v.ID, t.org, v.Key, v.Ciphertext, v.Nonce, v.Last4, b2i(v.BuildTime), b2i(v.Production), b2i(v.Previews),
			string(projects), string(services), v.UpdatedBy, ts(v.UpdatedAt)).Scan(&v.ID)
		return mapErr(err, "org variable")
	})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *orgStore) OrgVariable(ctx context.Context, id string) (*core.OrgVariable, error) {
	v, err := scanOrgVariable(s.d.q.QueryRowContext(ctx, `SELECT `+orgVariableCols+` FROM org_variables WHERE org_id = ? AND id = ?`, s.org, id))
	return v, mapErr(err, "org variable")
}

func (s *orgStore) OrgVariables(ctx context.Context) ([]core.OrgVariable, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+orgVariableCols+` FROM org_variables WHERE org_id = ? ORDER BY key`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.OrgVariable
	for rows.Next() {
		v, err := scanOrgVariable(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteOrgVariable(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM org_variables WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "org variable")
}
