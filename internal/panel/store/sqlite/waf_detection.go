package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

const wafDetectionCols = `detection, blocked, released_at`

// An enforced ban that nobody released; the caller adds the expiry bound.
const wafEnforcedBan = `level = 'ban' AND shadow = 0`

const maxWAFDetectionBytes = 8192

// scanWAFDetection lays the columns that own blocked and released_at over the stored JSON.
func scanWAFDetection(row interface{ Scan(...any) error }) (core.WAFDetection, error) {
	var (
		d        core.WAFDetection
		b        []byte
		blocked  int64
		released sql.NullInt64
	)
	if err := row.Scan(&b, &blocked, &released); err != nil {
		return d, err
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, err
	}
	d.Blocked = blocked
	d.ReleasedAt = nil
	if released.Valid {
		at := fromTS(released.Int64)
		d.ReleasedAt = &at
	}
	return d, nil
}

func nullWAFTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func (s *orgStore) PutWAFDetection(ctx context.Context, d core.WAFDetection) error {
	if d.OrgID != s.org {
		return core.ErrNotFound
	}
	if d.ID == "" {
		return core.ErrInvalid
	}
	return s.tx(ctx, func(t *orgStore) error {
		p, err := t.Project(ctx, d.ProjectID)
		if err != nil {
			return err
		}
		e, err := t.Environment(ctx, d.EnvironmentID)
		if err != nil {
			return err
		}
		v, err := t.Service(ctx, d.ServiceID)
		if err != nil {
			return err
		}
		if e.ProjectID != p.ID || v.ProjectID != p.ID {
			return core.ErrNotFound
		}
		old, err := t.WAFDetection(ctx, d.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		// A report that has not heard of the release must not revive the ban.
		if old != nil && old.ReleasedAt != nil {
			d.ReleasedAt, d.ReleasedBy = old.ReleasedAt, old.ReleasedBy
		}
		// Reports overtake each other, and there may be a second panel: the newer state stays.
		if old != nil && d.Rev < old.Rev {
			return nil
		}
		d.Blocked = 0
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		if len(b) > maxWAFDetectionBytes {
			return core.ErrInvalid
		}
		// An ID held by another organization is not visible above; the WHERE turns it into no
		// affected row.
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO waf_detections(id,org_id,project_id,environment_id,service_id,scope_id,client,level,shadow,started_at,updated_at,expires_at,released_at,detection)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET project_id=excluded.project_id,environment_id=excluded.environment_id,service_id=excluded.service_id,
			scope_id=excluded.scope_id,client=excluded.client,level=excluded.level,shadow=excluded.shadow,started_at=excluded.started_at,updated_at=excluded.updated_at,
			expires_at=excluded.expires_at,released_at=coalesce(waf_detections.released_at,excluded.released_at),detection=excluded.detection
			WHERE waf_detections.org_id=excluded.org_id`,
			d.ID, t.org, d.ProjectID, d.EnvironmentID, d.ServiceID, d.ScopeID, d.Client, d.Level, b2i(d.Shadow), ts(d.StartedAt), ts(d.UpdatedAt), nullWAFTime(d.ExpiresAt), nullWAFTime(d.ReleasedAt), b)
		if err != nil {
			return mapErr(err, "WAF detection")
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return fmt.Errorf("WAF detection %s: %w", d.ID, core.ErrNotFound)
		}
		return err
	})
}

func (s *orgStore) WAFDetection(ctx context.Context, id string) (*core.WAFDetection, error) {
	d, err := scanWAFDetection(s.d.q.QueryRowContext(ctx, `SELECT `+wafDetectionCols+` FROM waf_detections WHERE org_id = ? AND id = ?`, s.org, id))
	if err != nil {
		return nil, mapErr(err, "WAF detection")
	}
	return &d, nil
}

func (s *orgStore) wafDetectionList(ctx context.Context, query string, args ...any) ([]core.WAFDetection, error) {
	rows, err := s.d.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.WAFDetection{}
	for rows.Next() {
		d, err := scanWAFDetection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *orgStore) WAFDetections(ctx context.Context, f core.WAFDetectionFilter) ([]core.WAFDetection, error) {
	if _, err := s.Project(ctx, f.ProjectID); err != nil {
		return nil, err
	}
	// An organization-wide ban applies to every project, wherever it started.
	const orgBan = `(scope_id = ? AND ` + wafEnforcedBan + `)`
	var q strings.Builder
	q.WriteString(`SELECT ` + wafDetectionCols + ` FROM waf_detections WHERE org_id = ? AND (project_id = ? OR ` + orgBan + `)`)
	args := []any{s.org, f.ProjectID, s.org}
	if f.EnvironmentID != "" {
		e, err := s.Environment(ctx, f.EnvironmentID)
		if err != nil {
			return nil, err
		}
		if e.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
		q.WriteString(` AND (environment_id = ? OR ` + orgBan + ` OR (scope_id = ? AND ` + wafEnforcedBan + `))`)
		args = append(args, f.EnvironmentID, s.org, f.ProjectID)
	}
	if f.Level != "" {
		q.WriteString(` AND level = ?`)
		args = append(args, f.Level)
	}
	if !f.ActiveAt.IsZero() {
		q.WriteString(` AND ` + wafEnforcedBan + ` AND released_at IS NULL AND expires_at > ?`)
		args = append(args, ts(f.ActiveAt))
	}
	if f.Before != "" {
		q.WriteString(` AND id < ?`)
		args = append(args, f.Before)
	}
	q.WriteString(` ORDER BY id DESC LIMIT ?`)
	args = append(args, min(max(f.Limit, 1), 200))
	return s.wafDetectionList(ctx, q.String(), args...)
}

func (s *orgStore) WAFBans(ctx context.Context, now time.Time, limit int) ([]core.WAFDetection, error) {
	return s.wafDetectionList(ctx, `SELECT `+wafDetectionCols+` FROM waf_detections WHERE org_id = ? AND `+wafEnforcedBan+` AND released_at IS NULL AND expires_at > ? ORDER BY id DESC LIMIT ?`,
		s.org, ts(now), max(limit, 0))
}

func (s *orgStore) WAFClientBans(ctx context.Context, scopeID, client string, since time.Time) ([]core.WAFDetection, error) {
	return s.wafDetectionList(ctx, `SELECT `+wafDetectionCols+` FROM waf_detections WHERE org_id = ? AND scope_id = ? AND client = ? AND started_at >= ? AND `+wafEnforcedBan+` ORDER BY started_at DESC, id DESC`,
		s.org, scopeID, client, ts(since))
}

func (s *orgStore) AddWAFDetectionHits(ctx context.Context, id string, n int64) error {
	if n < 0 {
		return core.ErrInvalid
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE waf_detections SET blocked = blocked + ? WHERE org_id = ? AND id = ?`, n, s.org, id)
	return affected(res, err, "WAF detection")
}

func (s *orgStore) ReleaseWAFDetection(ctx context.Context, id, by string, at time.Time) (*core.WAFDetection, error) {
	var out *core.WAFDetection
	err := s.tx(ctx, func(t *orgStore) error {
		d, err := t.WAFDetection(ctx, id)
		if err != nil {
			return err
		}
		if !d.BanActive(at) {
			return fmt.Errorf("WAF detection %s is not a ban in force: %w", id, core.ErrConflict)
		}
		at = at.UTC()
		d.ReleasedAt, d.ReleasedBy, d.UpdatedAt = &at, by, at
		stored := *d
		stored.Blocked = 0
		b, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE waf_detections SET released_at = ?, updated_at = ?, detection = ? WHERE org_id = ? AND id = ?`, ts(at), ts(at), b, t.org, id)
		if err := affected(res, err, "WAF detection"); err != nil {
			return err
		}
		out = d
		return nil
	})
	return out, err
}

func (s *orgStore) PruneWAFDetections(ctx context.Context, before time.Time) error {
	// expires_at is NULL below "ban", and NULL would fall out of a negated comparison.
	if err := pruneChunks(ctx, s.d.q,
		`DELETE FROM waf_detections WHERE org_id = ? AND id IN (SELECT id FROM waf_detections WHERE org_id = ? AND updated_at < ?
			AND (level <> 'ban' OR shadow = 1 OR released_at IS NOT NULL OR expires_at IS NULL OR expires_at <= ?) LIMIT ?)`,
		s.org, s.org, ts(before), ts(now()), pruneChunk); err != nil {
		return err
	}
	// Anyone can make an entry by scanning from many addresses: the newest are kept.
	var cutoff string
	err := s.d.q.QueryRowContext(ctx, `SELECT id FROM waf_detections WHERE org_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?`, s.org, maxDetectionRows-1).Scan(&cutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return pruneChunks(ctx, s.d.q,
		`DELETE FROM waf_detections WHERE org_id = ? AND id IN (SELECT id FROM waf_detections WHERE org_id = ? AND id < ?
			AND (level <> 'ban' OR shadow = 1 OR released_at IS NOT NULL OR expires_at IS NULL OR expires_at <= ?) LIMIT ?)`,
		s.org, s.org, cutoff, ts(now()), pruneChunk)
}

// maxDetectionRows is how many detections an organization keeps, apart from bans in force.
var maxDetectionRows = 50_000
