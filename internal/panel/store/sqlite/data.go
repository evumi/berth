package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// P2 tables (migration 0003): backups, database links, notification channels.

// ---- backup target ----

func (s *orgStore) BackupTarget(ctx context.Context) (*store.BackupTarget, error) {
	var t store.BackupTarget
	var up int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, endpoint, region, bucket, prefix, access_key, secret_cipher, secret_nonce, secret_last4,
		retention_days, updated_by, updated_at FROM backup_targets WHERE org_id = ?`, s.org).
		Scan(&t.OrgID, &t.Endpoint, &t.Region, &t.Bucket, &t.Prefix, &t.AccessKey, &t.SecretCipher, &t.SecretNonce, &t.SecretLast4,
			&t.RetentionDays, &t.UpdatedBy, &up)
	if err != nil {
		return nil, mapErr(err, "backup target")
	}
	t.UpdatedAt = fromTS(up)
	return &t, nil
}

func (s *orgStore) PutBackupTarget(ctx context.Context, t *store.BackupTarget) error {
	if t.Endpoint == "" || t.Bucket == "" || len(t.SecretCipher) == 0 || len(t.SecretNonce) == 0 {
		return fmt.Errorf("backup target: endpoint, bucket and secret required: %w", core.ErrInvalid)
	}
	t.OrgID = s.org
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Get(ctx); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO backup_targets(org_id, endpoint, region, bucket, prefix, access_key, secret_cipher,
			secret_nonce, secret_last4, retention_days, updated_by, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id) DO UPDATE SET endpoint=excluded.endpoint, region=excluded.region, bucket=excluded.bucket,
			prefix=excluded.prefix, access_key=excluded.access_key, secret_cipher=excluded.secret_cipher, secret_nonce=excluded.secret_nonce,
			secret_last4=excluded.secret_last4, retention_days=excluded.retention_days, updated_by=excluded.updated_by, updated_at=excluded.updated_at`,
			x.org, t.Endpoint, t.Region, t.Bucket, t.Prefix, t.AccessKey, t.SecretCipher, t.SecretNonce, t.SecretLast4, t.RetentionDays,
			t.UpdatedBy, ts(t.UpdatedAt))
		return mapErr(err, "backup target")
	})
}

func (s *orgStore) DeleteBackupTarget(ctx context.Context) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM backup_targets WHERE org_id = ?`, s.org)
	return affected(res, err, "backup target")
}

// ---- backups ----

const backupCols = `id, org_id, service_id, environment_id, backup_type, status, trigger, object_key, size_bytes, encryption, key_version, sha256, manifest_json, error, created_by, created_at, finished_at`

func scanBackup(sc scanner) (*store.Backup, error) {
	var b store.Backup
	var st string
	var at, fin int64
	if err := sc.Scan(&b.ID, &b.OrgID, &b.ServiceID, &b.EnvironmentID, &b.BackupType, &st, &b.Trigger, &b.ObjectKey, &b.SizeBytes,
		&b.Encryption, &b.KeyVersion, &b.SHA256, &b.ManifestJSON, &b.Error, &b.CreatedBy, &at, &fin); err != nil {
		return nil, err
	}
	if b.BackupType == "" {
		b.BackupType = store.BackupTypeLogical
	}
	b.Status, b.At, b.FinishedAt = store.BackupStatus(st), fromTS(at), fromTS(fin)
	return &b, nil
}

func (s *orgStore) CreateBackup(ctx context.Context, b *store.Backup) error {
	if b.ID == "" {
		b.ID = ids.New("bak")
	}
	if b.At.IsZero() {
		b.At = now()
	}
	if b.Status == "" {
		b.Status = store.BackupRunning
	}
	if b.BackupType == "" {
		b.BackupType = store.BackupTypeLogical
	}
	b.OrgID = s.org
	return s.tx(ctx, func(x *orgStore) error {
		svc, err := x.Service(ctx, b.ServiceID)
		if err != nil {
			return err
		}
		if b.EnvironmentID != "" {
			env, err := x.Environment(ctx, b.EnvironmentID)
			if err != nil {
				return err
			}
			if env.ProjectID != svc.ProjectID {
				return fmt.Errorf("backup: environment %s: %w", b.EnvironmentID, core.ErrNotFound)
			}
		}
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO backups(`+backupCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			b.ID, x.org, b.ServiceID, b.EnvironmentID, b.BackupType, b.Status, b.Trigger, b.ObjectKey, b.SizeBytes,
			b.Encryption, b.KeyVersion, b.SHA256, b.ManifestJSON, b.Error, b.CreatedBy, ts(b.At), ts(b.FinishedAt))
		return mapErr(err, "backup")
	})
}

