package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const configDocCols = `org_id, project_id, environment_id, version, digest, document, updated_at, updated_by`

func scanConfigDoc(s scanner) (*store.ConfigDocument, error) {
	var d store.ConfigDocument
	var at int64
	if err := s.Scan(&d.OrgID, &d.ProjectID, &d.EnvironmentID, &d.Version, &d.Digest, &d.Document, &at, &d.UpdatedBy); err != nil {
		return nil, err
	}
	d.UpdatedAt = fromTS(at)
	return &d, nil
}

func (s *orgStore) ConfigDocument(ctx context.Context, environmentID string) (*store.ConfigDocument, error) {
	d, err := scanConfigDoc(s.d.q.QueryRowContext(ctx, `SELECT `+configDocCols+` FROM config_documents
		WHERE org_id = ? AND environment_id = ?`, s.org, environmentID))
	return d, mapErr(err, "config document")
}

func (s *orgStore) PutConfigDocument(ctx context.Context, environmentID string, w store.ConfigWrite) (*store.ConfigDocument, error) {
	if len(w.Document) == 0 || w.Digest == "" {
		return nil, fmt.Errorf("config document: empty write: %w", core.ErrInvalid)
	}
	var out *store.ConfigDocument
	err := s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, environmentID)
		if err != nil {
			return err
		}
		cur, err := t.ConfigDocument(ctx, environmentID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		var curVersion int64
		if cur != nil {
			curVersion = cur.Version
		}
		switch {
		case w.BaseVersion == -1 && cur != nil:
			out = cur // a snapshot never replaces a document
			return nil
		case w.BaseVersion >= 0 && w.BaseVersion != curVersion:
			return fmt.Errorf("config document is at version %d, not %d: %w", curVersion, w.BaseVersion, core.ErrConflict)
		}
		if cur != nil && cur.Digest == w.Digest && bytes.Equal(cur.Document, w.Document) {
			out = cur
			return nil
		}
		if w.MaxOrgBytes > 0 {
			var others int64
			if err := t.d.q.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM config_documents WHERE org_id = ? AND environment_id <> ?`,
				t.org, environmentID).Scan(&others); err != nil {
				return mapErr(err, "config document")
			}
			if others+int64(len(w.Document)) > w.MaxOrgBytes {
				return fmt.Errorf("the org's config documents would take %d bytes; the limit is %d: %w",
					others+int64(len(w.Document)), w.MaxOrgBytes, core.ErrQuotaExceeded)
			}
		}
		at := w.At
		if at.IsZero() {
			at = now()
		}
		action := w.Action
		if action == "" {
			action = "update"
		}
		v := curVersion + 1
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO config_documents(`+configDocCols+`, size) VALUES (?,?,?,?,?,?,?,?,?)
			ON CONFLICT(environment_id) DO UPDATE SET version = excluded.version, digest = excluded.digest, document = excluded.document,
			size = excluded.size, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			t.org, env.ProjectID, environmentID, v, w.Digest, w.Document, ts(at), w.By, len(w.Document)); err != nil {
			return mapErr(err, "config document")
		}
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO config_versions(environment_id, org_id, version, digest, document, size, action,
			source_version, created_at, created_by) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			environmentID, t.org, v, w.Digest, w.Document, len(w.Document), action, w.SourceVersion, ts(at), w.By); err != nil {
			return mapErr(err, "config version")
		}
		if w.Keep > 0 {
			if _, err := t.d.q.ExecContext(ctx, `DELETE FROM config_versions WHERE org_id = ? AND environment_id = ? AND version <= ?`,
				t.org, environmentID, v-int64(w.Keep)); err != nil {
				return mapErr(err, "config version")
			}
		}
		out = &store.ConfigDocument{OrgID: t.org, ProjectID: env.ProjectID, EnvironmentID: environmentID, Version: v,
			Digest: w.Digest, Document: w.Document, UpdatedAt: fromTS(ts(at)), UpdatedBy: w.By}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const configVersionCols = `org_id, environment_id, version, digest, size, action, source_version, created_at, created_by`

func scanConfigVersion(s scanner, doc bool) (*store.ConfigVersion, error) {
	var v store.ConfigVersion
	var at int64
	dest := []any{&v.OrgID, &v.EnvironmentID, &v.Version, &v.Digest, &v.Size, &v.Action, &v.SourceVersion, &at, &v.CreatedBy}
	if doc {
		dest = append(dest, &v.Document)
	}
	if err := s.Scan(dest...); err != nil {
		return nil, err
	}
	v.CreatedAt = fromTS(at)
	return &v, nil
}

func (s *orgStore) ConfigVersions(ctx context.Context, environmentID string, before int64, limit int) ([]store.ConfigVersion, error) {
	if limit <= 0 {
		limit = 20
	}
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+configVersionCols+` FROM config_versions
		WHERE org_id = ? AND environment_id = ? AND version < ? ORDER BY version DESC LIMIT ?`, s.org, environmentID, before, limit)
	if err != nil {
		return nil, mapErr(err, "config versions")
	}
	defer rows.Close()
	var out []store.ConfigVersion
	for rows.Next() {
		v, err := scanConfigVersion(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *orgStore) ConfigVersion(ctx context.Context, environmentID string, version int64) (*store.ConfigVersion, error) {
	v, err := scanConfigVersion(s.d.q.QueryRowContext(ctx, `SELECT `+configVersionCols+`, document FROM config_versions
		WHERE org_id = ? AND environment_id = ? AND version = ?`, s.org, environmentID, version), true)
	return v, mapErr(err, "config version")
}

func (s *orgStore) DeleteConfig(ctx context.Context, environmentID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Environment(ctx, environmentID); err != nil {
			return err
		}
		for _, table := range []string{"config_documents", "config_versions", "config_tokens"} {
			if _, err := t.d.q.ExecContext(ctx, `DELETE FROM `+table+` WHERE org_id = ? AND environment_id = ?`, t.org, environmentID); err != nil {
				return mapErr(err, table)
			}
		}
		return nil
	})
}

func (s *orgStore) ConfigBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.d.q.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM config_documents WHERE org_id = ?`, s.org).Scan(&n)
	return n, mapErr(err, "config documents")
}

