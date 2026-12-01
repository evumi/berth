package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Database point-in-time recovery (migration 0096).

const pitrCols = `org_id, service_id, environment_id, enabled, window_days, status, status_detail, node_id, container_id, timeline, archived_lsn,
	server_lsn, lag_bytes, recoverable_until, slot_wal_status, storage_bytes, reported_at, alert_state, enabled_by, enabled_at, updated_at, key_version`

func scanPitrConfig(sc scanner) (*store.PitrConfig, error) {
	var c store.PitrConfig
	var en int
	var until, rep, enAt, up int64
	if err := sc.Scan(&c.OrgID, &c.ServiceID, &c.EnvironmentID, &en, &c.WindowDays, &c.Status, &c.StatusDetail, &c.NodeID, &c.ContainerID, &c.Timeline,
		&c.ArchivedLSN, &c.ServerLSN, &c.LagBytes, &until, &c.SlotWALStatus, &c.StorageBytes, &rep, &c.AlertState, &c.EnabledBy, &enAt, &up, &c.KeyVersion); err != nil {
		return nil, err
	}
	c.Enabled = en != 0
	c.RecoverableUntil, c.ReportedAt, c.EnabledAt, c.UpdatedAt = fromTS(until), fromTS(rep), fromTS(enAt), fromTS(up)
	return &c, nil
}

func (s *orgStore) PitrConfigOf(ctx context.Context, serviceID, environmentID string) (*store.PitrConfig, error) {
	c, err := scanPitrConfig(s.d.q.QueryRowContext(ctx, `SELECT `+pitrCols+` FROM database_pitr WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
		s.org, serviceID, environmentID))
	return c, mapErr(err, "pitr config")
}

// checkServiceEnv loads the org's service and environment and refuses a pair of two projects
// (the other org's ids are not found).
func (s *orgStore) checkServiceEnv(ctx context.Context, serviceID, environmentID, what string) error {
	svc, err := s.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	env, err := s.Environment(ctx, environmentID)
	if err != nil {
		return err
	}
	if env.ProjectID != svc.ProjectID {
		return fmt.Errorf("%s: environment %s: %w", what, environmentID, core.ErrNotFound)
	}
	return nil
}

func (s *orgStore) PutPitrConfig(ctx context.Context, c *store.PitrConfig) error {
	if c.WindowDays <= 0 {
		return fmt.Errorf("pitr config: window_days required: %w", core.ErrInvalid)
	}
	c.OrgID = s.org
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkServiceEnv(ctx, c.ServiceID, c.EnvironmentID, "pitr config"); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO database_pitr(`+pitrCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(service_id, environment_id) DO UPDATE SET enabled=excluded.enabled, window_days=excluded.window_days,
			status=excluded.status, status_detail=excluded.status_detail, node_id=excluded.node_id, container_id=excluded.container_id, timeline=excluded.timeline,
			archived_lsn=excluded.archived_lsn, server_lsn=excluded.server_lsn, lag_bytes=excluded.lag_bytes,
			recoverable_until=excluded.recoverable_until, slot_wal_status=excluded.slot_wal_status, storage_bytes=excluded.storage_bytes,
			reported_at=excluded.reported_at, alert_state=excluded.alert_state, enabled_by=excluded.enabled_by,
			enabled_at=excluded.enabled_at, updated_at=excluded.updated_at, key_version=excluded.key_version WHERE database_pitr.org_id = excluded.org_id`,
			x.org, c.ServiceID, c.EnvironmentID, b2i(c.Enabled), c.WindowDays, c.Status, c.StatusDetail, c.NodeID, c.ContainerID, c.Timeline,
			c.ArchivedLSN, c.ServerLSN, c.LagBytes, ts(c.RecoverableUntil), c.SlotWALStatus, c.StorageBytes, ts(c.ReportedAt),
			c.AlertState, c.EnabledBy, ts(c.EnabledAt), ts(c.UpdatedAt), c.KeyVersion)
		return mapErr(err, "pitr config")
	})
}

func (s *orgStore) PutPitrStatus(ctx context.Context, c *store.PitrConfig) (bool, error) {
	res, err := s.d.q.ExecContext(ctx, `UPDATE database_pitr SET status = ?, status_detail = ?, node_id = ?, container_id = ?, timeline = ?,
		archived_lsn = ?, server_lsn = ?, lag_bytes = ?, recoverable_until = ?, slot_wal_status = ?, storage_bytes = ?, reported_at = ?,
		alert_state = ?, updated_at = ?, key_version = ? WHERE org_id = ? AND service_id = ? AND environment_id = ? AND enabled = 1`,
		c.Status, c.StatusDetail, c.NodeID, c.ContainerID, c.Timeline, c.ArchivedLSN, c.ServerLSN, c.LagBytes, ts(c.RecoverableUntil),
		c.SlotWALStatus, c.StorageBytes, ts(c.ReportedAt), c.AlertState, ts(c.UpdatedAt), c.KeyVersion, s.org, c.ServiceID, c.EnvironmentID)
	if err != nil {
		return false, mapErr(err, "pitr status")
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *orgStore) FinishPitrStop(ctx context.Context, serviceID, environmentID string) error {
	_, err := s.d.q.ExecContext(ctx, `UPDATE database_pitr SET status = ?, status_detail = '', updated_at = ?
		WHERE org_id = ? AND service_id = ? AND environment_id = ? AND enabled = 0 AND status = ?`,
		store.PitrDisabled, ts(now()), s.org, serviceID, environmentID, store.PitrStopping)
	return mapErr(err, "pitr config")
}

const pitrBaseCols = `id, org_id, service_id, environment_id, status, trigger, object_key, meta_key, size_bytes, start_lsn, end_lsn, timeline,
	server_version, encryption, key_version, started_at, finished_at, error, created_by`

func scanPitrBase(sc scanner) (*store.PitrBase, error) {
	var b store.PitrBase
	var started, fin int64
	if err := sc.Scan(&b.ID, &b.OrgID, &b.ServiceID, &b.EnvironmentID, &b.Status, &b.Trigger, &b.ObjectKey, &b.MetaKey, &b.SizeBytes,
		&b.StartLSN, &b.EndLSN, &b.Timeline, &b.ServerVersion, &b.Encryption, &b.KeyVersion, &started, &fin, &b.Error, &b.CreatedBy); err != nil {
		return nil, err
	}
	b.StartedAt, b.FinishedAt = fromTS(started), fromTS(fin)
	return &b, nil
}

func (s *orgStore) CreatePitrBase(ctx context.Context, b *store.PitrBase) error {
	if b.ID == "" {
		b.ID = ids.New("pbk")
	}
	if b.StartedAt.IsZero() {
		b.StartedAt = now()
	}
	if b.Status == "" {
		b.Status = store.PitrBaseRunning
	}
	b.OrgID = s.org
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkServiceEnv(ctx, b.ServiceID, b.EnvironmentID, "pitr base"); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO database_pitr_bases(`+pitrBaseCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			b.ID, x.org, b.ServiceID, b.EnvironmentID, b.Status, b.Trigger, b.ObjectKey, b.MetaKey, b.SizeBytes, b.StartLSN, b.EndLSN,
			b.Timeline, b.ServerVersion, b.Encryption, b.KeyVersion, ts(b.StartedAt), ts(b.FinishedAt), b.Error, b.CreatedBy)
		return mapErr(err, "pitr base")
	})
}