func (s *orgStore) UpdateBackup(ctx context.Context, b *store.Backup) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE backups SET status = ?, object_key = ?, size_bytes = ?, encryption = ?, key_version = ?, sha256 = ?, manifest_json = ?, error = ?, finished_at = ?
		WHERE org_id = ? AND id = ?`, b.Status, b.ObjectKey, b.SizeBytes, b.Encryption, b.KeyVersion, b.SHA256, b.ManifestJSON, b.Error, ts(b.FinishedAt), s.org, b.ID)
	return affected(res, err, "backup")
}

func (s *orgStore) Backup(ctx context.Context, id string) (*store.Backup, error) {
	b, err := scanBackup(s.d.q.QueryRowContext(ctx, `SELECT `+backupCols+` FROM backups WHERE org_id = ? AND id = ?`, s.org, id))
	return b, mapErr(err, "backup")
}

func (s *orgStore) Backups(ctx context.Context, serviceID string, limit int) ([]store.Backup, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+backupCols+` FROM backups WHERE org_id = ? AND service_id = ?
		ORDER BY created_at DESC, id DESC LIMIT ?`, s.org, serviceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Backup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// ---- schedules ----

func (s *orgStore) SetBackupSchedule(ctx context.Context, serviceID string, hour int) error {
	return s.PutBackupSchedule(ctx, serviceID, hour, "")
}

func (s *orgStore) PutBackupSchedule(ctx context.Context, serviceID string, hour int, spec string) error {
	if hour < -1 || hour > 23 || len(spec) > 4096 {
		return fmt.Errorf("backup schedule: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Service(ctx, serviceID); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO backup_schedules(service_id, org_id, hour, spec) VALUES (?,?,?,?)
			ON CONFLICT(service_id) DO UPDATE SET hour = excluded.hour, spec = excluded.spec`, serviceID, x.org, hour, spec)
		return mapErr(err, "backup schedule")
	})
}

