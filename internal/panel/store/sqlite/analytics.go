package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	analyticsProviderCols   = `id, org_id, kind, app_url, instance_id, name, project_id, service_id, client_id, client_auth, client_secret_ct, client_secret_nonce, metadata_json, status, enrolled_at, last_seen_at`
	analyticsConnectionCols = `id, org_id, provider_id, grant_id, team_id, team_name, scopes, site_cache_json, refresh_ct, refresh_nonce, access_ct, access_nonce, access_expires_at, status, problem_code, granted_by, created_at, refreshed_at`
	analyticsBindingCols    = `id, org_id, service_id, environment_id, connection_id, site_id, site_domain, site_timezone, collection_mode, collection_state, collection_problem, created_by, updated_at`
	analyticsDiscoveryCols  = `org_id, service_id, environment_id, candidates_json, checked_at, problem_code`
)

func scanAnalyticsProvider(s scanner) (*core.AnalyticsProvider, error) {
	var p core.AnalyticsProvider
	var enrolled, seen int64
	if err := s.Scan(&p.ID, &p.OrgID, &p.Kind, &p.AppURL, &p.InstanceID, &p.Name, &p.ProjectID, &p.ServiceID, &p.ClientID, &p.ClientAuth,
		&p.ClientSecretCipher, &p.ClientSecretNonce, &p.MetadataJSON, &p.Status, &enrolled, &seen); err != nil {
		return nil, err
	}
	p.EnrolledAt, p.LastSeenAt = fromTS(enrolled), fromTS(seen)
	return &p, nil
}

func scanAnalyticsConnection(s scanner) (*core.AnalyticsConnection, error) {
	var c core.AnalyticsConnection
	var expires, created, refreshed int64
	if err := s.Scan(&c.ID, &c.OrgID, &c.ProviderID, &c.GrantID, &c.TeamID, &c.TeamName, &c.Scopes, &c.SiteCacheJSON,
		&c.RefreshCipher, &c.RefreshNonce, &c.AccessCipher, &c.AccessNonce, &expires, &c.Status, &c.ProblemCode, &c.GrantedBy,
		&created, &refreshed); err != nil {
		return nil, err
	}
	c.AccessExpiresAt, c.CreatedAt, c.RefreshedAt = fromTS(expires), fromTS(created), fromTS(refreshed)
	return &c, nil
}

func scanAnalyticsBinding(s scanner) (*core.AnalyticsBinding, error) {
	var b core.AnalyticsBinding
	var updated int64
	if err := s.Scan(&b.ID, &b.OrgID, &b.ServiceID, &b.EnvironmentID, &b.ConnectionID, &b.SiteID, &b.SiteDomain, &b.SiteTimezone,
		&b.CollectionMode, &b.CollectionState, &b.CollectionProblem, &b.CreatedBy, &updated); err != nil {
		return nil, err
	}
	b.UpdatedAt = fromTS(updated)
	return &b, nil
}

func scanAnalyticsDiscovery(s scanner) (*core.AnalyticsDiscovery, error) {
	var d core.AnalyticsDiscovery
	var checked int64
	if err := s.Scan(&d.OrgID, &d.ServiceID, &d.EnvironmentID, &d.CandidatesJSON, &checked, &d.ProblemCode); err != nil {
		return nil, err
	}
	d.CheckedAt = fromTS(checked)
	return &d, nil
}