const configTokenCols = `org_id, project_id, environment_id, token_hash, token_cipher, token_nonce, created_at, prev_hash, prev_valid_until`

func scanConfigToken(s scanner) (*store.ConfigToken, error) {
	var t store.ConfigToken
	var created, until int64
	if err := s.Scan(&t.OrgID, &t.ProjectID, &t.EnvironmentID, &t.Hash, &t.Cipher, &t.Nonce, &created, &t.PrevHash, &until); err != nil {
		return nil, err
	}
	t.CreatedAt, t.PrevValidUntil = fromTS(created), fromTS(until)
	return &t, nil
}

func (s *orgStore) ConfigToken(ctx context.Context, environmentID string) (*store.ConfigToken, error) {
	t, err := scanConfigToken(s.d.q.QueryRowContext(ctx, `SELECT `+configTokenCols+` FROM config_tokens WHERE org_id = ? AND environment_id = ?`,
		s.org, environmentID))
	return t, mapErr(err, "config token")
}

func (s *orgStore) ConfigTokens(ctx context.Context, projectID string) ([]store.ConfigToken, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+configTokenCols+` FROM config_tokens WHERE org_id = ? AND project_id = ? ORDER BY environment_id`,
		s.org, projectID)
	if err != nil {
		return nil, mapErr(err, "config tokens")
	}
	defer rows.Close()
	var out []store.ConfigToken
	for rows.Next() {
		t, err := scanConfigToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *orgStore) CreateConfigToken(ctx context.Context, tok *store.ConfigToken) (*store.ConfigToken, error) {
	if len(tok.Hash) == 0 || len(tok.Cipher) == 0 {
		return nil, fmt.Errorf("config token: %w", core.ErrInvalid)
	}
	var out *store.ConfigToken
	err := s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, tok.EnvironmentID)
		if err != nil {
			return err
		}
		created := tok.CreatedAt
		if created.IsZero() {
			created = now()
		}
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO config_tokens(`+configTokenCols+`) VALUES (?,?,?,?,?,?,?,NULL,0)
			ON CONFLICT(environment_id) DO NOTHING`,
			t.org, env.ProjectID, env.ID, tok.Hash, tok.Cipher, tok.Nonce, ts(created)); err != nil {
			return mapErr(err, "config token")
		}
		out, err = t.ConfigToken(ctx, env.ID)
		return err
	})
	return out, err
}

func (s *orgStore) RotateConfigToken(ctx context.Context, tok *store.ConfigToken, prevValidUntil time.Time) error {
	if len(tok.Hash) == 0 || len(tok.Cipher) == 0 {
		return fmt.Errorf("config token: %w", core.ErrInvalid)
	}
	created := tok.CreatedAt
	if created.IsZero() {
		created = now()
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE config_tokens SET prev_hash = token_hash, prev_valid_until = ?, token_hash = ?,
		token_cipher = ?, token_nonce = ?, created_at = ? WHERE org_id = ? AND environment_id = ?`,
		ts(prevValidUntil), tok.Hash, tok.Cipher, tok.Nonce, ts(created), s.org, tok.EnvironmentID)
	return affected(res, err, "config token")
}

func (s *systemStore) ConfigTokenByHash(ctx context.Context, hash []byte, at time.Time) (*store.ConfigToken, error) {
	if len(hash) == 0 {
		return nil, fmt.Errorf("config token: %w", core.ErrNotFound)
	}
	t, err := scanConfigToken(s.d.q.QueryRowContext(ctx, `SELECT `+configTokenCols+` FROM config_tokens
		WHERE token_hash = ? OR (prev_hash = ? AND prev_valid_until > ?) LIMIT 1`, hash, hash, ts(at)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("config token: %w", core.ErrNotFound)
	}
	return t, mapErr(err, "config token")
}
