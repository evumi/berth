package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Backup encryption keys, per-service backup settings, restore history, and volume generations
// (migration 0102).

// ---- org_backup_keys ----

const backupKeyCols = `org_id, key_version, salt, kdf_mem_mib, kdf_time, kdf_threads, cipher, nonce, active, created_by, created_at`

func scanOrgBackupKey(sc scanner) (*store.OrgBackupKey, error) {
	var k store.OrgBackupKey
	var active int
	var at int64
	if err := sc.Scan(&k.OrgID, &k.KeyVersion, &k.Salt, &k.KDFMemMiB, &k.KDFTime, &k.KDFThreads,
		&k.Cipher, &k.Nonce, &active, &k.CreatedBy, &at); err != nil {
		return nil, err
	}
	k.Active = active != 0
	k.CreatedAt = fromTS(at)
	return &k, nil
}

func (s *orgStore) OrgBackupKeys(ctx context.Context) ([]store.OrgBackupKey, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+backupKeyCols+` FROM org_backup_keys WHERE org_id = ? AND active = 1 ORDER BY key_version ASC`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OrgBackupKey
	for rows.Next() {
		k, err := scanOrgBackupKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

func (s *orgStore) OrgBackupKey(ctx context.Context, version int) (*store.OrgBackupKey, error) {
	if version <= 0 {
		return nil, fmt.Errorf("org backup key: %w", core.ErrNotFound)
	}
	k, err := scanOrgBackupKey(s.d.q.QueryRowContext(ctx, `SELECT `+backupKeyCols+` FROM org_backup_keys WHERE org_id = ? AND key_version = ? AND active = 1`, s.org, version))
	return k, mapErr(err, "org backup key")
}

func (s *orgStore) LatestOrgBackupKey(ctx context.Context) (*store.OrgBackupKey, error) {
	k, err := scanOrgBackupKey(s.d.q.QueryRowContext(ctx, `SELECT `+backupKeyCols+` FROM org_backup_keys WHERE org_id = ? AND active = 1 ORDER BY key_version DESC LIMIT 1`, s.org))
	return k, mapErr(err, "org backup key")
}

func (s *orgStore) AddOrgBackupKey(ctx context.Context, k *store.OrgBackupKey) error {
	if len(k.Salt) == 0 || len(k.Cipher) == 0 || len(k.Nonce) == 0 || k.KDFMemMiB <= 0 || k.KDFTime <= 0 || k.KDFThreads <= 0 {
		return fmt.Errorf("org backup key: salt, kdf params, cipher and nonce required: %w", core.ErrInvalid)
	}
	k.OrgID = s.org
	k.Active = true
	if k.CreatedAt.IsZero() {
		k.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Get(ctx); err != nil {
			return err
		}
		if k.KeyVersion <= 0 {
			var cur int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COALESCE(MAX(key_version), 0) FROM org_backup_keys WHERE org_id = ?`, x.org).Scan(&cur); err != nil {
				return err
			}
			k.KeyVersion = cur + 1
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO org_backup_keys(`+backupKeyCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			x.org, k.KeyVersion, k.Salt, k.KDFMemMiB, k.KDFTime, k.KDFThreads, k.Cipher, k.Nonce, 1, k.CreatedBy, ts(k.CreatedAt))
		return mapErr(err, "org backup key")
	})
}

// ---- service_backup_settings ----

func (s *orgStore) ServiceBackupSettingsOf(ctx context.Context, serviceID string) (*store.ServiceBackupSettings, error) {
	var out store.ServiceBackupSettings
	var rawGlobs string
	var up int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, service_id, consistency_mode, exclude_globs, updated_by, updated_at
		FROM service_backup_settings WHERE org_id = ? AND service_id = ?`, s.org, serviceID).
		Scan(&out.OrgID, &out.ServiceID, &out.ConsistencyMode, &rawGlobs, &out.UpdatedBy, &up)
	if err != nil {
		return nil, mapErr(err, "service backup settings")
	}
	if rawGlobs != "" {
		if err := json.Unmarshal([]byte(rawGlobs), &out.ExcludeGlobs); err != nil {
			return nil, fmt.Errorf("service backup settings %s: decode globs: %w", serviceID, err)
		}
	}
	if out.ExcludeGlobs == nil {
		out.ExcludeGlobs = []string{}
	}
	out.UpdatedAt = fromTS(up)
	return &out, nil
}

func (s *orgStore) PutServiceBackupSettings(ctx context.Context, cfg *store.ServiceBackupSettings) error {
	if cfg.ConsistencyMode == "" {
		cfg.ConsistencyMode = store.BackupConsistencyOnline
	}
	if cfg.ConsistencyMode != store.BackupConsistencyOnline && cfg.ConsistencyMode != store.BackupConsistencyQuiesce {
		return fmt.Errorf("service backup settings: consistency_mode must be online or quiesce: %w", core.ErrInvalid)
	}
	if cfg.ExcludeGlobs == nil {
		cfg.ExcludeGlobs = []string{}
	}
	if cfg.UpdatedAt.IsZero() {
		cfg.UpdatedAt = now()
	}
	cfg.OrgID = s.org
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Service(ctx, cfg.ServiceID); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO service_backup_settings(org_id, service_id, consistency_mode, exclude_globs, updated_by, updated_at)
			VALUES (?,?,?,?,?,?) ON CONFLICT(service_id) DO UPDATE SET consistency_mode = excluded.consistency_mode,
			exclude_globs = excluded.exclude_globs, updated_by = excluded.updated_by, updated_at = excluded.updated_at
			WHERE service_backup_settings.org_id = excluded.org_id`,
			x.org, cfg.ServiceID, cfg.ConsistencyMode, jsonCol(cfg.ExcludeGlobs), cfg.UpdatedBy, ts(cfg.UpdatedAt))
		return mapErr(err, "service backup settings")
	})
}