func (s *orgStore) UpsertAnalyticsProvider(ctx context.Context, p *core.AnalyticsProvider) error {
	return s.tx(ctx, func(t *orgStore) error {
		if p.ServiceID != "" {
			svc, err := t.Service(ctx, p.ServiceID)
			if err != nil {
				return err
			}
			if svc.ProjectID != p.ProjectID {
				return core.ErrNotFound
			}
		}
		if p.ProjectID != "" {
			if _, err := t.Project(ctx, p.ProjectID); err != nil {
				return err
			}
		}
		p.OrgID = t.org
		if p.Kind == core.AnalyticsExternal {
			// Discovery is unverified: an external upsert may refresh only an external row of the
			// same origin, never take over a managed instance or one at another address.
			var kind, appURL string
			err := t.d.q.QueryRowContext(ctx, `SELECT kind, app_url FROM analytics_providers WHERE org_id = ? AND instance_id = ?`,
				t.org, p.InstanceID).Scan(&kind, &appURL)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return mapErr(err, "analytics provider")
			}
			if err == nil && (kind != core.AnalyticsExternal || appURL != p.AppURL) {
				return fmt.Errorf("analytics provider for instance %s: %w", p.InstanceID, core.ErrConflict)
			}
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO analytics_providers(`+analyticsProviderCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id, instance_id) DO UPDATE SET kind = excluded.kind, app_url = excluded.app_url, name = excluded.name,
			project_id = excluded.project_id, service_id = excluded.service_id, client_id = excluded.client_id,
			client_auth = excluded.client_auth, client_secret_ct = excluded.client_secret_ct,
			client_secret_nonce = excluded.client_secret_nonce, metadata_json = excluded.metadata_json, status = excluded.status,
			enrolled_at = excluded.enrolled_at, last_seen_at = excluded.last_seen_at`,
			p.ID, t.org, p.Kind, p.AppURL, p.InstanceID, p.Name, p.ProjectID, p.ServiceID, p.ClientID, p.ClientAuth,
			p.ClientSecretCipher, p.ClientSecretNonce, p.MetadataJSON, p.Status, ts(p.EnrolledAt), ts(p.LastSeenAt))
		if err != nil {
			return mapErr(err, "analytics provider")
		}
		return mapErr(t.d.q.QueryRowContext(ctx, `SELECT id FROM analytics_providers WHERE org_id = ? AND instance_id = ?`,
			t.org, p.InstanceID).Scan(&p.ID), "analytics provider")
	})
}

func (s *orgStore) UpdateAnalyticsProvider(ctx context.Context, p *core.AnalyticsProvider) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE analytics_providers SET kind = ?, app_url = ?, instance_id = ?, name = ?,
		project_id = ?, service_id = ?, client_id = ?, client_auth = ?, client_secret_ct = ?, client_secret_nonce = ?,
		metadata_json = ?, status = ?, enrolled_at = ?, last_seen_at = ? WHERE org_id = ? AND id = ?`,
		p.Kind, p.AppURL, p.InstanceID, p.Name, p.ProjectID, p.ServiceID, p.ClientID, p.ClientAuth,
		p.ClientSecretCipher, p.ClientSecretNonce, p.MetadataJSON, p.Status, ts(p.EnrolledAt), ts(p.LastSeenAt), s.org, p.ID)
	return affected(res, err, "analytics provider")
}

func (s *orgStore) AnalyticsProvider(ctx context.Context, id string) (*core.AnalyticsProvider, error) {
	p, err := scanAnalyticsProvider(s.d.q.QueryRowContext(ctx, `SELECT `+analyticsProviderCols+` FROM analytics_providers WHERE org_id = ? AND id = ?`, s.org, id))
	if err != nil {
		return nil, mapErr(err, "analytics provider")
	}
	return p, nil
}

func (s *orgStore) AnalyticsProviderByURL(ctx context.Context, appURL string) (*core.AnalyticsProvider, error) {
	p, err := scanAnalyticsProvider(s.d.q.QueryRowContext(ctx, `SELECT `+analyticsProviderCols+` FROM analytics_providers WHERE org_id = ? AND app_url = ?`, s.org, appURL))
	if err != nil {
		return nil, mapErr(err, "analytics provider")
	}
	return p, nil
}

func (s *orgStore) AnalyticsProviders(ctx context.Context) ([]core.AnalyticsProvider, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+analyticsProviderCols+` FROM analytics_providers WHERE org_id = ? ORDER BY kind, name, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.AnalyticsProvider{}
	for rows.Next() {
		p, err := scanAnalyticsProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// DeleteAnalyticsProvider removes the provider, its connections and the bindings that used them.
func (s *orgStore) DeleteAnalyticsProvider(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.AnalyticsProvider(ctx, id); err != nil {
			return err
		}
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM analytics_bindings WHERE org_id = ? AND connection_id IN
			(SELECT id FROM analytics_connections WHERE org_id = ? AND provider_id = ?)`, t.org, t.org, id); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM analytics_providers WHERE org_id = ? AND id = ?`, t.org, id)
		return affected(res, err, "analytics provider")
	})
}

