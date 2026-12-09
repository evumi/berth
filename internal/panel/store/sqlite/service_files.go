package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

const serviceFileCols = `id, org_id, project_id, environment_id, service_id, path, mode, uid, gid, size, ciphertext, nonce, updated_by, updated_at`

func scanServiceFile(s scanner) (*core.ServiceFile, error) {
	var f core.ServiceFile
	var up int64
	if err := s.Scan(&f.ID, &f.OrgID, &f.ProjectID, &f.EnvironmentID, &f.ServiceID, &f.Path, &f.Mode, &f.UID, &f.GID, &f.Size,
		&f.Ciphertext, &f.Nonce, &f.UpdatedBy, &up); err != nil {
		return nil, err
	}
	f.UpdatedAt = fromTS(up)
	return &f, nil
}

// SetServiceFile upserts by (environment, service, path) inside one transaction that also
// checks the service's whole file set against the limits.
func (s *orgStore) SetServiceFile(ctx context.Context, f *core.ServiceFile) error {
	if f.ServiceID == "" || len(f.Nonce) == 0 || f.Ciphertext == nil {
		return fmt.Errorf("service file: service and ciphertext required: %w", core.ErrInvalid)
	}
	if err := core.ValidateServiceFile(f.Path, f.Mode, f.UID, f.GID, f.Size); err != nil {
		return fmt.Errorf("service file: %v: %w", err, core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, f.EnvironmentID)
		if err != nil {
			return err
		}
		if f.ProjectID != "" && f.ProjectID != env.ProjectID {
			return fmt.Errorf("service file: project does not match environment: %w", core.ErrInvalid)
		}
		svc, err := t.Service(ctx, f.ServiceID)
		if err != nil {
			return err
		}
		if svc.ProjectID != env.ProjectID {
			return fmt.Errorf("service file: service %s: %w", f.ServiceID, core.ErrNotFound)
		}
		cur, err := t.ServiceFiles(ctx, env.ID, svc.ID)
		if err != nil {
			return err
		}
		set := []core.ServiceFile{*f}
		for _, c := range cur {
			if c.Path != f.Path {
				set = append(set, c)
			}
		}
		if err := core.ValidateServiceFileSet(set); err != nil {
			return fmt.Errorf("service file: %v: %w", err, core.ErrInvalid)
		}
		f.OrgID, f.ProjectID = t.org, env.ProjectID
		f.ID = ids.New(ids.ServiceFile)
		if f.UpdatedAt.IsZero() {
			f.UpdatedAt = now()
		}
		err = t.d.q.QueryRowContext(ctx, `INSERT INTO service_files(`+serviceFileCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(environment_id, service_id, path) DO UPDATE SET mode=excluded.mode, uid=excluded.uid, gid=excluded.gid,
			size=excluded.size, ciphertext=excluded.ciphertext, nonce=excluded.nonce,
			updated_by=excluded.updated_by, updated_at=excluded.updated_at
			RETURNING id`,
			f.ID, t.org, f.ProjectID, f.EnvironmentID, f.ServiceID, f.Path, f.Mode, f.UID, f.GID, f.Size, f.Ciphertext, f.Nonce, f.UpdatedBy, ts(f.UpdatedAt)).
			Scan(&f.ID)
		return mapErr(err, "service file")
	})
}

func (s *orgStore) ServiceFile(ctx context.Context, id string) (*core.ServiceFile, error) {
	f, err := scanServiceFile(s.d.q.QueryRowContext(ctx, `SELECT `+serviceFileCols+` FROM service_files WHERE org_id = ? AND id = ?`, s.org, id))
	return f, mapErr(err, "service file")
}

func (s *orgStore) ServiceFiles(ctx context.Context, environmentID, serviceID string) ([]core.ServiceFile, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+serviceFileCols+` FROM service_files WHERE org_id = ? AND environment_id = ? AND service_id = ? ORDER BY path`, s.org, environmentID, serviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.ServiceFile
	for rows.Next() {
		f, err := scanServiceFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteServiceFile(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM service_files WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "service file")
}
