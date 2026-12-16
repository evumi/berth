package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ---- Project feature flags (org-scoped) ----

const flagDocCols = `org_id, project_id, environment_id, version, digest, document, updated_at, updated_by`

func scanFlagDoc(s scanner) (*store.FlagDocument, error) {
	var d store.FlagDocument
	var at int64
	if err := s.Scan(&d.OrgID, &d.ProjectID, &d.EnvironmentID, &d.Version, &d.Digest, &d.Document, &at, &d.UpdatedBy); err != nil {
		return nil, err
	}
	d.UpdatedAt = fromTS(at)
	return &d, nil
}

func (s *orgStore) FlagDocument(ctx context.Context, environmentID string) (*store.FlagDocument, error) {
	d, err := scanFlagDoc(s.d.q.QueryRowContext(ctx, `SELECT `+flagDocCols+` FROM flag_documents
		WHERE org_id = ? AND environment_id = ?`, s.org, environmentID))
	return d, mapErr(err, "flag document")
}

func (s *orgStore) PutFlagDocument(ctx context.Context, environmentID string, w store.FlagWrite) (*store.FlagDocument, error) {
	if len(w.Document) == 0 || w.Digest == "" {
		return nil, fmt.Errorf("flag document: empty write: %w", core.ErrInvalid)
	}
	var out *store.FlagDocument
	err := s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, environmentID)
		if err != nil {
			return err
		}
		cur, err := t.FlagDocument(ctx, environmentID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		var curVersion int64
		if cur != nil {
			curVersion = cur.Version
		}
		switch {
		case w.BaseVersion == -1 && cur != nil:
			out = cur // a preview snapshot never replaces an existing flag document
			return nil
		case w.BaseVersion >= 0 && w.BaseVersion != curVersion:
			return fmt.Errorf("flag document is at version %d, not %d: %w", curVersion, w.BaseVersion, core.ErrConflict)
		}
		if cur != nil && cur.Digest == w.Digest && bytes.Equal(cur.Document, w.Document) {
			out = cur
			return nil
		}
		if w.MaxOrgBytes > 0 {
			var others int64
			if err := t.d.q.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM flag_documents WHERE org_id = ? AND environment_id <> ?`,
				t.org, environmentID).Scan(&others); err != nil {
				return mapErr(err, "flag document")
			}
			if others+int64(len(w.Document)) > w.MaxOrgBytes {
				return fmt.Errorf("the org's feature flag documents would take %d bytes; the limit is %d: %w",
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
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO flag_documents(`+flagDocCols+`, size) VALUES (?,?,?,?,?,?,?,?,?)
			ON CONFLICT(environment_id) DO UPDATE SET version = excluded.version, digest = excluded.digest, document = excluded.document,
			size = excluded.size, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			t.org, env.ProjectID, environmentID, v, w.Digest, w.Document, ts(at), w.By, len(w.Document)); err != nil {
			return mapErr(err, "flag document")
		}
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO flag_versions(environment_id, org_id, version, digest, document, size, action,
			source_version, created_at, created_by) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			environmentID, t.org, v, w.Digest, w.Document, len(w.Document), action, w.SourceVersion, ts(at), w.By); err != nil {
			return mapErr(err, "flag version")
		}
		if w.Keep > 0 {
			if _, err := t.d.q.ExecContext(ctx, `DELETE FROM flag_versions WHERE org_id = ? AND environment_id = ? AND version <= ?`,
				t.org, environmentID, v-int64(w.Keep)); err != nil {
				return mapErr(err, "flag version")
			}
		}
		out = &store.FlagDocument{OrgID: t.org, ProjectID: env.ProjectID, EnvironmentID: environmentID, Version: v,
			Digest: w.Digest, Document: w.Document, UpdatedAt: fromTS(ts(at)), UpdatedBy: w.By}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const flagVersionCols = `org_id, environment_id, version, digest, size, action, source_version, created_at, created_by`

func scanFlagVersion(s scanner, doc bool) (*store.FlagVersion, error) {
	var v store.FlagVersion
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

func (s *orgStore) FlagVersions(ctx context.Context, environmentID string, before int64, limit int) ([]store.FlagVersion, error) {
	if limit <= 0 {
		limit = 20
	}
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+flagVersionCols+` FROM flag_versions
		WHERE org_id = ? AND environment_id = ? AND version < ? ORDER BY version DESC LIMIT ?`, s.org, environmentID, before, limit)
	if err != nil {
		return nil, mapErr(err, "flag versions")
	}
	defer rows.Close()
	var out []store.FlagVersion
	for rows.Next() {
		v, err := scanFlagVersion(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *orgStore) FlagVersion(ctx context.Context, environmentID string, version int64) (*store.FlagVersion, error) {
	v, err := scanFlagVersion(s.d.q.QueryRowContext(ctx, `SELECT `+flagVersionCols+`, document FROM flag_versions
		WHERE org_id = ? AND environment_id = ? AND version = ?`, s.org, environmentID, version), true)
	return v, mapErr(err, "flag version")
}

func (s *orgStore) DeleteFlags(ctx context.Context, environmentID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Environment(ctx, environmentID); err != nil {
			return err
		}
		for _, table := range []string{"flag_documents", "flag_versions"} {
			if _, err := t.d.q.ExecContext(ctx, `DELETE FROM `+table+` WHERE org_id = ? AND environment_id = ?`, t.org, environmentID); err != nil {
				return mapErr(err, table)
			}
		}
		return nil
	})
}

func (s *orgStore) FlagBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.d.q.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM flag_documents WHERE org_id = ?`, s.org).Scan(&n)
	return n, mapErr(err, "flag documents")
}