func (s *orgStore) UpsertAnalyticsConnection(ctx context.Context, c *core.AnalyticsConnection) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.AnalyticsProvider(ctx, c.ProviderID); err != nil {
			return err
		}
		c.OrgID = t.org
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO analytics_connections(`+analyticsConnectionCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id, provider_id, grant_id) DO UPDATE SET team_id = excluded.team_id, team_name = excluded.team_name,
			scopes = excluded.scopes, site_cache_json = excluded.site_cache_json, refresh_ct = excluded.refresh_ct,
			refresh_nonce = excluded.refresh_nonce, access_ct = excluded.access_ct, access_nonce = excluded.access_nonce,
			access_expires_at = excluded.access_expires_at, status = excluded.status, problem_code = excluded.problem_code,
			granted_by = excluded.granted_by, refreshed_at = excluded.refreshed_at`,
			c.ID, t.org, c.ProviderID, c.GrantID, c.TeamID, c.TeamName, c.Scopes, c.SiteCacheJSON, c.RefreshCipher, c.RefreshNonce,
			c.AccessCipher, c.AccessNonce, ts(c.AccessExpiresAt), c.Status, c.ProblemCode, c.GrantedBy, ts(c.CreatedAt), ts(c.RefreshedAt))
		if err != nil {
			return mapErr(err, "analytics connection")
		}
		var created int64
		if err := t.d.q.QueryRowContext(ctx, `SELECT id, created_at FROM analytics_connections WHERE org_id = ? AND provider_id = ? AND grant_id = ?`,
			t.org, c.ProviderID, c.GrantID).Scan(&c.ID, &created); err != nil {
			return mapErr(err, "analytics connection")
		}
		c.CreatedAt = fromTS(created)
		return nil
	})
}

func (s *orgStore) AnalyticsConnection(ctx context.Context, id string) (*core.AnalyticsConnection, error) {
	c, err := scanAnalyticsConnection(s.d.q.QueryRowContext(ctx, `SELECT `+analyticsConnectionCols+` FROM analytics_connections WHERE org_id = ? AND id = ?`, s.org, id))
	if err != nil {
		return nil, mapErr(err, "analytics connection")
	}
	return c, nil
}

func (s *orgStore) AnalyticsConnections(ctx context.Context) ([]core.AnalyticsConnection, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+analyticsConnectionCols+` FROM analytics_connections WHERE org_id = ? ORDER BY created_at, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.AnalyticsConnection{}
	for rows.Next() {
		c, err := scanAnalyticsConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *orgStore) SetAnalyticsConnectionTokens(ctx context.Context, c *core.AnalyticsConnection) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE analytics_connections SET refresh_ct = ?, refresh_nonce = ?, access_ct = ?, access_nonce = ?,
		access_expires_at = ?, refreshed_at = ? WHERE org_id = ? AND id = ?`,
		c.RefreshCipher, c.RefreshNonce, c.AccessCipher, c.AccessNonce, ts(c.AccessExpiresAt), ts(c.RefreshedAt), s.org, c.ID)
	return affected(res, err, "analytics connection")
}

func (s *orgStore) SetAnalyticsConnectionState(ctx context.Context, id, status, problemCode string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE analytics_connections SET status = ?, problem_code = ? WHERE org_id = ? AND id = ?`,
		status, problemCode, s.org, id)
	return affected(res, err, "analytics connection")
}

func (s *orgStore) SetAnalyticsConnectionSites(ctx context.Context, id, siteCacheJSON string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE analytics_connections SET site_cache_json = ? WHERE org_id = ? AND id = ?`,
		siteCacheJSON, s.org, id)
	return affected(res, err, "analytics connection")
}

