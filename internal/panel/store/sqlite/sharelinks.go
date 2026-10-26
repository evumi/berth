package sqlite

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

const shareCols = `id, org_id, environment_id, host, created_by, created_at, expires_at, revoked_at`

func scanShare(s scanner) (*core.ShareLink, error) {
	var l core.ShareLink
	var created, expires, revoked int64
	if err := s.Scan(&l.ID, &l.OrgID, &l.EnvironmentID, &l.Host, &l.CreatedBy, &created, &expires, &revoked); err != nil {
		return nil, err
	}
	l.CreatedAt, l.ExpiresAt = fromTS(created), fromTS(expires)
	if revoked != 0 {
		t := fromTS(revoked)
		l.RevokedAt = &t
	}
	return &l, nil
}

func (s *orgStore) CreateShareLink(ctx context.Context, l *core.ShareLink) error {
	if l.ID == "" {
		l.ID = ids.New("shr")
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = now()
	}
	l.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Environment(ctx, l.EnvironmentID); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO share_links(`+shareCols+`) VALUES (?,?,?,?,?,?,?,0)`,
			l.ID, t.org, l.EnvironmentID, l.Host, l.CreatedBy, ts(l.CreatedAt), ts(l.ExpiresAt))
		return mapErr(err, "share link")
	})
}

func (s *orgStore) ShareLink(ctx context.Context, id string) (*core.ShareLink, error) {
	l, err := scanShare(s.d.q.QueryRowContext(ctx, `SELECT `+shareCols+` FROM share_links WHERE org_id = ? AND id = ?`, s.org, id))
	return l, mapErr(err, "share link")
}

func (s *orgStore) ShareLinks(ctx context.Context, environmentID string, since time.Time) ([]core.ShareLink, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+shareCols+` FROM share_links
		WHERE org_id = ? AND environment_id = ? AND expires_at > ? AND (revoked_at = 0 OR revoked_at > ?)
		ORDER BY created_at DESC, id DESC LIMIT 200`, s.org, environmentID, ts(since), ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.ShareLink
	for rows.Next() {
		l, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

func (s *orgStore) RevokeShareLink(ctx context.Context, id string, at time.Time) error {
	if _, err := s.ShareLink(ctx, id); err != nil {
		return err
	}
	_, err := s.d.q.ExecContext(ctx, `UPDATE share_links SET revoked_at = ? WHERE org_id = ? AND id = ? AND revoked_at = 0`,
		ts(at), s.org, id)
	return mapErr(err, "share link")
}

func (s *systemStore) RevokedShareLinks(ctx context.Context, at time.Time) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id FROM share_links WHERE revoked_at != 0 AND expires_at > ? ORDER BY id`, ts(at))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