func (s *orgStore) OrgFeatureFlags(ctx context.Context) ([]store.OrgFeatureFlag, error) {
	return queryOrgFeatureFlags(ctx, s.d.q, s.org)
}

func queryOrgFeatureFlags(ctx context.Context, q querier, orgID string) ([]store.OrgFeatureFlag, error) {
	rows, err := q.QueryContext(ctx, `SELECT org_id, flag_key, variant, updated_at, updated_by
		FROM org_feature_flags WHERE org_id = ? ORDER BY flag_key ASC`, orgID)
	if err != nil {
		return nil, mapErr(err, "org feature flags")
	}
	defer rows.Close()
	var out []store.OrgFeatureFlag
	for rows.Next() {
		var f store.OrgFeatureFlag
		var at int64
		if err := rows.Scan(&f.OrgID, &f.Key, &f.Variant, &at, &f.UpdatedBy); err != nil {
			return nil, err
		}
		f.UpdatedAt = fromTS(at)
		out = append(out, f)
	}
	return out, rows.Err()
}

// ---- Platform feature flags (system-scoped) ----

const platformFlagCols = `flag_key, name, description, status, percentage_bps, variants_json, payloads_json,
	salt, allow_internal, internal_access, internal_variant, holdout_required, rules_json, updated_at, updated_by`

func scanPlatformFlag(s scanner) (*store.PlatformFeatureFlag, error) {
	var f store.PlatformFeatureFlag
	var allowInt, intAcc, holdout int
	var at int64
	if err := s.Scan(&f.Key, &f.Name, &f.Description, &f.Status, &f.PercentageBps,
		&f.VariantsJSON, &f.PayloadsJSON, &f.Salt, &allowInt, &intAcc, &f.InternalVariant,
		&holdout, &f.RulesJSON, &at, &f.UpdatedBy); err != nil {
		return nil, err
	}
	f.AllowInternal = allowInt != 0
	f.InternalAccess = intAcc != 0
	f.HoldoutRequired = holdout != 0
	f.UpdatedAt = fromTS(at)
	return &f, nil
}

