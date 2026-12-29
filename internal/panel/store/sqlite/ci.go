package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const machineTokenCols = `id, org_id, project_id, name, role, scopes_json, allow_cidrs_json, token_hash, token_last4,
	expires_at, created_by, created_at, last_used_at, revoked_at`

func scanMachineToken(s scanner) (*store.MachineToken, error) {
	var t store.MachineToken
	var projectID sql.NullString
	var role, scopesJSON, cidrsJSON string
	var expires, created, used, revoked int64
	if err := s.Scan(&t.ID, &t.OrgID, &projectID, &t.Name, &role, &scopesJSON, &cidrsJSON, &t.Hash, &t.Last4,
		&expires, &t.CreatedBy, &created, &used, &revoked); err != nil {
		return nil, err
	}
	t.ProjectID = projectID.String
	t.Role = core.NormalizeRole(core.Role(role))
	if err := json.Unmarshal([]byte(scopesJSON), &t.Scopes); err != nil {
		return nil, fmt.Errorf("machine token scopes: %w", err)
	}
	if err := json.Unmarshal([]byte(cidrsJSON), &t.AllowCIDRs); err != nil {
		return nil, fmt.Errorf("machine token allow_cidrs: %w", err)
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	if t.AllowCIDRs == nil {
		t.AllowCIDRs = []string{}
	}
	t.ExpiresAt, t.CreatedAt, t.LastUsedAt, t.RevokedAt = fromTS(expires), fromTS(created), fromTS(used), fromTS(revoked)
	return &t, nil
}

func (s *orgStore) CreateMachineToken(ctx context.Context, t *store.MachineToken, max int) error {
	t.Role = core.NormalizeRole(t.Role)
	if t.Name == "" || len(t.Hash) == 0 || len(t.Scopes) == 0 || t.ExpiresAt.IsZero() ||
		(t.Role != core.RoleViewer && t.Role != core.RoleEng && t.Role != core.RoleQA) {
		return fmt.Errorf("machine token: %w", core.ErrInvalid)
	}
	if t.ID == "" {
		t.ID = ids.New("mtk")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now()
	}
	scopesJSON, err := json.Marshal(t.Scopes)
	if err != nil {
		return err
	}
	cidrs := t.AllowCIDRs
	if cidrs == nil {
		cidrs = []string{}
	}
	cidrsJSON, err := json.Marshal(cidrs)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Get(ctx); err != nil {
			return err
		}
		var projectArg any
		if t.ProjectID != "" {
			p, err := x.Project(ctx, t.ProjectID)
			if err != nil {
				return err
			}
			if p.Deleting {
				return fmt.Errorf("project %s: %w", t.ProjectID, core.ErrNotFound)
			}
			projectArg = t.ProjectID
		}
		if max > 0 {
			var n int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_tokens WHERE org_id = ? AND revoked_at = 0`, x.org).Scan(&n); err != nil {
				return mapErr(err, "machine tokens")
			}
			if n >= max {
				return fmt.Errorf("at most %d machine tokens per organization: %w", max, core.ErrQuotaExceeded)
			}
		}
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO machine_tokens(`+machineTokenCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0,0)`,
			t.ID, x.org, projectArg, t.Name, string(t.Role), string(scopesJSON), string(cidrsJSON), t.Hash, t.Last4,
			ts(t.ExpiresAt), t.CreatedBy, ts(t.CreatedAt))
		if err != nil {
			return mapErr(err, "machine token")
		}
		t.OrgID = x.org
		return nil
	})
}

func (s *orgStore) MachineTokens(ctx context.Context) ([]store.MachineToken, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+machineTokenCols+` FROM machine_tokens WHERE org_id = ? AND revoked_at = 0
		ORDER BY created_at DESC, id DESC`, s.org)
	if err != nil {
		return nil, mapErr(err, "machine tokens")
	}
	defer rows.Close()
	out := []store.MachineToken{}
	for rows.Next() {
		t, err := scanMachineToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *orgStore) MachineToken(ctx context.Context, id string) (*store.MachineToken, error) {
	t, err := scanMachineToken(s.d.q.QueryRowContext(ctx, `SELECT `+machineTokenCols+` FROM machine_tokens WHERE org_id = ? AND id = ?`, s.org, id))
	return t, mapErr(err, "machine token")
}

func (s *orgStore) RevokeMachineToken(ctx context.Context, id string, at time.Time) error {
	if _, err := s.MachineToken(ctx, id); err != nil {
		return err
	}
	_, err := s.d.q.ExecContext(ctx, `UPDATE machine_tokens SET revoked_at = ? WHERE org_id = ? AND id = ? AND revoked_at = 0`, ts(at), s.org, id)
	return mapErr(err, "machine token")
}

func (s *orgStore) TouchMachineToken(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE machine_tokens SET last_used_at = ? WHERE org_id = ? AND id = ?`, ts(at), s.org, id)
	return affected(res, err, "machine token")
}

