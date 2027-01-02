package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const wafIPBlockCols = `id, org_id, project_id, environment_id, scope, scope_id, address, reason, created_by, created_at, expires_at, removed_at, removed_by, blocked, last_hit_at`

// platformOwner stands for the entries without an organization. No organization can have this ID.
const platformOwner = "\x00platform"

func (s *systemStore) PlatformIPBlocks() store.WAFIPBlockStore {
	return &orgStore{d: s.d, org: platformOwner}
}

// wafBlockOwner is the WHERE clause that keeps one owner's entries apart, and its argument.
func (s *orgStore) wafBlockOwner() (string, []any) {
	if s.org == platformOwner {
		return `org_id IS NULL`, nil
	}
	return `org_id = ?`, []any{s.org}
}

func scanWAFIPBlock(row scanner) (core.WAFIPBlock, error) {
	var (
		b                      core.WAFIPBlock
		org, project, env      sql.NullString
		created                int64
		expires, removed, last sql.NullInt64
	)
	err := row.Scan(&b.ID, &org, &project, &env, &b.Scope, &b.ScopeID, &b.Address, &b.Reason, &b.CreatedBy, &created, &expires, &removed, &b.RemovedBy, &b.Blocked, &last)
	b.OrgID, b.ProjectID, b.EnvironmentID, b.CreatedAt = org.String, project.String, env.String, fromTS(created)
	for _, x := range []struct {
		n sql.NullInt64
		t **time.Time
	}{{expires, &b.ExpiresAt}, {removed, &b.RemovedAt}, {last, &b.LastHitAt}} {
		if x.n.Valid {
			at := fromTS(x.n.Int64)
			*x.t = &at
		}
	}
	return b, err
}

func (s *orgStore) WAFIPBlocks(ctx context.Context, f core.WAFIPBlockFilter) ([]core.WAFIPBlock, error) {
	owner, args := s.wafBlockOwner()
	var q strings.Builder
	q.WriteString(`SELECT ` + wafIPBlockCols + ` FROM waf_ip_blocks WHERE ` + owner)
	if f.ProjectID != "" {
		if _, err := s.Project(ctx, f.ProjectID); err != nil {
			return nil, err
		}
		q.WriteString(` AND (project_id = ? OR scope = ?)`)
		args = append(args, f.ProjectID, core.WAFBanOrganization)
	}
	if !f.ActiveAt.IsZero() {
		q.WriteString(` AND removed_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`)
		args = append(args, ts(f.ActiveAt))
	}
	if f.Before != "" {
		q.WriteString(` AND id < ?`)
		args = append(args, f.Before)
	}
	q.WriteString(` ORDER BY id DESC LIMIT ?`)
	rows, err := s.d.q.QueryContext(ctx, q.String(), append(args, min(max(f.Limit, 1), core.WAFMaxOrgBlocks))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.WAFIPBlock{}
	for rows.Next() {
		b, err := scanWAFIPBlock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *orgStore) WAFIPBlock(ctx context.Context, id string) (*core.WAFIPBlock, error) {
	owner, args := s.wafBlockOwner()
	b, err := scanWAFIPBlock(s.d.q.QueryRowContext(ctx, `SELECT `+wafIPBlockCols+` FROM waf_ip_blocks WHERE `+owner+` AND id = ?`, append(args, id)...))
	if err != nil {
		return nil, mapErr(err, "IP block")
	}
	return &b, nil
}

func (s *orgStore) CreateWAFIPBlock(ctx context.Context, b *core.WAFIPBlock) error {
	if b.ID == "" {
		return fmt.Errorf("IP block: %w", core.ErrInvalid)
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = now()
	}
	if b.OrgID = s.org; s.org == platformOwner {
		b.OrgID = ""
	}
	if err := b.Normalize(); err != nil {
		return err
	}
	return s.tx(ctx, func(t *orgStore) error {
		if b.ProjectID != "" {
			if _, err := t.Project(ctx, b.ProjectID); err != nil {
				return err
			}
		}
		if b.EnvironmentID != "" {
			if e, err := t.Environment(ctx, b.EnvironmentID); err != nil {
				return err
			} else if e.ProjectID != b.ProjectID || e.Status == core.EnvDeleted {
				return core.ErrNotFound
			}
		}
		owner, args := t.wafBlockOwner()
		const active = ` AND removed_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`
		var same, all int
		if err := t.d.q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN scope_id = ? AND address = ? THEN 1 ELSE 0 END), 0) FROM waf_ip_blocks WHERE `+owner+active,
			append(append([]any{b.ScopeID, b.Address}, args...), ts(b.CreatedAt))...).Scan(&all, &same); err != nil {
			return err
		}
		if same > 0 {
			return fmt.Errorf("%s is blocked already: %w", b.Address, core.ErrConflict)
		}
		if all >= core.WAFMaxOrgBlocks {
			return fmt.Errorf("at most %d IP blocks can be in force: %w", core.WAFMaxOrgBlocks, core.ErrConflict)
		}
		null := func(v string) any {
			if v == "" {
				return nil
			}
			return v
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO waf_ip_blocks(id,org_id,project_id,environment_id,scope,scope_id,address,reason,created_by,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			b.ID, null(b.OrgID), null(b.ProjectID), null(b.EnvironmentID), b.Scope, b.ScopeID, b.Address, b.Reason, b.CreatedBy, ts(b.CreatedAt), nullWAFTime(b.ExpiresAt))
		return mapErr(err, "IP block")
	})
}

func (s *orgStore) RemoveWAFIPBlock(ctx context.Context, id, by string, at time.Time) (*core.WAFIPBlock, error) {
	var out *core.WAFIPBlock
	err := s.tx(ctx, func(t *orgStore) error {
		b, err := t.WAFIPBlock(ctx, id)
		if err != nil {
			return err
		}
		if !b.Active(at) {
			return fmt.Errorf("IP block %s is not in force: %w", id, core.ErrConflict)
		}
		at = at.UTC()
		b.RemovedAt, b.RemovedBy, out = &at, by, b
		owner, args := t.wafBlockOwner()
		res, err := t.d.q.ExecContext(ctx, `UPDATE waf_ip_blocks SET removed_at = ?, removed_by = ? WHERE `+owner+` AND id = ? AND removed_at IS NULL`, append(append([]any{ts(at), by}, args...), id)...)
		return affected(res, err, "IP block")
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *orgStore) AddWAFIPBlockHits(ctx context.Context, id string, n int64, at time.Time) error {
	if n < 0 {
		return core.ErrInvalid
	}
	owner, args := s.wafBlockOwner()
	res, err := s.d.q.ExecContext(ctx, `UPDATE waf_ip_blocks SET blocked = blocked + ?, last_hit_at = ? WHERE `+owner+` AND id = ?`, append(append([]any{n, ts(at)}, args...), id)...)
	return affected(res, err, "IP block")
}

func (s *orgStore) PruneWAFIPBlocks(ctx context.Context, before time.Time) error {
	owner, args := s.wafBlockOwner()
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM waf_ip_blocks WHERE `+owner+` AND (removed_at < ? OR expires_at < ?)`, append(args, ts(before), ts(before))...)
	return err
}
