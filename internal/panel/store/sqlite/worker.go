package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func scanWorker(s scanner) (*store.WorkerDocument, error) {
	var raw []byte
	var lock string
	if err := s.Scan(&raw, &lock); err != nil {
		return nil, mapErr(err, "worker revision")
	}
	var d store.WorkerDocument
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	d.Lockfile = lock
	return &d, nil
}
func (s *orgStore) WorkerDocument(ctx context.Context, projectID string) (*store.WorkerDocument, error) {
	return scanWorker(s.d.q.QueryRowContext(ctx, `SELECT v.document, v.lockfile FROM worker_projects p JOIN worker_versions v ON v.project_id=p.project_id AND v.org_id=p.org_id AND v.revision=p.current_revision WHERE p.org_id=? AND p.project_id=?`, s.org, projectID))
}
func (s *orgStore) WorkerRevision(ctx context.Context, projectID, revision string) (*store.WorkerDocument, error) {
	return scanWorker(s.d.q.QueryRowContext(ctx, `SELECT document, lockfile FROM worker_versions WHERE org_id=? AND project_id=? AND revision=?`, s.org, projectID, revision))
}
func (s *orgStore) PutWorkerDocument(ctx context.Context, d *store.WorkerDocument, expected string) error {
	return s.tx(ctx, func(t *orgStore) error {
		p, err := t.Project(ctx, d.ProjectID)
		if err != nil {
			return err
		}
		if p.Deleting {
			return core.ErrNotFound
		}
		svc, err := t.Service(ctx, d.ServiceID)
		if err != nil {
			return err
		}
		if svc.ProjectID != p.ID || svc.Deleting {
			return core.ErrNotFound
		}
		cur, err := t.WorkerDocument(ctx, p.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if (cur == nil && expected != "") || (cur != nil && (cur.Revision != expected || cur.ServiceID != d.ServiceID)) {
			return core.ErrConflict
		}
		if d.Revision == "" {
			return core.ErrInvalid
		}
		d.OrgID = t.org
		if d.CreatedAt.IsZero() {
			d.CreatedAt = now()
		}
		if cur == nil {
			if _, err = t.d.q.ExecContext(ctx, `INSERT INTO worker_projects(project_id,org_id,service_id,current_revision) VALUES(?,?,?,?)`, p.ID, t.org, svc.ID, d.Revision); err != nil {
				return mapErr(err, "worker")
			}
		}
		raw, err := json.Marshal(d)
		if err != nil {
			return err
		}
		lock := ""
		if store.KeepsLockfile(cur, d) {
			lock = cur.Lockfile
		}
		if _, err = t.d.q.ExecContext(ctx, `INSERT INTO worker_versions(project_id,org_id,revision,document,created_at,lockfile) VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,revision) DO NOTHING`, p.ID, t.org, d.Revision, raw, ts(d.CreatedAt), lock); err != nil {
			return mapErr(err, "worker version")
		}
		_, err = t.d.q.ExecContext(ctx, `UPDATE worker_projects SET current_revision=? WHERE org_id=? AND project_id=?`, d.Revision, t.org, p.ID)
		if err != nil {
			return mapErr(err, "worker")
		}
		return t.pruneWorkerVersions(ctx, p.ID)
	})
}
func (s *orgStore) WorkerVersions(ctx context.Context, projectID string, limit int) ([]store.WorkerDocument, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > store.WorkerHistoryLimit {
		limit = store.WorkerHistoryLimit
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT document,lockfile FROM worker_versions WHERE org_id=? AND project_id=? ORDER BY created_at DESC, rowid DESC LIMIT ?`, s.org, projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.WorkerDocument{}
	for rows.Next() {
		d, e := scanWorker(rows)
		if e != nil {
			return nil, e
		}
		d.Files = nil
		d.Lockfile = ""
		out = append(out, *d)
	}
	return out, rows.Err()
}
func (s *orgStore) SetWorkerLockfile(ctx context.Context, projectID, revision, lock string) error {
	if len(lock) == 0 || len(lock) > 1<<20 {
		return core.ErrInvalid
	}
	return s.tx(ctx, func(t *orgStore) error {
		d, err := t.WorkerRevision(ctx, projectID, revision)
		if err != nil {
			return err
		}
		if d.Lockfile != "" && d.Lockfile != lock {
			return fmt.Errorf("worker dependency lock already pinned: %w", core.ErrConflict)
		}
		_, err = t.d.q.ExecContext(ctx, `UPDATE worker_versions SET lockfile=? WHERE org_id=? AND project_id=? AND revision=?`, lock, t.org, projectID, revision)
		return err
	})
}

// Old source and lock blobs are removed together. Live and queued work must remain reproducible.
func (s *orgStore) pruneWorkerVersions(ctx context.Context, projectID string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM worker_versions
 WHERE org_id=? AND project_id=?
 AND revision NOT IN (SELECT revision FROM worker_versions WHERE org_id=? AND project_id=? ORDER BY created_at DESC,rowid DESC LIMIT 5)
 AND revision NOT IN (SELECT current_revision FROM worker_projects WHERE org_id=? AND project_id=?)
 AND NOT EXISTS (SELECT 1 FROM deployments d JOIN worker_projects p ON p.org_id=d.org_id AND p.service_id=d.service_id
 WHERE p.org_id=worker_versions.org_id AND p.project_id=worker_versions.project_id AND d.commit_sha=worker_versions.revision
 AND d.status NOT IN ('failed','rolled_back','superseded','cancelled'))`, s.org, projectID, s.org, projectID, s.org, projectID)
	return err
}