// DeleteAnalyticsConnection unlinks the bindings that used the connection; they stay, so the
// service keeps its environment and can be connected again. Collection stops with the link:
// edge must not keep injecting a script for a site nobody can read.
func (s *orgStore) DeleteAnalyticsConnection(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.AnalyticsConnection(ctx, id); err != nil {
			return err
		}
		if _, err := t.d.q.ExecContext(ctx, `UPDATE analytics_bindings SET connection_id = '', site_id = '', site_domain = '',
			collection_mode = ?, collection_state = 'idle', collection_problem = ''
			WHERE org_id = ? AND connection_id = ?`, core.AnalyticsCollectionOff, t.org, id); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM analytics_connections WHERE org_id = ? AND id = ?`, t.org, id)
		return affected(res, err, "analytics connection")
	})
}

// analyticsTarget checks that the service and environment belong to this org and to the same
// project, and that the environment is production: analytics never binds previews.
func (s *orgStore) analyticsTarget(ctx context.Context, serviceID, environmentID string) error {
	svc, err := s.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	// A delayed OAuth callback or collection retry must not recreate
	// the production binding after expiry or teardown.
	if svc.Kind == core.ServiceKindStatic && (svc.Deleting || svc.Paused && svc.StaticExpired(svc.PausedAt)) {
		return core.ErrNotFound
	}
	if svc.Paused && staticDeadline(svc) != nil {
		// A manual pause can predate expiry, so PausedAt alone isn't sufficient.
		var expired bool
		if err := s.d.q.QueryRowContext(ctx, `SELECT static_expired_at IS NOT NULL FROM services WHERE org_id = ? AND id = ?`, s.org, serviceID).Scan(&expired); err != nil {
			return mapErr(err, "service")
		}
		if expired {
			return core.ErrNotFound
		}
	}
	env, err := s.Environment(ctx, environmentID)
	if err != nil {
		return err
	}
	if env.ProjectID != svc.ProjectID {
		return core.ErrNotFound
	}
	if env.Kind != core.EnvProduction {
		return fmt.Errorf("analytics target is not production: %w", core.ErrInvalid)
	}
	return nil
}

func (s *orgStore) PutAnalyticsBinding(ctx context.Context, b *core.AnalyticsBinding) error {
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.analyticsTarget(ctx, b.ServiceID, b.EnvironmentID); err != nil {
			return err
		}
		if b.ConnectionID != "" {
			if _, err := t.AnalyticsConnection(ctx, b.ConnectionID); err != nil {
				return err
			}
		}
		b.OrgID = t.org
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO analytics_bindings(`+analyticsBindingCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id, service_id, environment_id) DO UPDATE SET connection_id = excluded.connection_id,
			site_id = excluded.site_id, site_domain = excluded.site_domain, site_timezone = excluded.site_timezone, collection_mode = excluded.collection_mode,
			collection_state = excluded.collection_state, collection_problem = excluded.collection_problem,
			updated_at = excluded.updated_at`,
			b.ID, t.org, b.ServiceID, b.EnvironmentID, b.ConnectionID, b.SiteID, b.SiteDomain, b.SiteTimezone, b.CollectionMode, b.CollectionState,
			b.CollectionProblem, b.CreatedBy, ts(b.UpdatedAt))
		if err != nil {
			return mapErr(err, "analytics binding")
		}
		return mapErr(t.d.q.QueryRowContext(ctx, `SELECT id FROM analytics_bindings WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
			t.org, b.ServiceID, b.EnvironmentID).Scan(&b.ID), "analytics binding")
	})
}

func (s *orgStore) AnalyticsBinding(ctx context.Context, serviceID, environmentID string) (*core.AnalyticsBinding, error) {
	b, err := scanAnalyticsBinding(s.d.q.QueryRowContext(ctx, `SELECT `+analyticsBindingCols+` FROM analytics_bindings
		WHERE org_id = ? AND service_id = ? AND environment_id = ?`, s.org, serviceID, environmentID))
	if err != nil {
		return nil, mapErr(err, "analytics binding")
	}
	return b, nil
}

