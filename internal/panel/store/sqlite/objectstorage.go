package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const objectStorageCols = `org_id, project_id, data, updated_at`

func scanObjectStorage(s scanner) (*store.ProjectObjectStorage, error) {
	var v store.ProjectObjectStorage
	var at int64
	if err := s.Scan(&v.OrgID, &v.ProjectID, &v.Data, &at); err != nil {
		return nil, err
	}
	v.UpdatedAt = fromTS(at)
	return &v, nil
}

func (s *orgStore) ObjectStorage(ctx context.Context, projectID string) (*store.ProjectObjectStorage, error) {
	v, err := scanObjectStorage(s.d.q.QueryRowContext(ctx, `SELECT `+objectStorageCols+` FROM project_object_storage WHERE org_id=? AND project_id=?`, s.org, projectID))
	return v, mapErr(err, "object storage")
}

func (s *orgStore) PutObjectStorage(ctx context.Context, v *store.ProjectObjectStorage) error {
	if !json.Valid(v.Data) || len(v.Data) > 4<<20 {
		return fmt.Errorf("object storage document: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		p, err := t.Project(ctx, v.ProjectID)
		if err != nil {
			return err
		}
		if p.Deleting {
			return core.ErrNotFound
		}
		at := v.UpdatedAt
		if at.IsZero() {
			at = now()
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO project_object_storage(`+objectStorageCols+`) VALUES(?,?,?,?) ON CONFLICT(project_id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at WHERE project_object_storage.org_id=excluded.org_id`, t.org, p.ID, v.Data, ts(at))
		if err != nil {
			return mapErr(err, "object storage")
		}
		v.OrgID, v.UpdatedAt = t.org, at
		return nil
	})
}

func (s *orgStore) DeleteObjectStorage(ctx context.Context, projectID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM project_object_storage WHERE org_id=? AND project_id=?`, s.org, projectID)
	return affected(res, err, "object storage")
}

func (s *systemStore) ObjectStorages(ctx context.Context) ([]store.ProjectObjectStorage, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+objectStorageCols+` FROM project_object_storage ORDER BY org_id, project_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.ProjectObjectStorage{}
	for rows.Next() {
		v, err := scanObjectStorage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}