func (s *orgStore) BackupScheduleOf(ctx context.Context, serviceID string) (*store.BackupSchedule, error) {
	var b store.BackupSchedule
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, service_id, hour, spec FROM backup_schedules WHERE org_id = ? AND service_id = ?`, s.org, serviceID).
		Scan(&b.OrgID, &b.ServiceID, &b.Hour, &b.Spec)
	if err != nil {
		return nil, mapErr(err, "backup schedule")
	}
	return &b, nil
}

func (s *systemStore) BackupSchedules(ctx context.Context) ([]store.BackupSchedule, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, service_id, hour, spec FROM backup_schedules WHERE hour >= 0 ORDER BY org_id, service_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.BackupSchedule
	for rows.Next() {
		var b store.BackupSchedule
		if err := rows.Scan(&b.OrgID, &b.ServiceID, &b.Hour, &b.Spec); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *systemStore) BackupsRunning(ctx context.Context) ([]store.Backup, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+backupCols+` FROM backups WHERE status = ? ORDER BY created_at, id`, store.BackupRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Backup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// ---- links ----

func (s *orgStore) AddServiceLink(ctx context.Context, l *store.ServiceLink) (bool, error) {
	if l.DatabaseID == "" || l.ServiceID == "" || l.DatabaseID == l.ServiceID {
		return false, fmt.Errorf("service link: %w", core.ErrInvalid)
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = now()
	}
	l.OrgID = s.org
	added := false
	err := s.tx(ctx, func(x *orgStore) error {
		db, err := x.Service(ctx, l.DatabaseID)
		if err != nil {
			return err
		}
		svc, err := x.Service(ctx, l.ServiceID)
		if err != nil {
			return err
		}
		if db.ProjectID != svc.ProjectID {
			// Another project of the org: only a database its project shared.
			if _, err := x.SharedDatabase(ctx, db.ID); err != nil {
				return fmt.Errorf("service link: service %s: %w", l.ServiceID, core.ErrNotFound)
			}
		}
		res, err := x.d.q.ExecContext(ctx, `INSERT INTO service_links(org_id, database_id, service_id, created_at, env_prefix, isolated_db, redis_db) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(database_id, service_id) DO NOTHING`, x.org, l.DatabaseID, l.ServiceID, ts(l.CreatedAt), l.EnvPrefix, l.IsolatedDB, l.RedisDB)
		if err != nil {
			return mapErr(err, "service link")
		}
		n, err := res.RowsAffected()
		added = n > 0
		if err != nil || !added || l.RedisDB <= 0 {
			return err
		}
		if db.ProjectID == svc.ProjectID {
			// An index another project once had is this project's from now on.
			_, err = x.d.q.ExecContext(ctx, `UPDATE foreign_redis_indexes SET project_id = ? WHERE org_id = ? AND database_id = ? AND redis_db = ?`,
				svc.ProjectID, x.org, db.ID, l.RedisDB)
			return mapErr(err, "redis index")
		}
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO foreign_redis_indexes(org_id, database_id, redis_db, project_id) VALUES (?,?,?,?)
			ON CONFLICT(database_id, redis_db) DO UPDATE SET project_id = excluded.project_id`, x.org, db.ID, l.RedisDB, svc.ProjectID)
		return mapErr(err, "redis index")
	})
	return added, err
}