// ---- backup_restores ----

const backupRestoreCols = `id, org_id, backup_id, source_service_id, source_environment_id, target_service_id, target_environment_id,
	target_node_id, kind, status, previous_generation, new_generation, restored_bytes, error, created_by, created_at, updated_at, finished_at`

func scanBackupRestore(sc scanner) (*store.BackupRestore, error) {
	var r store.BackupRestore
	var cr, up, fin int64
	if err := sc.Scan(&r.ID, &r.OrgID, &r.BackupID, &r.SourceServiceID, &r.SourceEnvironmentID, &r.TargetServiceID,
		&r.TargetEnvironmentID, &r.TargetNodeID, &r.Kind, &r.Status, &r.PreviousGeneration, &r.NewGeneration,
		&r.RestoredBytes, &r.Error, &r.CreatedBy, &cr, &up, &fin); err != nil {
		return nil, err
	}
	r.CreatedAt, r.UpdatedAt, r.FinishedAt = fromTS(cr), fromTS(up), fromTS(fin)
	return &r, nil
}

func (s *orgStore) CreateBackupRestore(ctx context.Context, r *store.BackupRestore) error {
	if r.ID == "" {
		r.ID = ids.New("rst")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now()
	}
	r.UpdatedAt = r.CreatedAt
	if r.Status == "" {
		r.Status = store.BackupRestorePreparing
	}
	if r.Kind == "" {
		return fmt.Errorf("backup restore: kind required: %w", core.ErrInvalid)
	}
	r.OrgID = s.org
	return s.tx(ctx, func(x *orgStore) error {
		if r.SourceEnvironmentID != "" {
			if err := x.checkServiceEnv(ctx, r.SourceServiceID, r.SourceEnvironmentID, "backup restore"); err != nil {
				return err
			}
		} else {
			if _, err := x.Service(ctx, r.SourceServiceID); err != nil {
				return err
			}
		}
		if r.BackupID != "" {
			bak, err := x.Backup(ctx, r.BackupID)
			if err != nil {
				return err
			}
			if bak.ServiceID != r.SourceServiceID {
				return fmt.Errorf("backup restore: backup %s: %w", r.BackupID, core.ErrNotFound)
			}
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO backup_restores(`+backupRestoreCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, x.org, r.BackupID, r.SourceServiceID, r.SourceEnvironmentID, r.TargetServiceID, r.TargetEnvironmentID,
			r.TargetNodeID, r.Kind, r.Status, r.PreviousGeneration, r.NewGeneration, r.RestoredBytes, r.Error,
			r.CreatedBy, ts(r.CreatedAt), ts(r.UpdatedAt), ts(r.FinishedAt))
		return mapErr(err, "backup restore")
	})
}

func (s *orgStore) UpdateBackupRestore(ctx context.Context, r *store.BackupRestore) error {
	r.UpdatedAt = now()
	res, err := s.d.q.ExecContext(ctx, `UPDATE backup_restores SET target_service_id = ?, target_environment_id = ?, target_node_id = ?,
		status = ?, previous_generation = ?, new_generation = ?, restored_bytes = ?, error = ?, updated_at = ?, finished_at = ?
		WHERE org_id = ? AND id = ?`,
		r.TargetServiceID, r.TargetEnvironmentID, r.TargetNodeID, r.Status, r.PreviousGeneration, r.NewGeneration,
		r.RestoredBytes, r.Error, ts(r.UpdatedAt), ts(r.FinishedAt), s.org, r.ID)
	return affected(res, err, "backup restore")
}

func (s *orgStore) BackupRestore(ctx context.Context, id string) (*store.BackupRestore, error) {
	r, err := scanBackupRestore(s.d.q.QueryRowContext(ctx, `SELECT `+backupRestoreCols+` FROM backup_restores WHERE org_id = ? AND id = ?`, s.org, id))
	return r, mapErr(err, "backup restore")
}

func (s *orgStore) BackupRestores(ctx context.Context, serviceID, backupID string, limit int) ([]store.BackupRestore, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	var (
		rows *sql.Rows
		err  error
	)
	if backupID != "" {
		rows, err = s.d.q.QueryContext(ctx, `SELECT `+backupRestoreCols+` FROM backup_restores WHERE org_id = ? AND source_service_id = ? AND backup_id = ?
			ORDER BY created_at DESC, id DESC LIMIT ?`, s.org, serviceID, backupID, limit)
	} else {
		rows, err = s.d.q.QueryContext(ctx, `SELECT `+backupRestoreCols+` FROM backup_restores WHERE org_id = ? AND source_service_id = ?
			ORDER BY created_at DESC, id DESC LIMIT ?`, s.org, serviceID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.BackupRestore
	for rows.Next() {
		r, err := scanBackupRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *systemStore) BackupRestoresRunning(ctx context.Context) ([]store.BackupRestore, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+backupRestoreCols+` FROM backup_restores WHERE status NOT IN (?, ?) ORDER BY created_at`,
		store.BackupRestoreSucceeded, store.BackupRestoreFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.BackupRestore
	for rows.Next() {
		r, err := scanBackupRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ---- service_volume_generations ----

func (s *orgStore) VolumeGeneration(ctx context.Context, serviceID, environmentID string) (int, error) {
	var gen int
	err := s.d.q.QueryRowContext(ctx, `SELECT generation FROM service_volume_generations WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
		s.org, serviceID, environmentID).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return gen, err
}

func (s *orgStore) SetVolumeGeneration(ctx context.Context, serviceID, environmentID string, gen int) error {
	if gen < 0 {
		return fmt.Errorf("volume generation: %w", core.ErrInvalid)
	}
	res, err := s.d.q.ExecContext(ctx, `INSERT INTO service_volume_generations (org_id, service_id, environment_id, generation, max_generation, updated_at)
		SELECT ?, s.id, e.id, ?, ?, ? FROM services s JOIN environments e ON e.org_id = s.org_id
		WHERE s.org_id = ? AND s.id = ? AND e.id = ? AND e.project_id = s.project_id
		ON CONFLICT (service_id, environment_id) DO UPDATE SET
			generation = excluded.generation,
			max_generation = CASE WHEN service_volume_generations.max_generation > excluded.generation THEN service_volume_generations.max_generation ELSE excluded.generation END,
			updated_at = excluded.updated_at
		WHERE service_volume_generations.org_id = excluded.org_id`,
		s.org, gen, gen, ts(now()), s.org, serviceID, environmentID)
	if err != nil {
		return mapErr(err, "volume generation")
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("service %s in environment %s: %w", serviceID, environmentID, core.ErrNotFound)
	}
	return nil
}

func (s *orgStore) AllocateVolumeGeneration(ctx context.Context, serviceID, environmentID string) (int, int, error) {
	var cur, next int
	err := s.d.q.QueryRowContext(ctx, `INSERT INTO service_volume_generations (org_id, service_id, environment_id, generation, max_generation, updated_at)
		SELECT ?, s.id, e.id, 0, 1, ? FROM services s JOIN environments e ON e.org_id = s.org_id
		WHERE s.org_id = ? AND s.id = ? AND e.id = ? AND e.project_id = s.project_id
		ON CONFLICT (service_id, environment_id) DO UPDATE SET
			max_generation = (CASE WHEN service_volume_generations.max_generation > service_volume_generations.generation THEN service_volume_generations.max_generation ELSE service_volume_generations.generation END) + 1,
			updated_at = excluded.updated_at
		WHERE service_volume_generations.org_id = excluded.org_id
		RETURNING generation, max_generation`,
		s.org, ts(now()), s.org, serviceID, environmentID).Scan(&cur, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fmt.Errorf("service %s in environment %s: %w", serviceID, environmentID, core.ErrNotFound)
	}
	if err != nil {
		return 0, 0, mapErr(err, "volume generation")
	}
	return cur, next, nil
}
