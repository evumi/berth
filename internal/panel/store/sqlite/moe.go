package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/evumi/berth/internal/core"
)

func (s *orgStore) CreateScriptVersion(ctx context.Context, v *core.ScriptVersion) error {
	if (v.Kind == "notification") != (v.ProjectID == "") {
		return core.ErrInvalid
	}
	if err := v.Validate(); err != nil {
		return err
	}
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.scriptScope(ctx, v.ProjectID); err != nil {
			return err
		}
		var count int
		if err := t.d.q.QueryRowContext(ctx, `SELECT count(*) FROM script_versions WHERE org_id=? AND project_id=?`, t.org, v.ProjectID).Scan(&count); err != nil {
			return err
		}
		if count >= 100 {
			return core.ErrConflict
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO script_versions(id,org_id,project_id,version) VALUES(?,?,?,?)`, v.ID, t.org, v.ProjectID, b)
		return mapErr(err, "script version")
	})
}
func (s *orgStore) ScriptVersion(ctx context.Context, id string) (*core.ScriptVersion, error) {
	var b []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT version FROM script_versions WHERE org_id=? AND id=?`, s.org, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var v core.ScriptVersion
	err = json.Unmarshal(b, &v)
	return &v, err
}
func (s *orgStore) ScriptVersions(ctx context.Context, project string) ([]core.ScriptVersion, error) {
	if err := s.scriptScope(ctx, project); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT version FROM script_versions WHERE org_id=? AND project_id=? ORDER BY id DESC LIMIT 100`, s.org, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ScriptVersion{}
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		var v core.ScriptVersion
		if err = json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *orgStore) ScriptBindings(ctx context.Context, project string) ([]core.ScriptBinding, error) {
	if err := s.scriptScope(ctx, project); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT kind,version_id,fail_closed,revision FROM script_bindings WHERE org_id=? AND project_id=?`, s.org, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ScriptBinding{}
	for rows.Next() {
		v := core.ScriptBinding{ProjectID: project}
		if err = rows.Scan(&v.Kind, &v.VersionID, &v.FailClosed, &v.Revision); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *orgStore) PutScriptBinding(ctx context.Context, v core.ScriptBinding) error {
	if (v.Kind == "notification") != (v.ProjectID == "") {
		return core.ErrInvalid
	}
	switch v.Kind {
	case "request", "webhook", "deploy", "notification":
	default:
		return core.ErrInvalid
	}
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.scriptScope(ctx, v.ProjectID); err != nil {
			return err
		}
		if v.VersionID != "" {
			ver, err := t.ScriptVersion(ctx, v.VersionID)
			if err != nil {
				return err
			}
			if ver.ProjectID != v.ProjectID || ver.Kind != v.Kind {
				return core.ErrNotFound
			}
		}
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO script_bindings(org_id,project_id,kind,version_id,fail_closed,revision) SELECT ?,?,?,?,?,1 WHERE ?=0 ON CONFLICT(org_id,project_id,kind) DO NOTHING`, t.org, v.ProjectID, v.Kind, v.VersionID, v.FailClosed, v.Revision)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		res, err = t.d.q.ExecContext(ctx, `UPDATE script_bindings SET version_id=?,fail_closed=?,revision=revision+1 WHERE org_id=? AND project_id=? AND kind=? AND revision=?`, v.VersionID, v.FailClosed, t.org, v.ProjectID, v.Kind, v.Revision)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return core.ErrConflict
		}
		return nil
	})
}
func (s *orgStore) ScriptDecision(ctx context.Context, id string) (*core.ScriptDecision, error) {
	if _, err := s.Deployment(ctx, id); err != nil {
		return nil, err
	}
	var b []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT decision FROM script_decisions WHERE org_id=? AND deployment_id=?`, s.org, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var v core.ScriptDecision
	err = json.Unmarshal(b, &v)
	return &v, err
}
func (s *orgStore) PutScriptDecision(ctx context.Context, v core.ScriptDecision) error {
	return s.tx(ctx, func(t *orgStore) error {
		d, err := t.Deployment(ctx, v.DeploymentID)
		if err != nil {
			return err
		}
		if v.VersionID != "" {
			ver, err := t.ScriptVersion(ctx, v.VersionID)
			if err != nil {
				return err
			}
			svc, err := t.Service(ctx, d.ServiceID)
			if err != nil {
				return err
			}
			if ver.Kind != "deploy" || ver.ProjectID != svc.ProjectID {
				return core.ErrNotFound
			}
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO script_decisions(org_id,deployment_id,decision) VALUES(?,?,?)`, t.org, v.DeploymentID, b)
		return mapErr(err, "script decision")
	})
}

func (s *orgStore) scriptScope(ctx context.Context, project string) error {
	if project == "" {
		_, err := s.Get(ctx)
		return err
	}
	_, err := s.Project(ctx, project)
	return err
}