func (s *systemStore) PlatformFeatureFlags(ctx context.Context) ([]store.PlatformFeatureFlag, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+platformFlagCols+` FROM platform_feature_flags ORDER BY flag_key ASC`)
	if err != nil {
		return nil, mapErr(err, "platform feature flags")
	}
	defer rows.Close()
	var out []store.PlatformFeatureFlag
	for rows.Next() {
		f, err := scanPlatformFlag(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *systemStore) PlatformFeatureFlag(ctx context.Context, key string) (*store.PlatformFeatureFlag, error) {
	f, err := scanPlatformFlag(s.d.q.QueryRowContext(ctx, `SELECT `+platformFlagCols+` FROM platform_feature_flags WHERE flag_key = ?`, key))
	return f, mapErr(err, "platform feature flag")
}

func (s *systemStore) PutPlatformFeatureFlag(ctx context.Context, f *store.PlatformFeatureFlag) error {
	if strings.TrimSpace(f.Key) == "" {
		return fmt.Errorf("platform feature flag: empty key: %w", core.ErrInvalid)
	}
	at := f.UpdatedAt
	if at.IsZero() {
		at = now()
	}
	vJSON := f.VariantsJSON
	if vJSON == "" {
		vJSON = "{}"
	}
	pJSON := f.PayloadsJSON
	if pJSON == "" {
		pJSON = "{}"
	}
	rJSON := f.RulesJSON
	if rJSON == "" {
		rJSON = "[]"
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO platform_feature_flags(`+platformFlagCols+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(flag_key) DO UPDATE SET
			name = excluded.name,
			description = excluded.description,
			status = excluded.status,
			percentage_bps = excluded.percentage_bps,
			variants_json = excluded.variants_json,
			payloads_json = excluded.payloads_json,
			salt = excluded.salt,
			allow_internal = excluded.allow_internal,
			internal_access = excluded.internal_access,
			internal_variant = excluded.internal_variant,
			holdout_required = excluded.holdout_required,
			rules_json = excluded.rules_json,
			updated_at = excluded.updated_at,
			updated_by = excluded.updated_by`,
		f.Key, f.Name, f.Description, f.Status, f.PercentageBps, vJSON, pJSON,
		f.Salt, b2i(f.AllowInternal), b2i(f.InternalAccess), f.InternalVariant,
		b2i(f.HoldoutRequired), rJSON, ts(at), f.UpdatedBy)
	if err != nil {
		return mapErr(err, "platform feature flag")
	}
	f.UpdatedAt = fromTS(ts(at))
	return nil
}

func (s *systemStore) DeletePlatformFeatureFlag(ctx context.Context, key string) error {
	return s.d.Tx(ctx, func(st store.Store) error {
		tx := st.(*DB)
		res, err := tx.q.ExecContext(ctx, `DELETE FROM platform_feature_flags WHERE flag_key = ?`, key)
		if err != nil {
			return mapErr(err, "platform feature flag")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("platform feature flag: %w", core.ErrNotFound)
		}
		// Clean up org assignments atomically so deleting a disabled flag never resurrects it
		// as an unmanaged custom slug.
		if _, err := tx.q.ExecContext(ctx, `DELETE FROM org_feature_flags WHERE flag_key = ?`, key); err != nil {
			return mapErr(err, "org feature flags")
		}
		return nil
	})
}

func (s *systemStore) CountOrgFeatureFlags(ctx context.Context) (map[string]int, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT flag_key, COUNT(*) FROM org_feature_flags GROUP BY flag_key`)
	if err != nil {
		return nil, mapErr(err, "org feature flags")
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func (s *systemStore) ListOrgFeatureFlagsByKey(ctx context.Context, key string, limit, offset int) ([]store.OrgFeatureFlagWithOrg, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT f.org_id, o.slug, o.name, f.flag_key, f.variant, f.updated_at, f.updated_by
		FROM org_feature_flags f
		JOIN orgs o ON o.id = f.org_id
		WHERE f.flag_key = ?
		ORDER BY o.name ASC, f.org_id ASC
		LIMIT ? OFFSET ?`, key, limit, offset)
	if err != nil {
		return nil, mapErr(err, "org feature flags")
	}
	defer rows.Close()
	var out []store.OrgFeatureFlagWithOrg
	for rows.Next() {
		var r store.OrgFeatureFlagWithOrg
		var at int64
		if err := rows.Scan(&r.OrgID, &r.OrgSlug, &r.OrgName, &r.Key, &r.Variant, &at, &r.UpdatedBy); err != nil {
			return nil, err
		}
		r.UpdatedAt = fromTS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *systemStore) OrgFeatureFlagsByOrg(ctx context.Context, orgID string) ([]store.OrgFeatureFlag, error) {
	var exists int
	if err := s.d.q.QueryRowContext(ctx, `SELECT 1 FROM orgs WHERE id = ?`, orgID).Scan(&exists); err != nil {
		return nil, mapErr(err, "org")
	}
	return queryOrgFeatureFlags(ctx, s.d.q, orgID)
}

func (s *systemStore) ReplaceOrgFeatureFlags(ctx context.Context, orgID string, flags []store.OrgFeatureFlag) error {
	return s.d.Tx(ctx, func(st store.Store) error {
		tx := st.(*DB)
		var exists int
		if err := tx.q.QueryRowContext(ctx, `SELECT 1 FROM orgs WHERE id = ?`, orgID).Scan(&exists); err != nil {
			return mapErr(err, "org")
		}
		if _, err := tx.q.ExecContext(ctx, `DELETE FROM org_feature_flags WHERE org_id = ?`, orgID); err != nil {
			return mapErr(err, "org feature flags")
		}
		for _, f := range flags {
			k := strings.TrimSpace(f.Key)
			if k == "" {
				continue
			}
			v := strings.TrimSpace(f.Variant)
			if v == "" {
				v = "treatment"
			}
			at := f.UpdatedAt
			if at.IsZero() {
				at = now()
			}
			if _, err := tx.q.ExecContext(ctx, `INSERT INTO org_feature_flags(org_id, flag_key, variant, updated_at, updated_by)
				VALUES (?,?,?,?,?)
				ON CONFLICT(org_id, flag_key) DO UPDATE SET variant = excluded.variant, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
				orgID, k, v, ts(at), f.UpdatedBy); err != nil {
				return mapErr(err, "org feature flag")
			}
		}
		return nil
	})
}

func (s *systemStore) SetOrgFeatureFlag(ctx context.Context, f store.OrgFeatureFlag) error {
	orgID := strings.TrimSpace(f.OrgID)
	key := strings.TrimSpace(f.Key)
	if orgID == "" || key == "" {
		return fmt.Errorf("org feature flag: org_id and key required: %w", core.ErrInvalid)
	}
	v := strings.TrimSpace(f.Variant)
	if v == "" {
		v = "treatment"
	}
	at := f.UpdatedAt
	if at.IsZero() {
		at = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO org_feature_flags(org_id, flag_key, variant, updated_at, updated_by)
		VALUES (?,?,?,?,?)
		ON CONFLICT(org_id, flag_key) DO UPDATE SET variant = excluded.variant, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
		orgID, key, v, ts(at), f.UpdatedBy)
	return mapErr(err, "org feature flag")
}

func (s *systemStore) DeleteOrgFeatureFlag(ctx context.Context, orgID, key string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM org_feature_flags WHERE org_id = ? AND flag_key = ?`, orgID, key)
	return mapErr(err, "org feature flag")
}