func (s *orgStore) UpdatePitrBase(ctx context.Context, b *store.PitrBase) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE database_pitr_bases SET status = ?, object_key = ?, meta_key = ?, size_bytes = ?, start_lsn = ?,
		end_lsn = ?, timeline = ?, server_version = ?, encryption = ?, key_version = ?, finished_at = ?, error = ? WHERE org_id = ? AND id = ?`,
		b.Status, b.ObjectKey, b.MetaKey, b.SizeBytes, b.StartLSN, b.EndLSN, b.Timeline, b.ServerVersion, b.Encryption, b.KeyVersion, ts(b.FinishedAt), b.Error, s.org, b.ID)
	return affected(res, err, "pitr base")
}

func (s *orgStore) PitrBases(ctx context.Context, serviceID, environmentID string, limit int) ([]store.PitrBase, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+pitrBaseCols+` FROM database_pitr_bases WHERE org_id = ? AND service_id = ? AND environment_id = ?
		ORDER BY started_at DESC, id DESC LIMIT ?`, s.org, serviceID, environmentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PitrBase
	for rows.Next() {
		b, err := scanPitrBase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *orgStore) AddPitrGap(ctx context.Context, g *store.PitrGap) (bool, error) {
	if g.ID == "" {
		g.ID = ids.New("pgp")
	}
	if g.DetectedAt.IsZero() {
		g.DetectedAt = now()
	}
	g.OrgID = s.org
	added := false
	err := s.tx(ctx, func(x *orgStore) error {
		if err := x.checkServiceEnv(ctx, g.ServiceID, g.EnvironmentID, "pitr gap"); err != nil {
			return err
		}
		res, err := x.d.q.ExecContext(ctx, `INSERT OR IGNORE INTO database_pitr_gaps(id, org_id, service_id, environment_id, timeline, from_lsn,
			to_lsn, from_at, to_at, reason, detected_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			g.ID, x.org, g.ServiceID, g.EnvironmentID, g.Timeline, g.FromLSN, g.ToLSN, ts(g.From), ts(g.To), g.Reason, ts(g.DetectedAt))
		if err != nil {
			return mapErr(err, "pitr gap")
		}
		n, err := res.RowsAffected()
		added = n > 0
		return err
	})
	return added, err
}

