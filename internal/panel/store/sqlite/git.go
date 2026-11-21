package sqlite

import (
	"context"
	"time"

	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

const gitConnCols = `id, org_id, provider, base_url, name, account, token_last4, token_expires_at, status, problem, created_by, created_at,
	token_cipher, token_nonce, webhook_cipher, webhook_nonce, token_reminder_stage`

func scanGitConn(s scanner) (*core.GitConnection, error) {
	var c core.GitConnection
	var provider string
	var exp, created int64
	if err := s.Scan(&c.ID, &c.OrgID, &provider, &c.BaseURL, &c.Name, &c.Account, &c.TokenLast4, &exp, &c.Status, &c.Problem,
		&c.CreatedBy, &created, &c.TokenCipher, &c.TokenNonce, &c.WebhookCipher, &c.WebhookNonce, &c.TokenReminder); err != nil {
		return nil, err
	}
	c.Provider = core.GitProvider(provider)
	if exp != 0 {
		c.TokenExpiresAt = fromTS(exp)
	}
	c.CreatedAt = fromTS(created)
	return &c, nil
}

func optTS(n int64, zero bool) int64 {
	if zero {
		return 0
	}
	return n
}

func (s *orgStore) CreateGitConnection(ctx context.Context, c *core.GitConnection) error {
	if c.ID == "" {
		c.ID = ids.New(ids.GitConnection)
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now()
	}
	if c.Status == "" {
		c.Status = "ok"
	}
	c.OrgID = s.org
	if len(c.TokenCipher) == 0 || len(c.WebhookCipher) == 0 {
		return core.ErrInvalid // never store a connection without its sealed secrets
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO git_connections(`+gitConnCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, t.org, string(c.Provider), c.BaseURL, c.Name, c.Account, c.TokenLast4, optTS(ts(c.TokenExpiresAt), c.TokenExpiresAt.IsZero()),
			c.Status, c.Problem, c.CreatedBy, ts(c.CreatedAt), c.TokenCipher, c.TokenNonce, c.WebhookCipher, c.WebhookNonce, c.TokenReminder)
		return mapErr(err, "git connection")
	})
}

func (s *orgStore) GitConnection(ctx context.Context, id string) (*core.GitConnection, error) {
	c, err := scanGitConn(s.d.q.QueryRowContext(ctx, `SELECT `+gitConnCols+` FROM git_connections WHERE org_id = ? AND id = ?`, s.org, id))
	return c, mapErr(err, "git connection")
}

func (s *orgStore) GitConnections(ctx context.Context) ([]core.GitConnection, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+gitConnCols+` FROM git_connections WHERE org_id = ? ORDER BY created_at, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.GitConnection
	for rows.Next() {
		c, err := scanGitConn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *orgStore) UpdateGitConnection(ctx context.Context, c *core.GitConnection) error {
	if len(c.TokenCipher) == 0 {
		return core.ErrInvalid
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE git_connections SET name = ?, account = ?, token_last4 = ?, token_expires_at = ?, status = ?, problem = ?,
		token_cipher = ?, token_nonce = ? WHERE org_id = ? AND id = ?`,
		c.Name, c.Account, c.TokenLast4, optTS(ts(c.TokenExpiresAt), c.TokenExpiresAt.IsZero()), c.Status, c.Problem, c.TokenCipher, c.TokenNonce, s.org, c.ID)
	return affected(res, err, "git connection")
}

func (s *orgStore) DeleteGitConnection(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.GitConnection(ctx, id); err != nil {
			return err
		}
		// Services keep their repository URL and clone anonymously from now on.
		if _, err := t.d.q.ExecContext(ctx, `UPDATE services SET source = json_remove(source, '$.git_connection_id', '$.git_repo_id'),
			git_connection_id = '', git_repo_id = 0 WHERE org_id = ? AND git_connection_id = ?`, t.org, id); err != nil {
			return err
		}
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM git_push_heads WHERE org_id = ? AND connection_id = ?`, t.org, id); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM git_connections WHERE org_id = ? AND id = ?`, t.org, id)
		return affected(res, err, "git connection")
	})
}

func (s *orgStore) PutGitRepoHook(ctx context.Context, h *core.GitRepoHook) error {
	h.OrgID = s.org
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.GitConnection(ctx, h.ConnectionID); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO git_repo_hooks(org_id, connection_id, repo_id, hook_id, created_at) VALUES (?,?,?,?,?)
			ON CONFLICT(connection_id, repo_id) DO UPDATE SET hook_id = excluded.hook_id, created_at = excluded.created_at
			WHERE git_repo_hooks.org_id = excluded.org_id`, t.org, h.ConnectionID, h.RepoID, h.HookID, ts(h.CreatedAt))
		return mapErr(err, "git repository hook")
	})
}

func (s *orgStore) GitRepoHook(ctx context.Context, connectionID string, repoID int64) (*core.GitRepoHook, error) {
	h := core.GitRepoHook{OrgID: s.org, ConnectionID: connectionID, RepoID: repoID}
	var at int64
	err := s.d.q.QueryRowContext(ctx, `SELECT hook_id, created_at FROM git_repo_hooks WHERE org_id = ? AND connection_id = ? AND repo_id = ?`,
		s.org, connectionID, repoID).Scan(&h.HookID, &at)
	if err != nil {
		return nil, mapErr(err, "git repository hook")
	}
	h.CreatedAt = fromTS(at)
	return &h, nil
}

func (s *orgStore) GitRepoHooks(ctx context.Context, connectionID string) ([]core.GitRepoHook, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT repo_id, hook_id, created_at FROM git_repo_hooks WHERE org_id = ? AND connection_id = ? ORDER BY repo_id`,
		s.org, connectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.GitRepoHook
	for rows.Next() {
		h := core.GitRepoHook{OrgID: s.org, ConnectionID: connectionID}
		var at int64
		if err := rows.Scan(&h.RepoID, &h.HookID, &at); err != nil {
			return nil, err
		}
		h.CreatedAt = fromTS(at)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteGitRepoHook(ctx context.Context, connectionID string, repoID int64) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM git_repo_hooks WHERE org_id = ? AND connection_id = ? AND repo_id = ?`, s.org, connectionID, repoID)
	return affected(res, err, "git repository hook")
}

