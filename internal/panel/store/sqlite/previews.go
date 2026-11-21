package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// P1 GitHub App and preview environment tables (migration 0002).

func (s *orgStore) DeleteInstallation(ctx context.Context, installationID int64) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM github_installations WHERE org_id = ? AND installation_id = ?`, s.org, installationID)
	return affected(res, err, "installation")
}

func (s *orgStore) PreviewCopyKeys(ctx context.Context, projectID string) ([]string, error) {
	var raw string
	err := s.d.q.QueryRowContext(ctx, `SELECT preview_copy_keys FROM projects WHERE org_id = ? AND id = ?`, s.org, projectID).Scan(&raw)
	if err != nil {
		return nil, mapErr(err, "project")
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return nil, fmt.Errorf("project %s: decode preview_copy_keys: %w", projectID, err)
	}
	return keys, nil
}

func (s *orgStore) SetPreviewCopyKeys(ctx context.Context, projectID string, keys []string) error {
	if keys == nil {
		keys = []string{}
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE projects SET preview_copy_keys = ? WHERE org_id = ? AND id = ?`, string(b), s.org, projectID)
	return affected(res, err, "project")
}

const previewLinkCols = `org_id, environment_id, installation_id, repo_id, repo_full_name, head_repo_id, comment_id, connection_id`

func (s *orgStore) PreviewLink(ctx context.Context, environmentID string) (*store.PreviewLink, error) {
	var l store.PreviewLink
	err := s.d.q.QueryRowContext(ctx, `SELECT `+previewLinkCols+` FROM preview_links WHERE org_id = ? AND environment_id = ?`, s.org, environmentID).
		Scan(&l.OrgID, &l.EnvironmentID, &l.InstallationID, &l.RepoID, &l.RepoFullName, &l.HeadRepoID, &l.CommentID, &l.ConnectionID)
	if err != nil {
		return nil, mapErr(err, "preview link")
	}
	return &l, nil
}

func (s *orgStore) SetPreviewLink(ctx context.Context, l *store.PreviewLink) error {
	l.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		e, err := t.Environment(ctx, l.EnvironmentID)
		if err != nil {
			return err
		}
		if e.Kind != core.EnvPreview {
			return fmt.Errorf("preview link on a %s environment: %w", e.Kind, core.ErrInvalid)
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO preview_links(`+previewLinkCols+`) VALUES (?,?,?,?,?,?,?,?)
			ON CONFLICT(environment_id) DO UPDATE SET connection_id = excluded.connection_id, installation_id = excluded.installation_id, repo_id = excluded.repo_id,
			repo_full_name = excluded.repo_full_name, head_repo_id = excluded.head_repo_id, comment_id = excluded.comment_id
			WHERE preview_links.org_id = excluded.org_id`,
			t.org, l.EnvironmentID, l.InstallationID, l.RepoID, l.RepoFullName, l.HeadRepoID, l.CommentID, l.ConnectionID)
		return mapErr(err, "preview link")
	})
}

func (s *systemStore) ClaimWebhookDelivery(ctx context.Context, deliveryID, bodySHA256 string, now, staleBefore time.Time) (bool, error) {
	fresh, inProgress := false, false
	err := s.d.atomic(ctx, func(t *DB) error {
		if _, err := t.q.ExecContext(ctx, `DELETE FROM github_deliveries WHERE at < ?`, ts(now.Add(-24*time.Hour))); err != nil {
			return err
		}
		rows, err := t.q.QueryContext(ctx, `SELECT id, state, at FROM github_deliveries WHERE id = ? OR (body_sha256 <> '' AND body_sha256 = ?)`, deliveryID, bodySHA256)
		if err != nil {
			return err
		}
		var stale []string
		blocked := false
		for rows.Next() {
			var id, state string
			var at int64
			if err := rows.Scan(&id, &state, &at); err != nil {
				rows.Close()
				return err
			}
			if state == "processing" {
				if fromTS(at).Before(staleBefore) {
					stale = append(stale, id) // its processing died with a panel restart
					continue
				}
				inProgress = true
			}
			blocked = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if blocked {
			return nil
		}
		for _, id := range stale {
			if _, err := t.q.ExecContext(ctx, `DELETE FROM github_deliveries WHERE id = ?`, id); err != nil {
				return err
			}
		}
		if _, err := t.q.ExecContext(ctx, `INSERT INTO github_deliveries(id, at, body_sha256, state) VALUES (?, ?, ?, 'processing')`, deliveryID, ts(now), bodySHA256); err != nil {
			return mapErr(err, "delivery")
		}
		fresh = true
		return nil
	})
	if err == nil && inProgress {
		return false, store.ErrDeliveryInProgress
	}
	return fresh, err
}

func (s *systemStore) FinishWebhookDelivery(ctx context.Context, deliveryID string, ok bool, now time.Time) error {
	if !ok {
		_, err := s.d.q.ExecContext(ctx, `DELETE FROM github_deliveries WHERE id = ? AND state = 'processing'`, deliveryID)
		return err
	}
	_, err := s.d.q.ExecContext(ctx, `UPDATE github_deliveries SET state = 'done', at = ? WHERE id = ?`, ts(now), deliveryID)
	return err
}

func (s *orgStore) PushHead(ctx context.Context, repo core.RepoRef, branch string) (*store.PushHead, error) {
	h := store.PushHead{OrgID: s.org, ConnectionID: repo.Connection, RepoID: repo.ID, Branch: branch}
	var at int64
	err := s.d.q.QueryRowContext(ctx, `SELECT sha, pushed_at FROM git_push_heads WHERE org_id = ? AND connection_id = ? AND repo_id = ? AND branch = ?`, s.org, repo.Connection, repo.ID, branch).Scan(&h.SHA, &at)
	if err != nil {
		return nil, mapErr(err, "push head")
	}
	h.PushedAt = fromTS(at)
	return &h, nil
}

func (s *orgStore) SetPushHead(ctx context.Context, h *store.PushHead) error {
	h.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO git_push_heads(org_id, connection_id, repo_id, branch, sha, pushed_at) VALUES (?,?,?,?,?,?)
			ON CONFLICT(org_id, connection_id, repo_id, branch) DO UPDATE SET sha = excluded.sha, pushed_at = excluded.pushed_at
			WHERE excluded.pushed_at >= git_push_heads.pushed_at`, t.org, h.ConnectionID, h.RepoID, h.Branch, h.SHA, ts(h.PushedAt))
		return mapErr(err, "push head")
	})
}

func (s *systemStore) PreviewEnvironments(ctx context.Context) ([]core.Environment, error) {
	o := &orgStore{d: s.d}
	return o.queryEnvs(ctx, `SELECT `+envCols+` FROM environments WHERE kind = 'preview' AND capability_scope = 0 AND status <> 'deleted' ORDER BY org_id, created_at, id`)
}