func (s *systemStore) MachineTokenByHash(ctx context.Context, hash []byte) (*store.MachineToken, error) {
	t, err := scanMachineToken(s.d.q.QueryRowContext(ctx, `SELECT `+machineTokenCols+` FROM machine_tokens WHERE token_hash = ?`, hash))
	return t, mapErr(err, "machine token")
}

// ---------- deploy hooks ----------

const deployHookCols = `id, org_id, project_id, service_id, environment_id, name, mode, allow_ref_override,
	token_hash, token_last4, created_by, created_at, last_triggered_at, trigger_count`

func scanDeployHook(s scanner) (*store.DeployHook, error) {
	var h store.DeployHook
	var allowRef int
	var created, lastTrig int64
	if err := s.Scan(&h.ID, &h.OrgID, &h.ProjectID, &h.ServiceID, &h.EnvironmentID, &h.Name, &h.Mode, &allowRef,
		&h.Hash, &h.Last4, &h.CreatedBy, &created, &lastTrig, &h.TriggerCount); err != nil {
		return nil, err
	}
	h.AllowRefOverride = allowRef != 0
	h.CreatedAt, h.LastTriggeredAt = fromTS(created), fromTS(lastTrig)
	return &h, nil
}

func (s *orgStore) CreateDeployHook(ctx context.Context, h *store.DeployHook, max int) error {
	if h.Name == "" || len(h.Hash) == 0 || (h.Mode != "rebuild" && h.Mode != "redeploy" && h.Mode != "pull_image") {
		return fmt.Errorf("deploy hook: %w", core.ErrInvalid)
	}
	if h.ID == "" {
		h.ID = ids.New("dhk")
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		svc, err := x.Service(ctx, h.ServiceID)
		if err != nil {
			return err
		}
		env, err := x.Environment(ctx, h.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID || env.Kind != core.EnvProduction || env.Status == core.EnvDeleted {
			return fmt.Errorf("deploy hook requires a production environment of this service: %w", core.ErrInvalid)
		}
		if max > 0 {
			var n int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deploy_hooks WHERE org_id = ? AND service_id = ?`, x.org, svc.ID).Scan(&n); err != nil {
				return mapErr(err, "deploy hooks")
			}
			if n >= max {
				return fmt.Errorf("at most %d deploy hooks per service: %w", max, core.ErrQuotaExceeded)
			}
		}
		h.ProjectID = svc.ProjectID
		h.OrgID = x.org
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO deploy_hooks(`+deployHookCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0,0)`,
			h.ID, x.org, h.ProjectID, svc.ID, env.ID, h.Name, h.Mode, b2i(h.AllowRefOverride),
			h.Hash, h.Last4, h.CreatedBy, ts(h.CreatedAt))
		return mapErr(err, "deploy hook")
	})
}

func (s *orgStore) DeployHooks(ctx context.Context, serviceID string) ([]store.DeployHook, error) {
	if _, err := s.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+deployHookCols+` FROM deploy_hooks WHERE org_id = ? AND service_id = ?
		ORDER BY created_at DESC, id DESC`, s.org, serviceID)
	if err != nil {
		return nil, mapErr(err, "deploy hooks")
	}
	defer rows.Close()
	out := []store.DeployHook{}
	for rows.Next() {
		h, err := scanDeployHook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *h)
	}
	return out, rows.Err()
}

func (s *orgStore) DeployHook(ctx context.Context, id string) (*store.DeployHook, error) {
	h, err := scanDeployHook(s.d.q.QueryRowContext(ctx, `SELECT `+deployHookCols+` FROM deploy_hooks WHERE org_id = ? AND id = ?`, s.org, id))
	return h, mapErr(err, "deploy hook")
}

func (s *orgStore) DeleteDeployHook(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM deploy_hooks WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "deploy hook")
}

func (s *orgStore) RecordDeployHookTrigger(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE deploy_hooks SET last_triggered_at = ?, trigger_count = trigger_count + 1 WHERE org_id = ? AND id = ?`,
		ts(at), s.org, id)
	return affected(res, err, "deploy hook")
}

func (s *systemStore) DeployHookByHash(ctx context.Context, hash []byte) (*store.DeployHook, error) {
	h, err := scanDeployHook(s.d.q.QueryRowContext(ctx, `SELECT `+deployHookCols+` FROM deploy_hooks WHERE token_hash = ?`, hash))
	return h, mapErr(err, "deploy hook")
}

// ---------- deploy trusts and grants ----------

const deployTrustCols = `id, org_id, project_id, service_id, environment_id, repository_id, repository_owner_id,
	repository, ref, github_environment, created_by, created_at, last_used_at`

func scanDeployTrust(s scanner) (*store.DeployTrust, error) {
	var t store.DeployTrust
	var created, used int64
	if err := s.Scan(&t.ID, &t.OrgID, &t.ProjectID, &t.ServiceID, &t.EnvironmentID, &t.RepositoryID, &t.RepositoryOwnerID,
		&t.Repository, &t.Ref, &t.GitHubEnvironment, &t.CreatedBy, &created, &used); err != nil {
		return nil, err
	}
	t.CreatedAt, t.LastUsedAt = fromTS(created), fromTS(used)
	return &t, nil
}

func (s *orgStore) CreateDeployTrust(ctx context.Context, t *store.DeployTrust, max int) error {
	if t.RepositoryID == "" || t.Ref == "" && t.GitHubEnvironment == "" {
		return fmt.Errorf("deploy trust: %w", core.ErrInvalid)
	}
	if t.ID == "" {
		t.ID = ids.New("dtr")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		svc, err := x.Service(ctx, t.ServiceID)
		if err != nil {
			return err
		}
		env, err := x.Environment(ctx, t.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID || env.Kind != core.EnvProduction || env.Status == core.EnvDeleted {
			return fmt.Errorf("deploy trust requires a production environment of this service: %w", core.ErrInvalid)
		}
		if max > 0 {
			var n int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deploy_trusts WHERE org_id = ? AND service_id = ?`, x.org, svc.ID).Scan(&n); err != nil {
				return mapErr(err, "deploy trusts")
			}
			if n >= max {
				return fmt.Errorf("at most %d deploy trusts per service: %w", max, core.ErrQuotaExceeded)
			}
		}
		t.OrgID, t.ProjectID = x.org, svc.ProjectID
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO deploy_trusts(`+deployTrustCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0)`,
			t.ID, x.org, t.ProjectID, svc.ID, env.ID, t.RepositoryID, t.RepositoryOwnerID, t.Repository, t.Ref, t.GitHubEnvironment,
			t.CreatedBy, ts(t.CreatedAt))
		return mapErr(err, "deploy trust")
	})
}

func (s *orgStore) DeployTrusts(ctx context.Context, serviceID string) ([]store.DeployTrust, error) {
	if _, err := s.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+deployTrustCols+` FROM deploy_trusts WHERE org_id = ? AND service_id = ?
		ORDER BY created_at DESC, id DESC`, s.org, serviceID)
	if err != nil {
		return nil, mapErr(err, "deploy trusts")
	}
	defer rows.Close()
	out := []store.DeployTrust{}
	for rows.Next() {
		t, err := scanDeployTrust(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *orgStore) DeployTrust(ctx context.Context, id string) (*store.DeployTrust, error) {
	t, err := scanDeployTrust(s.d.q.QueryRowContext(ctx, `SELECT `+deployTrustCols+` FROM deploy_trusts WHERE org_id = ? AND id = ?`, s.org, id))
	return t, mapErr(err, "deploy trust")
}

func (s *orgStore) DeleteDeployTrust(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM deploy_trusts WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "deploy trust")
}

func (s *orgStore) CreateDeployGrant(ctx context.Context, g *store.DeployGrant, jti string, jtiExpires time.Time) error {
	if len(g.Hash) == 0 || !g.ExpiresAt.After(g.CreatedAt) {
		return fmt.Errorf("deploy grant: %w", core.ErrInvalid)
	}
	if g.ID == "" {
		g.ID = ids.New("dgr")
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.DeployTrust(ctx, g.TrustID); err != nil {
			return err
		}
		if err := (&systemStore{d: x.d}).UseBuildToken(ctx, jti, jtiExpires, g.CreatedAt); err != nil {
			return err
		}
		if _, err := x.d.q.ExecContext(ctx, `DELETE FROM deploy_grants WHERE org_id = ? AND expires_at < ?`, x.org, ts(g.CreatedAt)); err != nil {
			return mapErr(err, "deploy grants")
		}
		if _, err := x.d.q.ExecContext(ctx, `INSERT INTO deploy_grants(id, org_id, trust_id, token_hash, created_at, expires_at) VALUES (?,?,?,?,?,?)`,
			g.ID, x.org, g.TrustID, g.Hash, ts(g.CreatedAt), ts(g.ExpiresAt)); err != nil {
			return mapErr(err, "deploy grant")
		}
		g.OrgID = x.org
		_, err := x.d.q.ExecContext(ctx, `UPDATE deploy_trusts SET last_used_at = ? WHERE org_id = ? AND id = ?`, ts(g.CreatedAt), x.org, g.TrustID)
		return mapErr(err, "deploy trust")
	})
}

func (s *systemStore) DeployGrantByHash(ctx context.Context, hash []byte) (*store.DeployGrant, error) {
	var g store.DeployGrant
	var created, expires int64
	err := s.d.q.QueryRowContext(ctx, `SELECT id, org_id, trust_id, token_hash, created_at, expires_at FROM deploy_grants WHERE token_hash = ?`, hash).
		Scan(&g.ID, &g.OrgID, &g.TrustID, &g.Hash, &created, &expires)
	if err != nil {
		return nil, mapErr(err, "deploy grant")
	}
	g.CreatedAt, g.ExpiresAt = fromTS(created), fromTS(expires)
	return &g, nil
}
