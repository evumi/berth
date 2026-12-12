package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (s *orgStore) SetDeploymentStaticBundle(ctx context.Context, id, bundleID, sha256 string, sizeBytes int64, fileCount int, backend core.StaticStorageBackend, storageKey, rulesJSON string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE deployments
		SET static_bundle_id = ?, static_bundle_sha256 = ?, static_bundle_size = ?, static_file_count = ?, static_storage_backend = ?, static_storage_key = ?, static_rules_json = ?
		WHERE org_id = ? AND id = ?`,
		bundleID, sha256, sizeBytes, fileCount, string(backend), storageKey, rulesJSON, s.org, id)
	return affected(res, err, "deployment")
}

func (s *orgStore) PutStaticBundle(ctx context.Context, b *core.StaticBundle) error {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = now()
	}
	b.OrgID = s.org
	metaCipher, metaNonce := b.StorageMetaCipher, b.StorageMetaNonce
	if metaCipher == nil {
		metaCipher = []byte{}
	}
	if metaNonce == nil {
		metaNonce = []byte{}
	}
	return s.tx(ctx, func(t *orgStore) error {
		dep, err := t.Deployment(ctx, b.DeploymentID)
		if err != nil {
			return err
		}
		if b.ServiceID != dep.ServiceID || b.EnvironmentID != dep.EnvironmentID {
			return fmt.Errorf("static bundle deployment mismatch: %w", core.ErrInvalid)
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO static_bundles(deployment_id, org_id, service_id, environment_id, sha256, size_bytes, file_count, backend, storage_key, storage_meta_cipher, storage_meta_nonce, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(deployment_id) DO UPDATE SET
				sha256 = excluded.sha256, size_bytes = excluded.size_bytes, file_count = excluded.file_count,
				backend = excluded.backend, storage_key = excluded.storage_key,
				storage_meta_cipher = excluded.storage_meta_cipher, storage_meta_nonce = excluded.storage_meta_nonce,
				created_at = excluded.created_at`,
			b.DeploymentID, t.org, b.ServiceID, b.EnvironmentID, b.SHA256, b.SizeBytes, b.FileCount, string(b.Backend), b.StorageKey, metaCipher, metaNonce, ts(b.CreatedAt))
		return mapErr(err, "static bundle")
	})
}

func scanStaticBundle(s scanner) (*core.StaticBundle, error) {
	var b core.StaticBundle
	var backend string
	var created int64
	if err := s.Scan(&b.DeploymentID, &b.OrgID, &b.ServiceID, &b.EnvironmentID, &b.SHA256, &b.SizeBytes, &b.FileCount, &backend, &b.StorageKey, &b.StorageMetaCipher, &b.StorageMetaNonce, &created); err != nil {
		return nil, err
	}
	b.Backend = core.StaticStorageBackend(backend)
	b.CreatedAt = fromTS(created)
	return &b, nil
}

const staticBundleCols = `deployment_id, org_id, service_id, environment_id, sha256, size_bytes, file_count, backend, storage_key, storage_meta_cipher, storage_meta_nonce, created_at`

func (s *orgStore) StaticBundle(ctx context.Context, deploymentID string) (*core.StaticBundle, error) {
	b, err := scanStaticBundle(s.d.q.QueryRowContext(ctx, `SELECT `+staticBundleCols+` FROM static_bundles WHERE org_id = ? AND deployment_id = ?`, s.org, deploymentID))
	return b, mapErr(err, "static bundle")
}

func (s *orgStore) StaticBundles(ctx context.Context, serviceID, environmentID string) ([]core.StaticBundle, error) {
	q := `SELECT ` + staticBundleCols + ` FROM static_bundles WHERE org_id = ?`
	args := []any{s.org}
	if serviceID != "" {
		q += ` AND service_id = ?`
		args = append(args, serviceID)
	}
	if environmentID != "" {
		q += ` AND environment_id = ?`
		args = append(args, environmentID)
	}
	q += ` ORDER BY created_at DESC, deployment_id DESC`
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.StaticBundle
	for rows.Next() {
		b, err := scanStaticBundle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteStaticBundle(ctx context.Context, deploymentID string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM static_bundles WHERE org_id = ? AND deployment_id = ?`, s.org, deploymentID)
	return err
}

func (s *orgStore) OrgStaticBytes(ctx context.Context) (int64, error) {
	var total int64
	err := s.d.q.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM static_bundles WHERE org_id = ?`, s.org).Scan(&total)
	return total, err
}

func (s *orgStore) OrgStaticStorage(ctx context.Context) (*core.StaticStorageConfig, error) {
	var c core.StaticStorageConfig
	var backend string
	var updated int64
	err := s.d.q.QueryRowContext(ctx, `SELECT backend, project_id, bucket, endpoint, region, prefix, access_key, secret_cipher, secret_nonce, secret_last4, retain_count, updated_by, updated_at
		FROM static_storage_configs WHERE org_id = ?`, s.org).
		Scan(&backend, &c.ProjectID, &c.Bucket, &c.Endpoint, &c.Region, &c.Prefix, &c.AccessKey, &c.SecretCipher, &c.SecretNonce, &c.SecretLast4, &c.RetainCount, &c.UpdatedBy, &updated)
	if err != nil {
		return nil, mapErr(err, "static storage config")
	}
	c.Backend = core.StaticStorageBackend(backend)
	c.UpdatedAt = fromTS(updated)
	return &c, nil
}

func (s *orgStore) PutOrgStaticStorage(ctx context.Context, c *core.StaticStorageConfig) error {
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now()
	}
	cipher, nonce := c.SecretCipher, c.SecretNonce
	if cipher == nil {
		cipher = []byte{}
	}
	if nonce == nil {
		nonce = []byte{}
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO static_storage_configs(org_id, backend, project_id, bucket, endpoint, region, prefix, access_key, secret_cipher, secret_nonce, secret_last4, retain_count, updated_by, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id) DO UPDATE SET
				backend = excluded.backend, project_id = excluded.project_id, bucket = excluded.bucket,
				endpoint = excluded.endpoint, region = excluded.region, prefix = excluded.prefix,
				access_key = excluded.access_key, secret_cipher = excluded.secret_cipher, secret_nonce = excluded.secret_nonce,
				secret_last4 = excluded.secret_last4, retain_count = excluded.retain_count, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			t.org, string(c.Backend), c.ProjectID, c.Bucket, c.Endpoint, c.Region, c.Prefix, c.AccessKey, cipher, nonce, c.SecretLast4, c.RetainCount, c.UpdatedBy, ts(c.UpdatedAt))
		return mapErr(err, "static storage config")
	})
}