func (s *orgStore) CopyForeignRedisIndexes(ctx context.Context, fromID, toID string) error {
	return s.tx(ctx, func(x *orgStore) error {
		for _, id := range []string{fromID, toID} {
			if _, err := x.Service(ctx, id); err != nil {
				return err
			}
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO foreign_redis_indexes(org_id, database_id, redis_db, project_id)
			SELECT org_id, ?, redis_db, project_id FROM foreign_redis_indexes WHERE org_id = ? AND database_id = ?
			ON CONFLICT(database_id, redis_db) DO NOTHING`, toID, x.org, fromID)
		return mapErr(err, "redis index")
	})
}

func (s *orgStore) ForeignRedisIndexes(ctx context.Context, databaseID string) (map[int]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT redis_db, project_id FROM foreign_redis_indexes WHERE org_id = ? AND database_id = ?`, s.org, databaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var index int
		var project string
		if err := rows.Scan(&index, &project); err != nil {
			return nil, err
		}
		out[index] = project
	}
	return out, rows.Err()
}

func (s *orgStore) ServiceLinks(ctx context.Context, databaseID string) ([]store.ServiceLink, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, database_id, service_id, created_at, env_prefix, isolated_db, redis_db FROM service_links
		WHERE org_id = ? AND database_id = ? ORDER BY created_at, service_id`, s.org, databaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ServiceLink
	for rows.Next() {
		var l store.ServiceLink
		var c int64
		if err := rows.Scan(&l.OrgID, &l.DatabaseID, &l.ServiceID, &c, &l.EnvPrefix, &l.IsolatedDB, &l.RedisDB); err != nil {
			return nil, err
		}
		l.CreatedAt = fromTS(c)
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteServiceLink(ctx context.Context, databaseID, serviceID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM service_links WHERE org_id = ? AND database_id = ? AND service_id = ?`, s.org, databaseID, serviceID)
	return affected(res, err, "service link")
}

func (s *orgStore) AddServiceDependency(ctx context.Context, d *store.ServiceDependency) (bool, error) {
	if d.SourceServiceID == "" || d.TargetServiceID == "" || d.SourceServiceID == d.TargetServiceID {
		return false, core.ErrInvalid
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now()
	}
	d.OrgID = s.org
	added := false
	err := s.tx(ctx, func(x *orgStore) error {
		src, err := x.Service(ctx, d.SourceServiceID)
		if err != nil {
			return err
		}
		dst, err := x.Service(ctx, d.TargetServiceID)
		if err != nil {
			return err
		}
		if src.ProjectID != dst.ProjectID || (d.ProjectID != "" && d.ProjectID != src.ProjectID) {
			return fmt.Errorf("service dependency: %w", core.ErrNotFound)
		}
		d.ProjectID = src.ProjectID
		var existingEnvKey, existingCreatedBy string
		var existingAt int64
		err = x.d.q.QueryRowContext(ctx, `SELECT env_key, created_by, created_at FROM service_dependencies
			WHERE org_id = ? AND source_service_id = ? AND target_service_id = ?`,
			x.org, d.SourceServiceID, d.TargetServiceID).Scan(&existingEnvKey, &existingCreatedBy, &existingAt)
		if err == nil {
			d.CreatedBy = existingCreatedBy
			d.CreatedAt = fromTS(existingAt)
			if d.EnvKey != "" && d.EnvKey != existingEnvKey {
				if _, err := x.d.q.ExecContext(ctx, `UPDATE service_dependencies SET env_key = ?
					WHERE org_id = ? AND source_service_id = ? AND target_service_id = ?`,
					d.EnvKey, x.org, d.SourceServiceID, d.TargetServiceID); err != nil {
					return mapErr(err, "service dependency")
				}
			} else if d.EnvKey == "" {
				d.EnvKey = existingEnvKey
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := x.d.q.ExecContext(ctx, `INSERT INTO service_dependencies(org_id, project_id, source_service_id, target_service_id, env_key, created_by, created_at)
			VALUES (?,?,?,?,?,?,?)`,
			x.org, d.ProjectID, d.SourceServiceID, d.TargetServiceID, d.EnvKey, d.CreatedBy, ts(d.CreatedAt)); err != nil {
			return mapErr(err, "service dependency")
		}
		added = true
		return nil
	})
	return added, err
}

func (s *orgStore) ServiceDependencies(ctx context.Context, projectID string) ([]store.ServiceDependency, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, project_id, source_service_id, target_service_id, env_key, created_by, created_at
		FROM service_dependencies
		WHERE org_id = ? AND project_id = ?
		ORDER BY created_at, source_service_id, target_service_id`, s.org, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ServiceDependency
	for rows.Next() {
		var d store.ServiceDependency
		var c int64
		if err := rows.Scan(&d.OrgID, &d.ProjectID, &d.SourceServiceID, &d.TargetServiceID, &d.EnvKey, &d.CreatedBy, &c); err != nil {
			return nil, err
		}
		d.CreatedAt = fromTS(c)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteServiceDependency(ctx context.Context, projectID, sourceServiceID, targetServiceID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM service_dependencies
		WHERE org_id = ? AND project_id = ? AND source_service_id = ? AND target_service_id = ?`,
		s.org, projectID, sourceServiceID, targetServiceID)
	return affected(res, err, "service dependency")
}

// ---- preview databases ----

const previewDatabaseCols = `org_id, service_id, project_id, mode, gateway_port, updated_by, updated_at`

func scanPreviewDatabase(r scanner) (*store.PreviewDatabase, error) {
	var p store.PreviewDatabase
	var at int64
	if err := r.Scan(&p.OrgID, &p.ServiceID, &p.ProjectID, &p.Mode, &p.GatewayPort, &p.UpdatedBy, &at); err != nil {
		return nil, err
	}
	p.UpdatedAt = fromTS(at)
	return &p, nil
}

func (s *orgStore) PreviewDatabase(ctx context.Context, serviceID string) (*store.PreviewDatabase, error) {
	p, err := scanPreviewDatabase(s.d.q.QueryRowContext(ctx, `SELECT `+previewDatabaseCols+` FROM preview_databases
		WHERE org_id = ? AND service_id = ?`, s.org, serviceID))
	return p, mapErr(err, "preview database")
}

func (s *orgStore) PreviewDatabases(ctx context.Context, projectID string) ([]store.PreviewDatabase, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+previewDatabaseCols+` FROM preview_databases
		WHERE org_id = ? AND project_id = ? ORDER BY gateway_port`, s.org, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PreviewDatabase
	for rows.Next() {
		p, err := scanPreviewDatabase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *orgStore) SetPreviewDatabase(ctx context.Context, p *store.PreviewDatabase) error {
	if p.Mode != store.PreviewDatabaseShared && p.Mode != store.PreviewDatabaseEnvironment {
		return core.ErrInvalid
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		svc, err := t.Service(ctx, p.ServiceID)
		if err != nil {
			return err
		}
		if svc.Source.Type != core.SourceDatabase || svc.Platform != "" {
			return core.ErrInvalid
		}
		if cur, err := t.PreviewDatabase(ctx, p.ServiceID); err == nil {
			p.GatewayPort = cur.GatewayPort // a published URL names it: never moves
		} else if !errors.Is(err, core.ErrNotFound) {
			return err
		} else if p.GatewayPort == 0 {
			used, err := t.PreviewDatabases(ctx, svc.ProjectID)
			if err != nil {
				return err
			}
			taken := map[int]bool{}
			for _, a := range p.Avoid {
				taken[a] = true
			}
			for _, u := range used {
				taken[u.GatewayPort] = true
			}
			for port := store.PreviewGatewayPortFirst; port < store.PreviewGatewayPortFirst+store.PreviewGatewayPorts; port++ {
				if !taken[port] {
					p.GatewayPort = port
					break
				}
			}
			if p.GatewayPort == 0 {
				return fmt.Errorf("the project has no free preview database gateway port: %w", core.ErrConflict)
			}
		}
		p.OrgID, p.ProjectID = t.org, svc.ProjectID
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO preview_databases(`+previewDatabaseCols+`) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(service_id) DO UPDATE SET mode = excluded.mode, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			t.org, p.ServiceID, p.ProjectID, p.Mode, p.GatewayPort, p.UpdatedBy, ts(p.UpdatedAt))
		return mapErr(err, "preview database")
	})
}

// ---- org-shared databases ----

const sharedDatabaseCols = `org_id, service_id, project_id, gateway_port, shared_by, shared_at`

func scanSharedDatabase(r scanner) (*store.SharedDatabase, error) {
	var d store.SharedDatabase
	var at int64
	if err := r.Scan(&d.OrgID, &d.ServiceID, &d.ProjectID, &d.GatewayPort, &d.SharedBy, &at); err != nil {
		return nil, err
	}
	d.SharedAt = fromTS(at)
	return &d, nil
}

func (s *orgStore) SharedDatabase(ctx context.Context, serviceID string) (*store.SharedDatabase, error) {
	d, err := scanSharedDatabase(s.d.q.QueryRowContext(ctx, `SELECT `+sharedDatabaseCols+` FROM shared_databases
		WHERE org_id = ? AND service_id = ?`, s.org, serviceID))
	return d, mapErr(err, "shared database")
}

func (s *orgStore) SharedDatabases(ctx context.Context) ([]store.SharedDatabase, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+sharedDatabaseCols+` FROM shared_databases
		WHERE org_id = ? ORDER BY gateway_port`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.SharedDatabase
	for rows.Next() {
		d, err := scanSharedDatabase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *orgStore) ShareDatabase(ctx context.Context, d *store.SharedDatabase) error {
	if d.SharedAt.IsZero() {
		d.SharedAt = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		svc, err := t.Service(ctx, d.ServiceID)
		if err != nil {
			return err
		}
		if svc.Source.Type != core.SourceDatabase || svc.Platform != "" {
			return core.ErrInvalid
		}
		if cur, err := t.SharedDatabase(ctx, d.ServiceID); err == nil {
			*d = *cur // consumers' variables name the port: never moves
			return nil
		} else if !errors.Is(err, core.ErrNotFound) {
			return err
		}
		used, err := t.SharedDatabases(ctx)
		if err != nil {
			return err
		}
		taken := map[int]bool{}
		for _, a := range d.Avoid {
			taken[a] = true
		}
		for _, u := range used {
			taken[u.GatewayPort] = true
		}
		d.GatewayPort = 0
		for port := store.PreviewGatewayPortFirst; port < store.PreviewGatewayPortFirst+store.PreviewGatewayPorts; port++ {
			if !taken[port] {
				d.GatewayPort = port
				break
			}
		}
		if d.GatewayPort == 0 {
			return fmt.Errorf("the organization has no free shared database gateway port: %w", core.ErrConflict)
		}
		d.OrgID, d.ProjectID = t.org, svc.ProjectID
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO shared_databases(`+sharedDatabaseCols+`) VALUES (?,?,?,?,?,?)`,
			t.org, d.ServiceID, d.ProjectID, d.GatewayPort, d.SharedBy, ts(d.SharedAt))
		return mapErr(err, "shared database")
	})
}

func (s *orgStore) UnshareDatabase(ctx context.Context, serviceID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		d, err := t.SharedDatabase(ctx, serviceID)
		if err != nil {
			return err
		}
		var n int
		if err := t.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM service_links l JOIN services c ON c.id = l.service_id
			WHERE l.org_id = ? AND l.database_id = ? AND c.project_id <> ?`, t.org, serviceID, d.ProjectID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("services of other projects are still linked: %w", core.ErrConflict)
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM shared_databases WHERE org_id = ? AND service_id = ?`, t.org, serviceID)
		return affected(res, err, "shared database")
	})
}

func (s *orgStore) ProjectSharedLinks(ctx context.Context, projectID string) ([]store.ServiceLink, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT l.org_id, l.database_id, l.service_id, l.created_at, l.env_prefix, l.isolated_db, l.redis_db
		FROM service_links l JOIN services c ON c.id = l.service_id JOIN shared_databases d ON d.service_id = l.database_id
		WHERE l.org_id = ? AND c.org_id = ? AND d.org_id = ? AND c.project_id = ? AND d.project_id <> ?
		ORDER BY l.created_at, l.database_id, l.service_id`, s.org, s.org, s.org, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ServiceLink
	for rows.Next() {
		var l store.ServiceLink
		var c int64
		if err := rows.Scan(&l.OrgID, &l.DatabaseID, &l.ServiceID, &c, &l.EnvPrefix, &l.IsolatedDB, &l.RedisDB); err != nil {
			return nil, err
		}
		l.CreatedAt = fromTS(c)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ---- notifications ----

func (s *orgStore) NotificationChannels(ctx context.Context) ([]store.NotificationChannel, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, kind, target, secret_cipher, secret_nonce, secret_last4, events, project_ids, format, created_at, updated_at
		FROM notification_channels WHERE org_id = ? ORDER BY created_at, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.NotificationChannel
	for rows.Next() {
		var c store.NotificationChannel
		var events, projectIDs string
		var cr, up int64
		if err := rows.Scan(&c.ID, &c.OrgID, &c.Kind, &c.Target, &c.SecretCipher, &c.SecretNonce, &c.SecretLast4, &events, &projectIDs, &c.Format, &cr, &up); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(events), &c.Events); err != nil {
			return nil, fmt.Errorf("notification channel %s: decode: %w", c.ID, err)
		}
		if projectIDs != "" {
			if err := json.Unmarshal([]byte(projectIDs), &c.ProjectIDs); err != nil {
				return nil, fmt.Errorf("notification channel %s: decode project_ids: %w", c.ID, err)
			}
		}
		if c.ProjectIDs == nil {
			c.ProjectIDs = []string{}
		}
		c.CreatedAt, c.UpdatedAt = fromTS(cr), fromTS(up)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ReplaceNotificationChannels deletes the org's channels and inserts chans. Ids are kept when
// set (so a caller can carry encrypted secrets over), but an id owned by another org conflicts
// on the primary key and fails the whole replacement.
func (s *orgStore) ReplaceNotificationChannels(ctx context.Context, chans []store.NotificationChannel) error {
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Get(ctx); err != nil {
			return err
		}
		if _, err := x.d.q.ExecContext(ctx, `DELETE FROM notification_channels WHERE org_id = ?`, x.org); err != nil {
			return err
		}
		for i := range chans {
			c := &chans[i]
			if c.ID == "" {
				c.ID = ids.New("ntf")
			}
			n := now()
			if c.CreatedAt.IsZero() {
				c.CreatedAt = n
			}
			if c.UpdatedAt.IsZero() {
				c.UpdatedAt = n
			}
			c.OrgID = x.org
			if c.Events == nil {
				c.Events = []string{}
			}
			if c.ProjectIDs == nil {
				c.ProjectIDs = []string{}
			}
			if c.Format == "" {
				c.Format = "text"
			}
			_, err := x.d.q.ExecContext(ctx, `INSERT INTO notification_channels(id, org_id, kind, target, secret_cipher, secret_nonce,
				secret_last4, events, project_ids, format, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				c.ID, x.org, c.Kind, c.Target, c.SecretCipher, c.SecretNonce, c.SecretLast4, jsonCol(c.Events), jsonCol(c.ProjectIDs), c.Format, ts(c.CreatedAt), ts(c.UpdatedAt))
			if err != nil {
				return mapErr(err, "notification channel")
			}
		}
		return nil
	})
}

func (s *orgStore) NotifyLanguage(ctx context.Context) (string, error) {
	var lang string
	err := s.d.q.QueryRowContext(ctx, `SELECT language FROM notification_settings WHERE org_id = ?`, s.org).Scan(&lang)
	if err != nil {
		if mapped := mapErr(err, "notification settings"); isNotFound(mapped) {
			return "zh", nil
		}
		return "", err
	}
	return lang, nil
}

func (s *orgStore) SetNotifyLanguage(ctx context.Context, lang string) error {
	if lang != "zh" && lang != "en" {
		return fmt.Errorf("language: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Get(ctx); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO notification_settings(org_id, language) VALUES (?, ?)
			ON CONFLICT(org_id) DO UPDATE SET language = excluded.language`, x.org, lang)
		return mapErr(err, "notification settings")
	})
}

// notificationMessageTTL bounds how long a sent card stays editable from Berth's side.
const notificationMessageTTL = 30 * 24 * time.Hour

func (s *orgStore) NotificationMessage(ctx context.Context, channelID, ref string) (*store.NotificationMessage, error) {
	m := store.NotificationMessage{OrgID: s.org, ChannelID: channelID, Ref: ref}
	var cr, up int64
	err := s.d.q.QueryRowContext(ctx, `SELECT chat_id, message_id, created_at, updated_at FROM notification_messages
		WHERE org_id = ? AND channel_id = ? AND ref = ? AND updated_at >= ?`, s.org, channelID, ref, ts(now().Add(-notificationMessageTTL))).
		Scan(&m.ChatID, &m.MessageID, &cr, &up)
	if err != nil {
		return nil, mapErr(err, "notification message")
	}
	m.CreatedAt, m.UpdatedAt = fromTS(cr), fromTS(up)
	return &m, nil
}

func (s *orgStore) PutNotificationMessage(ctx context.Context, m *store.NotificationMessage) error {
	if m.ChannelID == "" || m.Ref == "" || m.ChatID == "" || m.MessageID <= 0 {
		return fmt.Errorf("notification message: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(x *orgStore) error {
		var one int
		err := x.d.q.QueryRowContext(ctx, `SELECT 1 FROM notification_channels WHERE org_id = ? AND id = ?`, x.org, m.ChannelID).Scan(&one)
		if err != nil {
			return mapErr(err, "notification channel")
		}
		n := now()
		if _, err := x.d.q.ExecContext(ctx, `DELETE FROM notification_messages WHERE org_id = ? AND updated_at < ?`,
			x.org, ts(n.Add(-notificationMessageTTL))); err != nil {
			return err
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = n
		}
		m.OrgID, m.UpdatedAt = x.org, n
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO notification_messages(org_id, channel_id, ref, chat_id, message_id, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT(org_id, channel_id, ref) DO UPDATE SET chat_id = excluded.chat_id,
			message_id = excluded.message_id, updated_at = excluded.updated_at`,
			x.org, m.ChannelID, m.Ref, m.ChatID, m.MessageID, ts(m.CreatedAt), ts(m.UpdatedAt))
		return mapErr(err, "notification message")
	})
}

func isNotFound(err error) bool { return errors.Is(err, core.ErrNotFound) }