func (s *orgStore) ServicesByConnection(ctx context.Context, connectionID string) ([]core.Service, error) {
	if strings.TrimSpace(connectionID) == "" {
		return nil, nil
	}
	return s.queryServices(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? AND git_connection_id = ? ORDER BY created_at, id`, s.org, connectionID)
}

func (s *systemStore) GitConnectionOrg(ctx context.Context, id string) (string, error) {
	var org string
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id FROM git_connections WHERE id = ?`, id).Scan(&org)
	return org, mapErr(err, "git connection")
}

func (s *orgStore) SetGitConnectionStatus(ctx context.Context, id, status, problem string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE git_connections SET status = ?, problem = ? WHERE org_id = ? AND id = ?`, status, problem, s.org, id)
	return affected(res, err, "git connection")
}

func (s *orgStore) SetGitConnectionTokenInfo(ctx context.Context, id, account string, expiresAt time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE git_connections SET account = ?, token_expires_at = ? WHERE org_id = ? AND id = ?`,
		account, optTS(ts(expiresAt), expiresAt.IsZero()), s.org, id)
	return affected(res, err, "git connection")
}

func (s *orgStore) SetGitConnectionReminder(ctx context.Context, id string, stage int) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE git_connections SET token_reminder_stage = ? WHERE org_id = ? AND id = ?`, stage, s.org, id)
	return affected(res, err, "git connection")
}

func (s *orgStore) SetGitConnectionName(ctx context.Context, id, name string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE git_connections SET name = ? WHERE org_id = ? AND id = ?`, name, s.org, id)
	return affected(res, err, "git connection")
}