func (s *orgStore) DeleteOrgStaticStorage(ctx context.Context) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM static_storage_configs WHERE org_id = ?`, s.org)
	return err
}

// ---- SystemStore methods for routing & ingress bundle recovery ----

func (s *systemStore) AllLiveStaticDeployments(ctx context.Context) ([]core.LiveStaticDeployment, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT d.org_id, d.service_id, d.environment_id, d.id, d.static_bundle_id, d.static_bundle_sha256, d.static_bundle_size, d.static_file_count, d.static_rules_json, sv.static_config
		FROM deployments d
		JOIN services sv ON sv.id = d.service_id AND sv.org_id = d.org_id
		WHERE d.status = 'live' AND sv.kind = 'static' AND sv.deleting_at = 0 AND sv.paused_at = 0 AND d.static_bundle_sha256 <> ''
		ORDER BY d.org_id, d.service_id, d.environment_id, d.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.LiveStaticDeployment
	for rows.Next() {
		var l core.LiveStaticDeployment
		var staticCfg string
		if err := rows.Scan(&l.OrgID, &l.ServiceID, &l.EnvironmentID, &l.DeploymentID, &l.BundleID, &l.SHA256, &l.SizeBytes, &l.FileCount, &l.RulesJSON, &staticCfg); err != nil {
			return nil, err
		}
		if l.BundleID == "" {
			l.BundleID = l.DeploymentID
		}
		if staticCfg != "" {
			var sc core.StaticConfig
			if err := json.Unmarshal([]byte(staticCfg), &sc); err != nil {
				return nil, fmt.Errorf("service %s static_config: %w", l.ServiceID, err)
			}
			sc.Defaults()
			l.Static = &sc
		} else {
			l.Static = core.DefaultStaticConfig()
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *systemStore) StaticBundleByID(ctx context.Context, bundleID string) (*core.StaticBundle, error) {
	b, err := scanStaticBundle(s.d.q.QueryRowContext(ctx, `SELECT `+staticBundleCols+` FROM static_bundles WHERE deployment_id = ?`, bundleID))
	return b, mapErr(err, "static bundle")
}

func (s *systemStore) AllStaticBundleIDs(ctx context.Context) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT deployment_id FROM static_bundles ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStrings(rows)
}

// Only a changed deadline should re-arm expiry on a settings update.
func staticDeadline(v *core.Service) any {
	if v.Kind != core.ServiceKindStatic || v.Static == nil || v.Static.ExpiresAt == nil {
		return nil
	}
	return ts(*v.Static.ExpiresAt)
}

func (s *orgStore) ExpiredStaticServices(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, static_config FROM services
 WHERE org_id = ? AND kind = 'static' AND static_expired_at IS NULL AND deleting_at = 0
 AND static_config LIKE '%"expires_at"%'`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var cfg struct {
			ExpiresAt *time.Time `json:"expires_at"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("read static expiry: %w", err)
		}
		if cfg.ExpiresAt != nil && !cfg.ExpiresAt.After(now) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func (s *orgStore) MarkStaticExpired(ctx context.Context, id string, deadline time.Time) (bool, error) {
	res, err := s.d.q.ExecContext(ctx, `UPDATE services SET static_expired_at = ?
 WHERE org_id = ? AND id = ? AND kind = 'static' AND paused_at <> 0
 AND deleting_at = 0 AND static_expired_at IS NULL`, ts(deadline), s.org, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		_, err = s.Service(ctx, id) // already processed, or not this org's
	}
	return n > 0, err
}