func (s *orgStore) PitrGaps(ctx context.Context, serviceID, environmentID string) ([]store.PitrGap, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, service_id, environment_id, timeline, from_lsn, to_lsn, from_at, to_at, reason, detected_at
		FROM database_pitr_gaps WHERE org_id = ? AND service_id = ? AND environment_id = ? ORDER BY from_at, id`, s.org, serviceID, environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PitrGap
	for rows.Next() {
		var g store.PitrGap
		var from, to, det int64
		if err := rows.Scan(&g.ID, &g.OrgID, &g.ServiceID, &g.EnvironmentID, &g.Timeline, &g.FromLSN, &g.ToLSN, &from, &to, &g.Reason, &det); err != nil {
			return nil, err
		}
		g.From, g.To, g.DetectedAt = fromTS(from), fromTS(to), fromTS(det)
		out = append(out, g)
	}
	return out, rows.Err()
}

const pitrRestoreCols = `id, org_id, source_service_id, source_environment_id, new_service_id, new_environment_id, node_id, target_time, base_id,
	status, replayed_until, error, created_by, created_at, updated_at, finished_at`

func scanPitrRestore(sc scanner) (*store.PitrRestore, error) {
	var r store.PitrRestore
	var target, replayed, created, updated, fin int64
	if err := sc.Scan(&r.ID, &r.OrgID, &r.SourceServiceID, &r.SourceEnvironmentID, &r.NewServiceID, &r.NewEnvironmentID, &r.NodeID, &target,
		&r.BaseID, &r.Status, &replayed, &r.Error, &r.CreatedBy, &created, &updated, &fin); err != nil {
		return nil, err
	}
	r.TargetTime, r.ReplayedUntil, r.CreatedAt, r.UpdatedAt, r.FinishedAt = fromTS(target), fromTS(replayed), fromTS(created), fromTS(updated), fromTS(fin)
	return &r, nil
}

func (s *orgStore) CreatePitrRestore(ctx context.Context, r *store.PitrRestore) error {
	if r.ID == "" {
		r.ID = ids.New("prs")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now()
	}
	r.UpdatedAt = r.CreatedAt
	if r.Status == "" {
		r.Status = store.PitrRestorePreparing
	}
	r.OrgID = s.org
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkServiceEnv(ctx, r.SourceServiceID, r.SourceEnvironmentID, "pitr restore"); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO database_pitr_restores(`+pitrRestoreCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, x.org, r.SourceServiceID, r.SourceEnvironmentID, r.NewServiceID, r.NewEnvironmentID, r.NodeID, ts(r.TargetTime), r.BaseID,
			r.Status, ts(r.ReplayedUntil), r.Error, r.CreatedBy, ts(r.CreatedAt), ts(r.UpdatedAt), ts(r.FinishedAt))
		return mapErr(err, "pitr restore")
	})
}

func (s *orgStore) UpdatePitrRestore(ctx context.Context, r *store.PitrRestore) error {
	r.UpdatedAt = now()
	res, err := s.d.q.ExecContext(ctx, `UPDATE database_pitr_restores SET new_service_id = ?, new_environment_id = ?, node_id = ?, base_id = ?,
		status = ?, replayed_until = ?, error = ?, updated_at = ?, finished_at = ? WHERE org_id = ? AND id = ?`,
		r.NewServiceID, r.NewEnvironmentID, r.NodeID, r.BaseID, r.Status, ts(r.ReplayedUntil), r.Error, ts(r.UpdatedAt), ts(r.FinishedAt), s.org, r.ID)
	return affected(res, err, "pitr restore")
}

func (s *orgStore) PitrRestore(ctx context.Context, id string) (*store.PitrRestore, error) {
	r, err := scanPitrRestore(s.d.q.QueryRowContext(ctx, `SELECT `+pitrRestoreCols+` FROM database_pitr_restores WHERE org_id = ? AND id = ?`, s.org, id))
	return r, mapErr(err, "pitr restore")
}

func (s *orgStore) PitrRestores(ctx context.Context, serviceID string, limit int) ([]store.PitrRestore, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+pitrRestoreCols+` FROM database_pitr_restores WHERE org_id = ? AND source_service_id = ?
		ORDER BY created_at DESC, id DESC LIMIT ?`, s.org, serviceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PitrRestore
	for rows.Next() {
		r, err := scanPitrRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *systemStore) PitrConfigs(ctx context.Context) ([]store.PitrConfig, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+pitrCols+` FROM database_pitr WHERE enabled = 1 OR status = 'stopping' ORDER BY org_id, service_id, environment_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PitrConfig
	for rows.Next() {
		c, err := scanPitrConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *systemStore) PitrRestoresRunning(ctx context.Context) ([]store.PitrRestore, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+pitrRestoreCols+` FROM database_pitr_restores WHERE status NOT IN (?, ?) ORDER BY created_at`,
		store.PitrRestoreSucceeded, store.PitrRestoreFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PitrRestore
	for rows.Next() {
		r, err := scanPitrRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}