func (s *orgStore) AnalyticsBindings(ctx context.Context) ([]core.AnalyticsBinding, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+analyticsBindingCols+` FROM analytics_bindings WHERE org_id = ? ORDER BY service_id, environment_id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.AnalyticsBinding{}
	for rows.Next() {
		b, err := scanAnalyticsBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteAnalyticsBinding(ctx context.Context, serviceID, environmentID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM analytics_bindings WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
		s.org, serviceID, environmentID)
	return affected(res, err, "analytics binding")
}

func (s *orgStore) PutAnalyticsDiscovery(ctx context.Context, d *core.AnalyticsDiscovery) error {
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.analyticsTarget(ctx, d.ServiceID, d.EnvironmentID); err != nil {
			return err
		}
		d.OrgID = t.org
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO analytics_discoveries(`+analyticsDiscoveryCols+`) VALUES (?,?,?,?,?,?)
			ON CONFLICT(org_id, service_id, environment_id) DO UPDATE SET candidates_json = excluded.candidates_json,
			checked_at = excluded.checked_at, problem_code = excluded.problem_code`,
			t.org, d.ServiceID, d.EnvironmentID, d.CandidatesJSON, ts(d.CheckedAt), d.ProblemCode)
		return mapErr(err, "analytics discovery")
	})
}

func (s *orgStore) AnalyticsDiscovery(ctx context.Context, serviceID, environmentID string) (*core.AnalyticsDiscovery, error) {
	d, err := scanAnalyticsDiscovery(s.d.q.QueryRowContext(ctx, `SELECT `+analyticsDiscoveryCols+` FROM analytics_discoveries
		WHERE org_id = ? AND service_id = ? AND environment_id = ?`, s.org, serviceID, environmentID))
	if err != nil {
		return nil, mapErr(err, "analytics discovery")
	}
	return d, nil
}

// ConsumeAnalyticsAuthTx is one UPDATE ... RETURNING, so two callbacks with the same state
// cannot both succeed.
func (s *systemStore) ConsumeAnalyticsAuthTx(ctx context.Context, stateHash []byte, now time.Time) (*core.AnalyticsAuthTx, error) {
	var x core.AnalyticsAuthTx
	var expires, consumed int64
	err := s.d.q.QueryRowContext(ctx, `UPDATE analytics_auth_tx SET consumed_at = ?
		WHERE state_hash = ? AND consumed_at = 0 AND expires_at > ?
		RETURNING org_id, user_id, service_id, environment_id, provider_id, pkce_ct, pkce_nonce, scopes, data_domain, timezone, return_to, expires_at, consumed_at`,
		ts(now), stateHash, ts(now)).Scan(&x.OrgID, &x.UserID, &x.ServiceID, &x.EnvironmentID, &x.ProviderID, &x.PKCECipher, &x.PKCENonce,
		&x.Scopes, &x.DataDomain, &x.Timezone, &x.ReturnTo, &expires, &consumed)
	if err != nil {
		return nil, mapErr(err, "analytics auth")
	}
	x.StateHash = stateHash
	x.ExpiresAt, x.ConsumedAt = fromTS(expires), fromTS(consumed)
	return &x, nil
}

func (s *systemStore) CreateAnalyticsAuthTx(ctx context.Context, x *core.AnalyticsAuthTx) error {
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO analytics_auth_tx(state_hash, org_id, user_id, service_id, environment_id, provider_id,
		pkce_ct, pkce_nonce, scopes, data_domain, timezone, return_to, expires_at, consumed_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,0)`,
		x.StateHash, x.OrgID, x.UserID, x.ServiceID, x.EnvironmentID, x.ProviderID, x.PKCECipher, x.PKCENonce,
		x.Scopes, x.DataDomain, x.Timezone, x.ReturnTo, ts(x.ExpiresAt))
	return mapErr(err, "analytics auth")
}

func (s *systemStore) DeleteExpiredAnalyticsAuthTx(ctx context.Context, now time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM analytics_auth_tx WHERE expires_at <= ?`, ts(now))
	return err
}
