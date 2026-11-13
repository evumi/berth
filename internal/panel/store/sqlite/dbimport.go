package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Database import history (migration 0086).

const importCols = `id, org_id, service_id, environment_id, status, source, filename, source_url, size_bytes, format, preflight,
	options, backup_id, applied_bytes, error, log, created_by, started_by, created_at, started_at, finished_at`

func scanImport(sc scanner) (*store.DatabaseImport, error) {
	var im store.DatabaseImport
	var st, pre, opts string
	var at, started, fin int64
	if err := sc.Scan(&im.ID, &im.OrgID, &im.ServiceID, &im.EnvironmentID, &st, &im.Source, &im.Filename, &im.SourceURL, &im.SizeBytes,
		&im.Format, &pre, &opts, &im.BackupID, &im.AppliedBytes, &im.Error, &im.Log, &im.CreatedBy, &im.StartedBy, &at, &started, &fin); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(pre), &im.Preflight); err != nil {
		return nil, fmt.Errorf("import preflight: %w", err)
	}
	if err := json.Unmarshal([]byte(opts), &im.Options); err != nil {
		return nil, fmt.Errorf("import options: %w", err)
	}
	im.Status, im.CreatedAt, im.StartedAt, im.FinishedAt = store.ImportStatus(st), fromTS(at), fromTS(started), fromTS(fin)
	return &im, nil
}

func importJSON(im *store.DatabaseImport) (string, string, error) {
	pre, err := json.Marshal(im.Preflight)
	if err != nil {
		return "", "", err
	}
	opts, err := json.Marshal(im.Options)
	return string(pre), string(opts), err
}

func (s *orgStore) CreateDatabaseImport(ctx context.Context, im *store.DatabaseImport) error {
	if im.ID == "" {
		im.ID = ids.New("imp")
	}
	if im.CreatedAt.IsZero() {
		im.CreatedAt = now()
	}
	if im.Status == "" || (im.Source != "upload" && im.Source != "url") {
		return fmt.Errorf("database import: status and source required: %w", core.ErrInvalid)
	}
	im.OrgID = s.org
	pre, opts, err := importJSON(im)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(x *orgStore) error {
		svc, err := x.Service(ctx, im.ServiceID)
		if err != nil {
			return err
		}
		env, err := x.Environment(ctx, im.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID {
			return fmt.Errorf("database import: environment %s: %w", im.EnvironmentID, core.ErrNotFound)
		}
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO database_imports(`+importCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			im.ID, x.org, im.ServiceID, im.EnvironmentID, im.Status, im.Source, im.Filename, im.SourceURL, im.SizeBytes, im.Format, pre, opts,
			im.BackupID, im.AppliedBytes, im.Error, im.Log, im.CreatedBy, im.StartedBy, ts(im.CreatedAt), ts(im.StartedAt), ts(im.FinishedAt))
		return mapErr(err, "database import")
	})
}

func (s *orgStore) UpdateDatabaseImport(ctx context.Context, im *store.DatabaseImport) error {
	pre, opts, err := importJSON(im)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE database_imports SET status = ?, size_bytes = ?, format = ?, preflight = ?, options = ?,
		backup_id = ?, applied_bytes = ?, error = ?, log = ?, started_by = ?, started_at = ?, finished_at = ? WHERE org_id = ? AND id = ?`,
		im.Status, im.SizeBytes, im.Format, pre, opts, im.BackupID, im.AppliedBytes, im.Error, im.Log, im.StartedBy, ts(im.StartedAt),
		ts(im.FinishedAt), s.org, im.ID)
	return affected(res, err, "database import")
}

func (s *orgStore) DatabaseImport(ctx context.Context, id string) (*store.DatabaseImport, error) {
	im, err := scanImport(s.d.q.QueryRowContext(ctx, `SELECT `+importCols+` FROM database_imports WHERE org_id = ? AND id = ?`, s.org, id))
	return im, mapErr(err, "database import")
}

func (s *orgStore) DatabaseImports(ctx context.Context, serviceID string, limit int) ([]store.DatabaseImport, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+importCols+` FROM database_imports WHERE org_id = ? AND service_id = ?
		ORDER BY created_at DESC, id DESC LIMIT ?`, s.org, serviceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DatabaseImport
	for rows.Next() {
		im, err := scanImport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *im)
	}
	return out, rows.Err()
}
