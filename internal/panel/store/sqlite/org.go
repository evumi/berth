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
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

type orgStore struct {
	d   *DB
	org string
}

var _ store.OrgStore = (*orgStore)(nil)

func (s *orgStore) OrgID() string { return s.org }

// tx runs fn atomically with an org store bound to the transaction.
func (s *orgStore) tx(ctx context.Context, fn func(t *orgStore) error) error {
	return s.d.atomicKey(ctx, pgOrgTxLockKey(s.org), func(d *DB) error { return fn(&orgStore{d: d, org: s.org}) })
}

// globalTx runs fn atomically under the global exclusive advisory lock on PostgreSQL.
// Use it for org-scoped writes that check or mutate cross-org shared state (such as host ports).
func (s *orgStore) globalTx(ctx context.Context, fn func(t *orgStore) error) error {
	return s.d.atomic(ctx, func(d *DB) error { return fn(&orgStore{d: d, org: s.org}) })
}

func (s *orgStore) Get(ctx context.Context) (*core.Org, error) {
	o, err := scanOrg(s.d.q.QueryRowContext(ctx, `SELECT `+orgCols+` FROM orgs o WHERE o.id = ?`, s.org))
	return o, mapErr(err, "org")
}

func (s *orgStore) UpdateQuotas(ctx context.Context, o *core.Org) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE orgs SET name = ?, max_services = ?, max_memory_mb = ?, max_cpu_milli = ?, max_previews = ?, max_static_sites = ?, max_static_mb = ?, max_public_ports = ?, max_sandboxes = ?, max_sandbox_cpu_milli = ?, max_sandbox_memory_mb = ?, max_paused_sandboxes = ?, max_sandbox_storage_gb = ?, terminal_for_members = ? WHERE id = ?`,
		o.Name, o.MaxServices, o.MaxMemoryMB, o.MaxCPUMilli, o.MaxPreviews, o.MaxStaticSites, o.MaxStaticMB, o.MaxPublicPorts, o.MaxSandboxes, o.MaxSandboxCPUMilli, o.MaxSandboxMemoryMB, o.MaxPausedSandboxes, o.MaxSandboxStorageGB, o.TerminalForMembers, s.org)
	return affected(res, err, "org")
}

// UpdateOrg sets only the named columns (fixed names, values as parameters).
func (s *orgStore) UpdateOrg(ctx context.Context, u store.OrgUpdate) error {
	var sets []string
	var args []any
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if u.Name != nil {
		add("name", *u.Name)
	}
	if u.MaxServices != nil {
		add("max_services", *u.MaxServices)
	}
	if u.MaxMemoryMB != nil {
		add("max_memory_mb", *u.MaxMemoryMB)
	}
	if u.MaxCPUMilli != nil {
		add("max_cpu_milli", *u.MaxCPUMilli)
	}
	if u.MaxPreviews != nil {
		add("max_previews", *u.MaxPreviews)
	}
	if u.MaxStaticSites != nil {
		add("max_static_sites", *u.MaxStaticSites)
	}
	if u.MaxStaticMB != nil {
		add("max_static_mb", *u.MaxStaticMB)
	}
	if u.MaxPublicPorts != nil {
		add("max_public_ports", *u.MaxPublicPorts)
	}
	if u.MaxSandboxes != nil {
		add("max_sandboxes", *u.MaxSandboxes)
	}
	if u.MaxSandboxCPUMilli != nil {
		add("max_sandbox_cpu_milli", *u.MaxSandboxCPUMilli)
	}
	if u.MaxSandboxMemoryMB != nil {
		add("max_sandbox_memory_mb", *u.MaxSandboxMemoryMB)
	}
	if u.MaxPausedSandboxes != nil {
		add("max_paused_sandboxes", *u.MaxPausedSandboxes)
	}
	if u.MaxSandboxStorageGB != nil {
		add("max_sandbox_storage_gb", *u.MaxSandboxStorageGB)
	}
	if u.TerminalForMembers != nil {
		add("terminal_for_members", *u.TerminalForMembers)
	}
	if len(sets) == 0 {
		_, err := s.Get(ctx)
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE orgs SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, s.org)...)
	return affected(res, err, "org")
}

// ---- members ----

func (s *orgStore) Members(ctx context.Context) ([]core.Membership, []core.User, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT m.org_id, m.user_id, m.role, m.access_scope, m.created_at, u.id, u.email, u.name, u.password_hash, u.created_at
		FROM memberships m JOIN users u ON u.id = m.user_id WHERE m.org_id = ? ORDER BY m.created_at, u.email`, s.org)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ms []core.Membership
	var us []core.User
	for rows.Next() {
		var m core.Membership
		var u core.User
		var role, scope string
		var mc, uc int64
		if err := rows.Scan(&m.OrgID, &m.UserID, &role, &scope, &mc, &u.ID, &u.Email, &u.Name, &u.PasswordHash, &uc); err != nil {
			return nil, nil, err
		}
		m.Role = core.NormalizeRole(core.Role(role))
		m.AccessScope = core.NormalizeAccessScope(core.AccessScope(scope))
		m.CreatedAt, u.CreatedAt = fromTS(mc), fromTS(uc)
		ms = append(ms, m)
		us = append(us, u)
	}
	return ms, us, rows.Err()
}

func validRole(r core.Role) bool {
	return core.ValidOrgRole(r)
}

func (s *orgStore) AddMember(ctx context.Context, userID string, role core.Role) error {
	return s.AddMemberWithScope(ctx, userID, role, core.ScopeAllProjects)
}

func (s *orgStore) AddMemberWithScope(ctx context.Context, userID string, role core.Role, scope core.AccessScope) error {
	role = core.NormalizeRole(role)
	scope = core.NormalizeAccessScope(scope)
	if !validRole(role) || !core.ValidAccessScope(scope) {
		return fmt.Errorf("role or access scope: %w", core.ErrInvalid)
	}
	if role == core.RoleOwner && scope == core.ScopeSelectedProjects {
		return fmt.Errorf("owners must have all_projects access: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO memberships(org_id, user_id, role, access_scope, created_at) VALUES (?,?,?,?,?)`,
			t.org, userID, role, scope, ts(now()))
		return mapErr(err, "membership")
	})
}

// ownerGuard fails with ErrConflict if userID is the org's last owner.
func (s *orgStore) ownerGuard(ctx context.Context, userID string) error {
	var role string
	if err := s.d.q.QueryRowContext(ctx, `SELECT role FROM memberships WHERE org_id = ? AND user_id = ?`, s.org, userID).Scan(&role); err != nil {
		return mapErr(err, "membership")
	}
	if core.NormalizeRole(core.Role(role)) != core.RoleOwner {
		return nil
	}
	var owners int
	if err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM memberships WHERE org_id = ? AND role = 'owner'`, s.org).Scan(&owners); err != nil {
		return err
	}
	if owners <= 1 {
		return fmt.Errorf("last owner: %w", core.ErrConflict)
	}
	return nil
}

func (s *orgStore) SetMemberRole(ctx context.Context, userID string, role core.Role) error {
	role = core.NormalizeRole(role)
	if !validRole(role) {
		return fmt.Errorf("role: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		var curScope string
		if err := t.d.q.QueryRowContext(ctx, `SELECT access_scope FROM memberships WHERE org_id = ? AND user_id = ?`, t.org, userID).Scan(&curScope); err != nil {
			return mapErr(err, "membership")
		}
		scope := core.NormalizeAccessScope(core.AccessScope(curScope))
		if role == core.RoleOwner {
			scope = core.ScopeAllProjects
		}
		if role != core.RoleOwner {
			if err := t.ownerGuard(ctx, userID); err != nil {
				return err
			}
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE memberships SET role = ?, access_scope = ? WHERE org_id = ? AND user_id = ?`, role, scope, t.org, userID)
		return affected(res, err, "membership")
	})
}

func (s *orgStore) UpdateMember(ctx context.Context, userID string, role core.Role, scope core.AccessScope) error {
	role = core.NormalizeRole(role)
	scope = core.NormalizeAccessScope(scope)
	if !validRole(role) || !core.ValidAccessScope(scope) {
		return fmt.Errorf("role or access scope: %w", core.ErrInvalid)
	}
	if role == core.RoleOwner && scope == core.ScopeSelectedProjects {
		return fmt.Errorf("owners must have all_projects access: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		if role != core.RoleOwner {
			if err := t.ownerGuard(ctx, userID); err != nil {
				return err
			}
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE memberships SET role = ?, access_scope = ? WHERE org_id = ? AND user_id = ?`, role, scope, t.org, userID)
		return affected(res, err, "membership")
	})
}

func (s *orgStore) RemoveMember(ctx context.Context, userID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.ownerGuard(ctx, userID); err != nil {
			return err
		}
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM project_memberships WHERE org_id = ? AND user_id = ?`, t.org, userID); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM memberships WHERE org_id = ? AND user_id = ?`, t.org, userID)
		return affected(res, err, "membership")
	})
}

// ---- projects ----

const projectCols = `id, org_id, slug, name, created_at, previews_enabled, preview_idle_hours,
	protect_previews, protect_production, protect_forward_user, toolbar_previews, toolbar_production`

// projectSelect adds the tombstone and admin-owned demo_protected flag, which INSERT and
// UPDATE never write.
const projectSelect = projectCols + `, deleting_at, demo_protected`

func scanProject(s scanner) (*core.Project, error) {
	var p core.Project
	var created, deleting int64
	var prev, pp, pprod, pfwd, tp, tprod, demoProt int
	if err := s.Scan(&p.ID, &p.OrgID, &p.Slug, &p.Name, &created, &prev, &p.PreviewIdleHours,
		&pp, &pprod, &pfwd, &tp, &tprod, &deleting, &demoProt); err != nil {
		return nil, err
	}
	p.Deleting = deleting != 0
	p.DemoProtected = demoProt != 0
	p.CreatedAt, p.PreviewsEnabled = fromTS(created), prev == 1
	p.Protection = core.Protection{Previews: pp == 1, Production: pprod == 1, ForwardUser: pfwd == 1}
	p.Toolbar = core.ToolbarSettings{Previews: tp == 1, Production: tprod == 1}
	return &p, nil
}

func (s *orgStore) CreateProject(ctx context.Context, p *core.Project) (*core.Environment, error) {
	if p.ID == "" {
		p.ID = ids.New(ids.Project)
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now()
	}
	p.OrgID = s.org
	env := &core.Environment{ProjectID: p.ID, Kind: core.EnvProduction, Name: string(core.EnvProduction), Status: core.EnvActive, CreatedAt: p.CreatedAt}
	err := s.tx(ctx, func(t *orgStore) error {
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO projects(`+projectCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.ID, s.org, p.Slug, p.Name, ts(p.CreatedAt), b2i(p.PreviewsEnabled), p.PreviewIdleHours,
			b2i(p.Protection.Previews), b2i(p.Protection.Production), b2i(p.Protection.ForwardUser),
			b2i(p.Toolbar.Previews), b2i(p.Toolbar.Production)); err != nil {
			return mapErr(err, "project")
		}
		return t.CreateEnvironment(ctx, env)
	})
	if err != nil {
		return nil, err
	}
	return env, nil
}

func (s *orgStore) Project(ctx context.Context, id string) (*core.Project, error) {
	p, err := scanProject(s.d.q.QueryRowContext(ctx, `SELECT `+projectSelect+` FROM projects WHERE org_id = ? AND id = ?`, s.org, id))
	return p, mapErr(err, "project")
}

func (s *orgStore) Projects(ctx context.Context) ([]core.Project, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+projectSelect+` FROM projects WHERE org_id = ? ORDER BY created_at, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *orgStore) UpdateProject(ctx context.Context, p *core.Project) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE projects SET slug = ?, name = ?, previews_enabled = ?, preview_idle_hours = ?,
		protect_previews = ?, protect_production = ?, protect_forward_user = ?, toolbar_previews = ?, toolbar_production = ?
		WHERE org_id = ? AND id = ?`,
		p.Slug, p.Name, b2i(p.PreviewsEnabled), p.PreviewIdleHours,
		b2i(p.Protection.Previews), b2i(p.Protection.Production), b2i(p.Protection.ForwardUser),
		b2i(p.Toolbar.Previews), b2i(p.Toolbar.Production), s.org, p.ID)
	return affected(res, err, "project")
}

// DeleteProject removes the project and, by cascade, its environments, services, variables,
// domains, deployments and instances.
// Metrics have no foreign key (they outlive instance rows by design, pruned after 7 days); the
// ones of the deleted instances go too.
func (s *orgStore) DeleteProject(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM metrics WHERE org_id = ? AND instance_id IN
			(SELECT i.id FROM instances i JOIN deployments d ON d.id = i.deployment_id WHERE d.org_id = ? AND d.project_id = ?)`,
			t.org, t.org, id); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM projects WHERE org_id = ? AND id = ?`, t.org, id)
		return affected(res, err, "project")
	})
}

func (s *orgStore) SetProjectDemoProtected(ctx context.Context, id string, protected bool) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE projects SET demo_protected = ? WHERE org_id = ? AND id = ?`, b2i(protected), s.org, id)
	return affected(res, err, "project")
}

func (s *orgStore) MarkProjectDeleting(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		at := ts(now())
		res, err := t.d.q.ExecContext(ctx, `UPDATE projects SET deleting_at = ? WHERE org_id = ? AND id = ? AND deleting_at = 0`, at, t.org, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := t.Project(ctx, id); err != nil {
				return err
			}
		}
		_, err = t.d.q.ExecContext(ctx, `UPDATE services SET deleting_at = ? WHERE org_id = ? AND project_id = ? AND deleting_at = 0`, at, t.org, id)
		return err
	})
}

// ---- environments ----

const envCols = `id, org_id, project_id, kind, name, status, pr_number, branch, head_sha, from_fork, last_active, created_at, pr_repo_id, capability_scope, dns_code, pr_connection_id`

func scanEnv(s scanner) (*core.Environment, error) {
	var e core.Environment
	var kind, status string
	var fork int
	var la, created int64
	if err := s.Scan(&e.ID, &e.OrgID, &e.ProjectID, &kind, &e.Name, &status, &e.PRNumber, &e.Branch, &e.HeadSHA, &fork, &la, &created, &e.PRRepoID, &e.CapabilityScope, &e.DNSCode, &e.PRConnectionID); err != nil {
		return nil, err
	}
	e.Kind, e.Status, e.FromFork, e.LastActive, e.CreatedAt = core.EnvKind(kind), core.EnvStatus(status), fork == 1, fromTS(la), fromTS(created)
	return &e, nil
}

func (s *orgStore) CreateEnvironment(ctx context.Context, e *core.Environment) error {
	if e.ID == "" {
		e.ID = ids.New(ids.Environment)
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = now()
	}
	if e.Status == "" {
		e.Status = core.EnvActive
	}
	e.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		if p, err := t.Project(ctx, e.ProjectID); err != nil {
			return err
		} else if p.Deleting {
			return fmt.Errorf("project %s is being deleted: %w", e.ProjectID, core.ErrNotFound)
		}
		// Codes are always server-generated, including when callers clone an environment.
		for range 32 {
			e.DNSCode = ids.Random(6)
			res, err := t.d.q.ExecContext(ctx, `INSERT INTO environments(`+envCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dns_code) WHERE dns_code <> '' DO NOTHING`,
				e.ID, s.org, e.ProjectID, e.Kind, e.Name, e.Status, e.PRNumber, e.Branch, e.HeadSHA, b2i(e.FromFork), ts(e.LastActive), ts(e.CreatedAt), e.PRRepoID, b2i(e.CapabilityScope), e.DNSCode, e.PRConnectionID)
			if err != nil {
				return mapErr(err, "environment")
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 1 {
				return nil
			}
		}
		return fmt.Errorf("allocate environment DNS code: %w", core.ErrConflict)
	})
}

func (s *orgStore) Environment(ctx context.Context, id string) (*core.Environment, error) {
	e, err := scanEnv(s.d.q.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE org_id = ? AND id = ?`, s.org, id))
	return e, mapErr(err, "environment")
}

func (s *orgStore) Environments(ctx context.Context, projectID string) ([]core.Environment, error) {
	return s.queryEnvs(ctx, `SELECT `+envCols+` FROM environments WHERE org_id = ? AND project_id = ? ORDER BY kind = 'preview', created_at, id`, s.org, projectID)
}

func (s *orgStore) OrgEnvironments(ctx context.Context) ([]core.Environment, error) {
	return s.queryEnvs(ctx, `SELECT `+envCols+` FROM environments WHERE org_id = ? ORDER BY project_id, created_at, id`, s.org)
}

func (s *orgStore) queryEnvs(ctx context.Context, q string, args ...any) ([]core.Environment, error) {
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Environment
	for rows.Next() {
		e, err := scanEnv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

func (s *orgStore) EnvironmentForPR(ctx context.Context, projectID string, repo core.RepoRef, pr int) (*core.Environment, error) {
	e, err := scanEnv(s.d.q.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE org_id = ? AND project_id = ? AND kind = 'preview'
		AND pr_connection_id = ? AND pr_repo_id = ? AND pr_number = ? ORDER BY created_at DESC LIMIT 1`, s.org, projectID, repo.Connection, repo.ID, pr))
	return e, mapErr(err, "environment")
}

// UpdateEnvironment updates the mutable fields; kind and project never change.
func (s *orgStore) UpdateEnvironment(ctx context.Context, e *core.Environment) error {
	current, err := s.Environment(ctx, e.ID)
	if err != nil {
		return err
	}
	if current.CapabilityScope {
		return core.ErrConflict
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE environments SET name = ?, status = ?, pr_number = ?, branch = ?, head_sha = ?, from_fork = ?, last_active = ?,
		pr_repo_id = ?, pr_connection_id = ? WHERE org_id = ? AND id = ?`, e.Name, e.Status, e.PRNumber, e.Branch, e.HeadSHA, b2i(e.FromFork), ts(e.LastActive), e.PRRepoID, e.PRConnectionID, s.org, e.ID)
	return affected(res, err, "environment")
}

func (s *orgStore) UpdateEnvironmentLastActive(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE environments SET last_active = MAX(last_active, ?) WHERE org_id = ? AND id = ?`, ts(at), s.org, id)
	return affected(res, err, "environment")
}

func (s *orgStore) UpdateEnvironmentStatus(ctx context.Context, id string, from, to core.EnvStatus, ifHead string, lastActive time.Time) error {
	current, err := s.Environment(ctx, id)
	if err != nil {
		return err
	}
	if current.CapabilityScope {
		return core.ErrConflict
	}
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE environments SET status = ?, last_active = CASE WHEN CAST(? AS BIGINT) > 0 THEN ? ELSE last_active END
			WHERE org_id = ? AND id = ? AND status = ? AND (? = '' OR head_sha = ?)`,
			to, ts(lastActive), ts(lastActive), t.org, id, from, ifHead, ifHead)
		if err != nil {
			return mapErr(err, "environment")
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		var status, head string
		if err := t.d.q.QueryRowContext(ctx, `SELECT status, head_sha FROM environments WHERE org_id = ? AND id = ?`, t.org, id).Scan(&status, &head); err != nil {
			return mapErr(err, "environment")
		}
		return fmt.Errorf("environment %s is %s (head %.7s), not %s: %w", id, status, head, from, core.ErrConflict)
	})
}

// ---- services ----

const serviceCols = `id, org_id, project_id, slug, name, source, port, extra_ports, public, replicas, strategy, canary_percent, health, resources,
	drain_seconds, stop_grace_seconds, command, stateful, volumes, created_at, volume_overlap, created_database_kind, platform, owner_service_id, duckdb, build, production_deploy, dns_label, integration, instance_addressing, deployment_regions, kind, autoscale, scale_to_zero, otel, static_config, run_user, entrypoint`

// serviceSelect adds the tombstone, pause, sleep, and activity timestamps, which INSERT and UPDATE never write.
const serviceSelect = serviceCols + `, deleting_at, paused_at, sleeping_at, last_active_at`

func scanService(s scanner) (*core.Service, error) {
	var v core.Service
	var src, extraPorts, health, res, cmd, vols, duck, strategy, build, regions, kind, autoscale, scaleToZero, otel, staticCfg, entrypoint string
	var public, stateful, overlap, addressing int
	var created, deleting, paused, sleeping, lastActive int64
	if err := s.Scan(&v.ID, &v.OrgID, &v.ProjectID, &v.Slug, &v.Name, &src, &v.Port, &extraPorts, &public, &v.Replicas, &strategy, &v.Canary,
		&health, &res, &v.DrainSecs, &v.StopGrace, &cmd, &stateful, &vols, &created, &overlap, &v.CreatedDatabaseKind, &v.Platform, &v.OwnerServiceID, &duck, &build, &v.ProductionDeploy, &v.DNSLabel, &v.Integration, &addressing, &regions, &kind, &autoscale, &scaleToZero, &otel, &staticCfg, &v.User, &entrypoint, &deleting, &paused, &sleeping, &lastActive); err != nil {
		return nil, err
	}
	if extraPorts != "" {
		if err := json.Unmarshal([]byte(extraPorts), &v.ExtraPorts); err != nil {
			return nil, fmt.Errorf("service %s: decode extra_ports: %w", v.ID, err)
		}
	}
	v.Deleting = deleting != 0
	v.Paused, v.PausedAt = paused != 0, fromTS(paused)
	v.Sleeping, v.SleepingAt = sleeping != 0, fromTS(sleeping)
	v.LastActiveAt = fromTS(lastActive)
	v.Kind = core.ServiceKind(kind)
	v.Public, v.Stateful, v.Strategy, v.CreatedAt = public == 1, stateful == 1, core.Strategy(strategy), fromTS(created)
	v.VolumeOverlap, v.InstanceAddressing = overlap == 1, addressing == 1
	if build != "" {
		if err := json.Unmarshal([]byte(build), &v.Build); err != nil {
			return nil, fmt.Errorf("service %s: decode build: %w", v.ID, err)
		}
	}
	if regions != "" {
		if err := json.Unmarshal([]byte(regions), &v.DeploymentRegions); err != nil {
			return nil, fmt.Errorf("service %s: decode deployment regions: %w", v.ID, err)
		}
	}
	if v.DeploymentRegions == nil {
		v.DeploymentRegions = []string{} // JSON [] for Auto, never null
	}
	if autoscale != "" {
		if err := json.Unmarshal([]byte(autoscale), &v.Autoscale); err != nil {
			return nil, fmt.Errorf("service %s: decode autoscale: %w", v.ID, err)
		}
	}
	if scaleToZero != "" {
		if err := json.Unmarshal([]byte(scaleToZero), &v.ScaleToZero); err != nil {
			return nil, fmt.Errorf("service %s: decode scale_to_zero: %w", v.ID, err)
		}
	}
	if otel != "" {
		if err := json.Unmarshal([]byte(otel), &v.OTel); err != nil {
			return nil, fmt.Errorf("service %s: decode otel: %w", v.ID, err)
		}
	}
	if staticCfg != "" {
		var sc core.StaticConfig
		if err := json.Unmarshal([]byte(staticCfg), &sc); err != nil {
			return nil, fmt.Errorf("service %s: decode static_config: %w", v.ID, err)
		}
		v.Static = &sc
	}
	for _, j := range []struct {
		s   string
		dst any
	}{{src, &v.Source}, {health, &v.Health}, {res, &v.Resources}, {cmd, &v.Command}, {entrypoint, &v.Entrypoint}, {vols, &v.Volumes}, {duck, &v.DuckDB}} {
		if err := json.Unmarshal([]byte(j.s), j.dst); err != nil {
			return nil, fmt.Errorf("service %s: decode: %w", v.ID, err)
		}
	}
	return &v, nil
}

// buildCol stores the default (built on a node) as ” so old rows and new ones read the same.
func buildCol(b core.Build) string {
	if b.Executor == "" || b.Executor == core.BuildExecutorBerth && b.Actions == nil {
		return ""
	}
	return jsonCol(b)
}

// autoscaleCol stores a fixed replica count as the empty string.
func autoscaleCol(a *core.Autoscale) string {
	if a == nil {
		return ""
	}
	return jsonCol(a)
}

func scaleToZeroCol(s *core.ScaleToZero) string {
	if s == nil {
		return ""
	}
	return jsonCol(s)
}

func staticConfigCol(c *core.StaticConfig) string {
	if c == nil {
		return ""
	}
	return jsonCol(c)
}

// regionsCol stores Auto as [] (the column default), never null.
func regionsCol(r []string) string {
	if len(r) == 0 {
		return "[]"
	}
	return jsonCol(r)
}

// serviceKind stores an unset kind (an internal caller that skipped Defaults) as http.
func serviceKind(k core.ServiceKind) string {
	if k == "" {
		return string(core.ServiceHTTP)
	}
	return string(k)
}

func productionDeploy(v string) string {
	if v == core.ProductionDeployManual {
		return v
	}
	return core.ProductionDeployAuto
}

func jsonCol(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs and slices are passed
	}
	return string(b)
}

func (s *orgStore) CreateService(ctx context.Context, v *core.Service) error {
	generated := v.ID == ""
	if v.CreatedAt.IsZero() {
		v.CreatedAt = now()
	}
	v.OrgID = s.org
	// The marker the credential reveal checks: what the service is created as, never updated.
	v.CreatedDatabaseKind = ""
	if v.Source.Type == core.SourceDatabase {
		v.CreatedDatabaseKind = v.Source.DatabaseKind
	}
	return s.tx(ctx, func(t *orgStore) error {
		org, err := t.Get(ctx)
		if err != nil {
			return err
		}
		if p, err := t.Project(ctx, v.ProjectID); err != nil {
			return err
		} else if p.Deleting {
			return fmt.Errorf("project %s is being deleted: %w", v.ProjectID, core.ErrNotFound)
		}
		if v.OwnerServiceID != "" {
			owner, err := t.Service(ctx, v.OwnerServiceID)
			if err != nil {
				return err
			}
			if owner.ProjectID != v.ProjectID || owner.Deleting || owner.OwnerServiceID != "" {
				return core.ErrInvalid
			}
		}
		for attempt := range 8 {
			if generated {
				v.ID = ids.NewService(org.Slug)
			}
			dnsID := v.ID
			if !generated && attempt > 0 {
				dnsID = ""
			}
			v.DNSLabel = serviceDNSLabel(dnsID, org.Slug)
			var res sql.Result
			// A unique violation (slug) is handled below; the savepoint keeps PostgreSQL's transaction usable.
			err := t.d.savepoint(ctx, func() (e error) {
				res, e = t.d.q.ExecContext(ctx, `INSERT INTO services(`+serviceCols+`, github_repo_id, git_connection_id, git_repo_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dns_label) WHERE dns_label <> '' DO NOTHING`,
					v.ID, s.org, v.ProjectID, v.Slug, v.Name, jsonCol(v.Source), v.Port, extraPortsCol(v.ExtraPorts), b2i(v.Public), v.Replicas, v.Strategy, v.Canary,
					jsonCol(v.Health), jsonCol(v.Resources), v.DrainSecs, v.StopGrace, jsonCol(v.Command), b2i(v.Stateful), jsonCol(v.Volumes),
					ts(v.CreatedAt), b2i(v.VolumeOverlap), v.CreatedDatabaseKind, v.Platform, v.OwnerServiceID, jsonCol(v.DuckDB), buildCol(v.Build), productionDeploy(v.ProductionDeploy), v.DNSLabel, v.Integration, b2i(v.InstanceAddressing), regionsCol(v.DeploymentRegions), serviceKind(v.Kind), autoscaleCol(v.Autoscale), scaleToZeroCol(v.ScaleToZero), otelCol(v.OTel), staticConfigCol(v.Static), v.User, jsonCol(v.Entrypoint), v.Source.GitHubRepoID, v.Source.GitConnectionID, v.Source.GitRepoID)
				return e
			})
			if err == nil {
				n, e := res.RowsAffected()
				if e != nil {
					return e
				}
				if n == 0 {
					if !generated && core.ValidServiceDNSLabel(strings.ReplaceAll(v.ID, "_", "-")) {
						return core.ErrConflict
					}
					continue
				}
			}
			mapped := mapErr(err, "service")
			if !generated || !errors.Is(mapped, core.ErrConflict) {
				return mapped
			}
		}
		return core.ErrConflict
	})
}

func (s *orgStore) Service(ctx context.Context, id string) (*core.Service, error) {
	v, err := scanService(s.d.q.QueryRowContext(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? AND id = ?`, s.org, id))
	return v, mapErr(err, "service")
}

func (s *orgStore) queryServices(ctx context.Context, q string, args ...any) ([]core.Service, error) {
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Service
	for rows.Next() {
		v, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *orgStore) Services(ctx context.Context, projectID string) ([]core.Service, error) {
	return s.queryServices(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? AND project_id = ? ORDER BY created_at, id`, s.org, projectID)
}

func (s *orgStore) OrgServices(ctx context.Context) ([]core.Service, error) {
	return s.queryServices(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? ORDER BY project_id, created_at, id`, s.org)
}

// UpdateService updates everything except id, org, project and creation time.
func (s *orgStore) UpdateService(ctx context.Context, v *core.Service) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE services SET slug = ?, name = ?, source = ?, github_repo_id = ?, git_connection_id = ?, git_repo_id = ?, port = ?, extra_ports = ?, public = ?, replicas = ?,
		strategy = ?, canary_percent = ?, health = ?, resources = ?, drain_seconds = ?, stop_grace_seconds = ?, command = ?, stateful = ?, volumes = ?,
		volume_overlap = ?, duckdb = ?, build = ?, production_deploy = ?, integration = ?, instance_addressing = ?, deployment_regions = ?, kind = ?, autoscale = ?, scale_to_zero = ?, otel = ?, static_config = ?,
		static_expired_at = CASE WHEN static_expired_at = ? THEN static_expired_at END, run_user = ?, entrypoint = ? WHERE org_id = ? AND id = ?`,
		v.Slug, v.Name, jsonCol(v.Source), v.Source.GitHubRepoID, v.Source.GitConnectionID, v.Source.GitRepoID, v.Port, extraPortsCol(v.ExtraPorts), b2i(v.Public), v.Replicas, v.Strategy, v.Canary,
		jsonCol(v.Health), jsonCol(v.Resources), v.DrainSecs, v.StopGrace, jsonCol(v.Command), b2i(v.Stateful), jsonCol(v.Volumes),
		b2i(v.VolumeOverlap), jsonCol(v.DuckDB), buildCol(v.Build), productionDeploy(v.ProductionDeploy), v.Integration, b2i(v.InstanceAddressing), regionsCol(v.DeploymentRegions), serviceKind(v.Kind), autoscaleCol(v.Autoscale), scaleToZeroCol(v.ScaleToZero), otelCol(v.OTel), staticConfigCol(v.Static), staticDeadline(v), v.User, jsonCol(v.Entrypoint), s.org, v.ID)
	return affected(res, err, "service")
}

// DeleteService removes the service with its domains, deployments, instances (cascade) and its
// service-specific variables.
func (s *orgStore) DeleteService(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM metrics WHERE org_id = ? AND instance_id IN
			(SELECT id FROM instances WHERE org_id = ? AND service_id = ?)`, t.org, t.org, id); err != nil {
			return err
		}
		if _, err := t.d.q.ExecContext(ctx, dropQueueBinding(t.d.pg), id, t.org); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM services WHERE org_id = ? AND id = ?`, t.org, id)
		if err := affected(res, err, "service"); err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `DELETE FROM variables WHERE org_id = ? AND service_id = ?`, t.org, id)
		return err
	})
}

func (s *orgStore) MarkServiceDeleting(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE services SET deleting_at = ? WHERE org_id = ? AND id = ? AND deleting_at = 0`, ts(now()), s.org, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err := s.Service(ctx, id) // already marked, or not this org's
		return err
	}
	return nil
}

func (s *orgStore) SetServicePaused(ctx context.Context, id string, at time.Time) error {
	q := `UPDATE services SET paused_at = ?`
	if at.IsZero() {
		q += `, static_expired_at = NULL`
	} else {
		q += `, sleeping_at = 0`
	}
	res, err := s.d.q.ExecContext(ctx, q+` WHERE org_id = ? AND id = ?`, ts(at), s.org, id)
	return affected(res, err, "service")
}

func (s *orgStore) SetServiceSleeping(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE services SET sleeping_at = ? WHERE org_id = ? AND id = ?`, ts(at), s.org, id)
	return affected(res, err, "service")
}

func (s *orgStore) UpdateServiceLastActive(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE services SET last_active_at = CASE WHEN last_active_at < ? THEN ? ELSE last_active_at END WHERE org_id = ? AND id = ?`,
		ts(at), ts(at), s.org, id)
	return affected(res, err, "service")
}

func (s *orgStore) CountServices(ctx context.Context) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM services WHERE org_id = ?`, s.org).Scan(&n)
	return n, err
}

// ---- variables ----

const variableCols = `id, org_id, project_id, environment_id, service_id, key, ciphertext, nonce, last4, build_time, updated_by, updated_at`

func scanVariable(s scanner) (*core.Variable, error) {
	var v core.Variable
	var bt int
	var up int64
	if err := s.Scan(&v.ID, &v.OrgID, &v.ProjectID, &v.EnvironmentID, &v.ServiceID, &v.Key, &v.Ciphertext, &v.Nonce, &v.Last4, &bt, &v.UpdatedBy, &up); err != nil {
		return nil, err
	}
	v.BuildTime, v.UpdatedAt = bt == 1, fromTS(up)
	return &v, nil
}

// SetVariable upserts by (environment, service, key). The environment (and service, when set)
// must belong to this org and the same project; v.ProjectID is taken from the environment and
// must match if already set (it is part of the ciphertext's AAD). v.ID is ignored on input and
// set to the row's id (the existing one on update).
func (s *orgStore) SetVariable(ctx context.Context, v *core.Variable) error {
	if v.Key == "" || len(v.Nonce) == 0 || v.Ciphertext == nil {
		return fmt.Errorf("variable: key and ciphertext required: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		var envProjectID string
		if err := t.d.q.QueryRowContext(ctx, `SELECT project_id FROM environments WHERE org_id = ? AND id = ?`, t.org, v.EnvironmentID).Scan(&envProjectID); err != nil {
			return mapErr(err, "environment")
		}
		if v.ProjectID != "" && v.ProjectID != envProjectID {
			return fmt.Errorf("variable: project does not match environment: %w", core.ErrInvalid)
		}
		if v.ServiceID != "" {
			var svcProjectID string
			if err := t.d.q.QueryRowContext(ctx, `SELECT project_id FROM services WHERE org_id = ? AND id = ?`, t.org, v.ServiceID).Scan(&svcProjectID); err != nil {
				return mapErr(err, "service")
			}
			if svcProjectID != envProjectID {
				return fmt.Errorf("variable: service %s: %w", v.ServiceID, core.ErrNotFound)
			}
		}
		v.OrgID, v.ProjectID = t.org, envProjectID
		// Identity is (environment, service, key); a caller-supplied id is never trusted.
		v.ID = ids.New(ids.Variable)
		if v.UpdatedAt.IsZero() {
			v.UpdatedAt = now()
		}
		err := t.d.q.QueryRowContext(ctx, `INSERT INTO variables(`+variableCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(environment_id, service_id, key) DO UPDATE SET ciphertext=excluded.ciphertext, nonce=excluded.nonce,
			last4=excluded.last4, build_time=excluded.build_time, updated_by=excluded.updated_by, updated_at=excluded.updated_at
			RETURNING id`,
			v.ID, t.org, v.ProjectID, v.EnvironmentID, v.ServiceID, v.Key, v.Ciphertext, v.Nonce, v.Last4, b2i(v.BuildTime), v.UpdatedBy, ts(v.UpdatedAt)).
			Scan(&v.ID)
		return mapErr(err, "variable")
	})
}

func (s *orgStore) Variable(ctx context.Context, id string) (*core.Variable, error) {
	v, err := scanVariable(s.d.q.QueryRowContext(ctx, `SELECT `+variableCols+` FROM variables WHERE org_id = ? AND id = ?`, s.org, id))
	return v, mapErr(err, "variable")
}

func (s *orgStore) Variables(ctx context.Context, environmentID string) ([]core.Variable, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+variableCols+` FROM variables WHERE org_id = ? AND environment_id = ? ORDER BY key, service_id`, s.org, environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Variable
	for rows.Next() {
		v, err := scanVariable(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteVariable(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM variables WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "variable")
}

// ---- domains ----

const domainCols = `id, org_id, service_id, environment_id, hostname, generated, cert_status, cert_error, created_at, storage_bucket, storage_endpoint, storage_custom, dns_state, dns_auto`

func scanDomain(s scanner) (*core.Domain, error) {
	var d core.Domain
	var gen int
	var created int64
	var dnsState, dnsAuto string
	if err := s.Scan(&d.ID, &d.OrgID, &d.ServiceID, &d.EnvironmentID, &d.Hostname, &gen, &d.CertStatus, &d.CertError, &created, &d.StorageBucket, &d.StorageEndpoint, &d.StorageCustom, &dnsState, &dnsAuto); err != nil {
		return nil, err
	}
	d.Generated, d.CreatedAt = gen == 1, fromTS(created)
	if dnsState != "" {
		var st core.DomainDNS
		// A malformed row only loses the cached verification; the next check rewrites it.
		if json.Unmarshal([]byte(dnsState), &st) == nil {
			d.DNS = &st
		}
	}
	if dnsAuto != "" {
		var st core.DomainDNSAuto
		// Same as dns_state: a malformed row is rewritten by the next pass.
		if json.Unmarshal([]byte(dnsAuto), &st) == nil {
			d.DNSAuto = &st
		}
	}
	return &d, nil
}

func domainDNSAutoJSON(st *core.DomainDNSAuto) (string, error) {
	if st == nil {
		return "", nil
	}
	b, err := json.Marshal(st)
	return string(b), err
}

func domainDNSJSON(st *core.DomainDNS) (string, error) {
	if st == nil {
		return "", nil
	}
	b, err := json.Marshal(st)
	return string(b), err
}

func queryDomains(ctx context.Context, q querier, query string, args ...any) ([]core.Domain, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Domain
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// svcEnv loads a service and an environment of this org and checks they share a project.
func (s *orgStore) svcEnv(ctx context.Context, serviceID, envID string) (*core.Service, *core.Environment, error) {
	svc, err := s.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	env, err := s.Environment(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	if env.ProjectID != svc.ProjectID {
		return nil, nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	return svc, env, nil
}

func (s *orgStore) CreateDomain(ctx context.Context, d *core.Domain) error {
	if d.ID == "" {
		d.ID = ids.New(ids.Domain)
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now()
	}
	if d.CertStatus == "" {
		d.CertStatus = "pending"
	}
	d.OrgID = s.org
	d.Hostname = strings.ToLower(d.Hostname)
	return s.tx(ctx, func(t *orgStore) error {
		if _, _, err := t.svcEnv(ctx, d.ServiceID, d.EnvironmentID); err != nil {
			return err
		}
		dnsState, err := domainDNSJSON(d.DNS)
		if err != nil {
			return err
		}
		dnsAuto, err := domainDNSAutoJSON(d.DNSAuto)
		if err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO domains(`+domainCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, t.org, d.ServiceID, d.EnvironmentID, d.Hostname, b2i(d.Generated), d.CertStatus, d.CertError, ts(d.CreatedAt), d.StorageBucket, b2i(d.StorageEndpoint), b2i(d.StorageCustom), dnsState, dnsAuto)
		return mapErr(err, "domain")
	})
}

// Domains lists an org's domains; empty serviceID or environmentID matches all in the org.
func (s *orgStore) Domain(ctx context.Context, id string) (*core.Domain, error) {
	doms, err := queryDomains(ctx, s.d.q, `SELECT `+domainCols+` FROM domains WHERE org_id = ? AND id = ?`, s.org, id)
	if err != nil {
		return nil, err
	}
	if len(doms) == 0 {
		return nil, fmt.Errorf("domain: %w", core.ErrNotFound)
	}
	return &doms[0], nil
}

func (s *orgStore) Domains(ctx context.Context, serviceID, environmentID string) ([]core.Domain, error) {
	q := `SELECT ` + domainCols + ` FROM domains WHERE org_id = ?`
	args := []any{s.org}
	if serviceID != "" {
		q += ` AND service_id = ?`
		args = append(args, serviceID)
	}
	if environmentID != "" {
		q += ` AND environment_id = ?`
		args = append(args, environmentID)
	}
	return queryDomains(ctx, s.d.q, q+` ORDER BY created_at, id`, args...)
}

func (s *orgStore) ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error) {
	return queryDomains(ctx, s.d.q, `SELECT `+domainCols+` FROM domains WHERE org_id = ? AND `+projectServices+` ORDER BY created_at, id`,
		s.org, s.org, projectID)
}

// UpdateDomain updates certificate status fields only.
func (s *orgStore) UpdateDomain(ctx context.Context, d *core.Domain) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE domains SET cert_status = ?, cert_error = ? WHERE org_id = ? AND id = ?`,
		d.CertStatus, d.CertError, s.org, d.ID)
	return affected(res, err, "domain")
}

// UpdateDomainDNS stores the last DNS verification of one of this org's domains. It is separate
// from UpdateDomain so the DNS verifier and the certificate sync never overwrite each other's
// fields with a stale copy of the row.
func (s *orgStore) UpdateDomainDNS(ctx context.Context, id string, st *core.DomainDNS) error {
	dnsState, err := domainDNSJSON(st)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE domains SET dns_state = ? WHERE org_id = ? AND id = ?`, dnsState, s.org, id)
	return affected(res, err, "domain")
}

// UpdateDomainDNSAuto stores the automatic DNS record state; UpdateDomain never writes it.
func (s *orgStore) UpdateDomainDNSAuto(ctx context.Context, id string, st *core.DomainDNSAuto) error {
	v, err := domainDNSAutoJSON(st)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE domains SET dns_auto = ? WHERE org_id = ? AND id = ?`, v, s.org, id)
	return affected(res, err, "domain")
}

func (s *orgStore) OwnedDNSRecords(ctx context.Context) ([]store.OwnedDNSRecord, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, hostname, provider_id, zone, type, value, record_id, created_at
		FROM domain_dns_records WHERE org_id = ? ORDER BY created_at, record_id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OwnedDNSRecord
	for rows.Next() {
		var r store.OwnedDNSRecord
		var created int64
		if err := rows.Scan(&r.OrgID, &r.Hostname, &r.ProviderID, &r.Zone, &r.Type, &r.Value, &r.RecordID, &created); err != nil {
			return nil, err
		}
		r.CreatedAt = fromTS(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *orgStore) AddOwnedDNSRecord(ctx context.Context, r *store.OwnedDNSRecord) error {
	r.OrgID = s.org
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO domain_dns_records(org_id, hostname, provider_id, zone, type, value, record_id, created_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(org_id, provider_id, record_id) DO UPDATE SET hostname = excluded.hostname, zone = excluded.zone,
			type = excluded.type, value = excluded.value, created_at = excluded.created_at`,
		s.org, r.Hostname, r.ProviderID, r.Zone, r.Type, r.Value, r.RecordID, ts(r.CreatedAt))
	return mapErr(err, "dns record")
}

func (s *orgStore) DeleteOwnedDNSRecord(ctx context.Context, providerID, recordID string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM domain_dns_records WHERE org_id = ? AND provider_id = ? AND record_id = ?`, s.org, providerID, recordID)
	return err
}

func (s *orgStore) DeleteDomain(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM domains WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "domain")
}

// ---- deployments ----

const deploymentCols = `id, org_id, project_id, service_id, environment_id, status, trigger, commit_sha, commit_message, image, rollback_of,
	error, created_by, created_at, started_at, finished_at, logs_pruned, build_executor, image_arch, writer, override_reason, awaiting_since,
	static_bundle_id, static_bundle_sha256, static_bundle_size, static_file_count, static_storage_backend, static_storage_key, static_rules_json`

func scanDeployment(s scanner) (*core.Deployment, error) {
	var d core.Deployment
	var status, staticBackend string
	var c, st, fin, pruned, awaiting int64
	if err := s.Scan(&d.ID, &d.OrgID, &d.ProjectID, &d.ServiceID, &d.EnvironmentID, &status, &d.Trigger, &d.CommitSHA, &d.CommitMessage,
		&d.Image, &d.RollbackOf, &d.Error, &d.CreatedBy, &c, &st, &fin, &pruned, &d.BuildExecutor, &d.ImageArch, &d.Writer, &d.OverrideReason, &awaiting,
		&d.StaticBundleID, &d.StaticBundleSHA256, &d.StaticBundleSize, &d.StaticFileCount, &staticBackend, &d.StaticStorageKey, &d.StaticRulesJSON); err != nil {
		return nil, err
	}
	d.Status, d.CreatedAt, d.StartedAt, d.FinishedAt = core.DeployStatus(status), fromTS(c), fromTS(st), fromTS(fin)
	d.StaticStorageBackend = core.StaticStorageBackend(staticBackend)
	d.LogsPruned = pruned != 0
	if awaiting != 0 && d.Status == core.DeployQueued {
		d.AwaitingApproval, d.AwaitingSince = true, fromTS(awaiting)
	}
	return &d, nil
}

func (s *orgStore) CreateDeployment(ctx context.Context, d *core.Deployment) error {
	if d.ID == "" {
		d.ID = ids.New(ids.Deployment)
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now()
	}
	if d.Status == "" {
		d.Status = core.DeployQueued
	}
	d.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		svc, env, err := t.svcEnv(ctx, d.ServiceID, d.EnvironmentID)
		if err != nil {
			return err
		}
		shared := false
		if svc.Source.Type == core.SourceDatabase && svc.Platform == "" && env.Kind == core.EnvPreview {
			if p, err := t.PreviewDatabase(ctx, svc.ID); err == nil {
				shared = p.Mode == store.PreviewDatabaseShared
			} else if !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
		if env.CapabilityScope && svc.Platform != core.PlatformD2 && !shared {
			return core.ErrNotFound
		}
		if (svc.Platform == core.PlatformD2 || shared) && env.Kind == core.EnvPreview && !env.CapabilityScope {
			return core.ErrConflict // previews share the capability scope's database
		}
		if svc.Deleting {
			return fmt.Errorf("service %s is being deleted: %w", d.ServiceID, core.ErrNotFound)
		}
		if svc.Paused {
			return fmt.Errorf("service %s: %w", d.ServiceID, core.ErrServicePaused)
		}
		if svc.Source.WorkerApp() {
			// A Git app builds commits: a manual deployment without one builds the branch head;
			// anything automatic keeps the live commit rather than publishing unreviewed pushes.
			if d.CommitSHA == "" && d.Trigger != "manual" {
				live, err := t.LiveDeployment(ctx, svc.ID, d.EnvironmentID)
				if err != nil {
					return err
				}
				if live.CommitSHA == "" {
					return fmt.Errorf("Git Worker has no live commit to restart: %w", core.ErrConflict)
				}
				d.CommitSHA = live.CommitSHA
			}
		} else if svc.Source.Type == core.SourceWorker {
			// Automatic restarts must preserve the deployed version, never publish a draft.
			if d.CommitSHA == "" {
				live, err := t.LiveDeployment(ctx, svc.ID, d.EnvironmentID)
				if err != nil {
					return fmt.Errorf("Worker deployment requires a source revision: %w", core.ErrInvalid)
				}
				d.CommitSHA = live.CommitSHA
			}
			doc, err := t.WorkerRevision(ctx, svc.ProjectID, d.CommitSHA)
			if err != nil {
				return err
			}
			if doc.ServiceID != svc.ID {
				return core.ErrNotFound
			}
		}
		if d.RollbackOf != "" {
			if _, err := t.Deployment(ctx, d.RollbackOf); err != nil {
				return err
			}
		}
		d.ProjectID = svc.ProjectID
		// The executor is fixed now: a later settings change never moves a build in flight.
		// Deployments of an existing image (rollback, redeploy, failover) build nothing.
		d.BuildExecutor = svc.ExecutorFor(d)
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO deployments(`+deploymentCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, t.org, d.ProjectID, d.ServiceID, d.EnvironmentID, d.Status, d.Trigger, d.CommitSHA, d.CommitMessage, d.Image, d.RollbackOf,
			d.Error, d.CreatedBy, ts(d.CreatedAt), ts(d.StartedAt), ts(d.FinishedAt), b2i(d.LogsPruned), d.BuildExecutor, d.ImageArch, d.Writer, d.OverrideReason, ts(d.AwaitingSince),
			d.StaticBundleID, d.StaticBundleSHA256, d.StaticBundleSize, d.StaticFileCount, string(d.StaticStorageBackend), d.StaticStorageKey, d.StaticRulesJSON)
		return mapErr(err, "deployment")
	})
}

func (s *orgStore) Deployment(ctx context.Context, id string) (*core.Deployment, error) {
	d, err := scanDeployment(s.d.q.QueryRowContext(ctx, `SELECT `+deploymentCols+` FROM deployments WHERE org_id = ? AND id = ?`, s.org, id))
	return d, mapErr(err, "deployment")
}

// Deployments lists newest first; environmentID "" means all; limit <= 0 means 50.
func (s *orgStore) Deployments(ctx context.Context, serviceID, environmentID string, limit int) ([]core.Deployment, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT ` + deploymentCols + ` FROM deployments WHERE org_id = ? AND service_id = ?`
	args := []any{s.org, serviceID}
	if environmentID != "" {
		q += ` AND environment_id = ?`
		args = append(args, environmentID)
	}
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, q+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// UpdateDeploymentStatus is a CAS on status. It returns ErrNotFound for unknown ids and
// ErrConflict when the current status is not `from`. started_at is set on the first move to
// building/starting, finished_at on a terminal status; errMsg, when set, replaces the error.
// Leaving live (superseded, rolled back) keeps finished_at: it is when the deployment finished
// deploying, not when its successor took over.
func (s *orgStore) UpdateDeploymentStatus(ctx context.Context, id string, from, to core.DeployStatus, errMsg string, at time.Time) error {
	if at.IsZero() {
		at = now()
	}
	started := to == core.DeployDispatching || to == core.DeployBuilding || to == core.DeployStarting
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE deployments SET status = ?,
			error = CASE WHEN ? <> '' THEN ? ELSE error END,
			started_at = CASE WHEN ? <> 0 AND started_at = 0 THEN ? ELSE started_at END,
			finished_at = CASE WHEN ? <> 0 THEN ? ELSE finished_at END
			WHERE org_id = ? AND id = ? AND status = ?`,
			to, errMsg, errMsg, b2i(started), ts(at), b2i(to.Terminal() && from != core.DeployLive), ts(at), t.org, id, from)
		if err != nil {
			return mapErr(err, "deployment")
		}
		if n, _ := res.RowsAffected(); n == 1 {
			if to.Terminal() {
				d, err := t.Deployment(ctx, id)
				if err != nil {
					return err
				}
				svc, err := t.Service(ctx, d.ServiceID)
				if err != nil {
					return err
				}
				if svc.Source.Type == core.SourceWorker {
					return t.pruneWorkerVersions(ctx, svc.ProjectID)
				}
			}
			return nil
		}
		if _, err := t.Deployment(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("deployment %s is not %s: %w", id, from, core.ErrConflict)
	})
}

func (s *orgStore) SetDeploymentImage(ctx context.Context, id, image, commitSHA, commitMsg string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE deployments SET image = ?, commit_sha = ?, commit_message = ? WHERE org_id = ? AND id = ?`,
		image, commitSHA, commitMsg, s.org, id)
	return affected(res, err, "deployment")
}

func (s *orgStore) SetDeploymentArch(ctx context.Context, id, arch string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE deployments SET image_arch = ? WHERE org_id = ? AND id = ?`, arch, s.org, id)
	return affected(res, err, "deployment")
}

func (s *orgStore) SetDeploymentWriter(ctx context.Context, id, writer string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE deployments SET writer = ? WHERE org_id = ? AND id = ?`, writer, s.org, id)
	return affected(res, err, "deployment")
}

func (s *orgStore) LiveDeployment(ctx context.Context, serviceID, environmentID string) (*core.Deployment, error) {
	d, err := scanDeployment(s.d.q.QueryRowContext(ctx, `SELECT `+deploymentCols+` FROM deployments
		WHERE org_id = ? AND service_id = ? AND environment_id = ? AND status = 'live' ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		s.org, serviceID, environmentID))
	return d, mapErr(err, "live deployment")
}

// projectServices limits a query to the services of one project of the org.
const projectServices = `service_id IN (SELECT id FROM services WHERE org_id = ? AND project_id = ?)`

func (s *orgStore) ProjectLatestDeployments(ctx context.Context, projectID string) ([]core.Deployment, error) {
	return s.newestDeployments(ctx, "s.project_id = ?", "", s.org, projectID)
}

func (s *orgStore) ProjectLiveDeployments(ctx context.Context, projectID string) ([]core.Deployment, error) {
	return s.newestDeployments(ctx, "s.project_id = ?", ` AND d.status = 'live'`, s.org, projectID)
}

func (s *orgStore) OrgLatestDeployments(ctx context.Context) ([]core.Deployment, error) {
	return s.newestDeployments(ctx, "1 = 1", "", s.org)
}

func (s *orgStore) OrgLiveDeployments(ctx context.Context) ([]core.Deployment, error) {
	return s.newestDeployments(ctx, "1 = 1", ` AND d.status = 'live'`, s.org)
}

// newestDeployments picks the newest deployment per (service, environment) in the order of
// Deployments and LiveDeployment (created_at, then insertion). Deployments are never pruned,
// so each pair is one seek on deployments_org rather than a ranking of the whole history.
func (s *orgStore) newestDeployments(ctx context.Context, scope, filter string, args ...any) ([]core.Deployment, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+deploymentCols+` FROM deployments WHERE rowid IN (
		SELECT (SELECT d.rowid FROM deployments d
			WHERE d.org_id = s.org_id AND d.service_id = s.id AND d.environment_id = e.id`+filter+`
			ORDER BY d.created_at DESC, d.rowid DESC LIMIT 1)
		FROM services s JOIN environments e ON e.org_id = s.org_id AND e.project_id = s.project_id
		WHERE s.org_id = ? AND `+scope+`
	) ORDER BY service_id, environment_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *orgStore) AddDeployEvent(ctx context.Context, e *core.DeployEvent) error {
	if e.At.IsZero() {
		e.At = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		if d, err := t.Deployment(ctx, e.DeploymentID); err != nil || d.LogsPruned {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO deploy_events(org_id, deployment_id, at, status, message) VALUES (?,?,?,?,?)`,
			t.org, e.DeploymentID, ts(e.At), e.Status, e.Message)
		return mapErr(err, "deploy event")
	})
}

func (s *orgStore) DeployEvents(ctx context.Context, deploymentID string) ([]core.DeployEvent, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT deployment_id, at, status, message FROM deploy_events WHERE org_id = ? AND deployment_id = ? ORDER BY seq`,
		s.org, deploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.DeployEvent
	for rows.Next() {
		var e core.DeployEvent
		var at int64
		var status string
		if err := rows.Scan(&e.DeploymentID, &at, &status, &e.Message); err != nil {
			return nil, err
		}
		e.At, e.Status = fromTS(at), core.DeployStatus(status)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AppendBuildLog appends and keeps only the last BuildLogCap bytes.
func (s *orgStore) AppendBuildLog(ctx context.Context, deploymentID string, chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	write := func(t *orgStore) error {
		var res sql.Result
		var err error
		if len(chunk) >= BuildLogCap {
			buf := chunk[len(chunk)-BuildLogCap:]
			res, err = t.d.q.ExecContext(ctx, `INSERT INTO build_logs(deployment_id, org_id, log)
				SELECT id, org_id, ? FROM deployments WHERE org_id = ? AND id = ? AND logs_pruned = 0
				ON CONFLICT(deployment_id) DO UPDATE SET log = excluded.log
				WHERE build_logs.org_id = excluded.org_id`, buf, t.org, deploymentID)
		} else if t.d.pg {
			res, err = t.d.q.ExecContext(ctx, `INSERT INTO build_logs(deployment_id, org_id, log)
				SELECT id, org_id, ? FROM deployments WHERE org_id = ? AND id = ? AND logs_pruned = 0
				ON CONFLICT(deployment_id) DO UPDATE SET log = CASE
					WHEN octet_length(build_logs.log) + octet_length(excluded.log) > ?
					THEN substring(build_logs.log || excluded.log FROM CAST(octet_length(build_logs.log) + octet_length(excluded.log) - ? + 1 AS integer))
					ELSE build_logs.log || excluded.log
				END
				WHERE build_logs.org_id = excluded.org_id`, chunk, t.org, deploymentID, BuildLogCap, BuildLogCap)
		} else {
			// SQLite concatenates BLOBs byte-for-byte with || under UTF-8 DB encoding; CAST back
			// to BLOB before length/substr so byte lengths and arbitrary bytes (incl. NUL) stay exact.
			res, err = t.d.q.ExecContext(ctx, `INSERT INTO build_logs(deployment_id, org_id, log)
				SELECT id, org_id, ? FROM deployments WHERE org_id = ? AND id = ? AND logs_pruned = 0
				ON CONFLICT(deployment_id) DO UPDATE SET log = CASE
					WHEN length(CAST(build_logs.log AS BLOB)) + length(CAST(excluded.log AS BLOB)) > ?
					THEN substr(CAST(build_logs.log || excluded.log AS BLOB), length(CAST(build_logs.log AS BLOB)) + length(CAST(excluded.log AS BLOB)) - ? + 1)
					ELSE CAST(build_logs.log || excluded.log AS BLOB)
				END
				WHERE build_logs.org_id = excluded.org_id`, chunk, t.org, deploymentID, BuildLogCap, BuildLogCap)
		}
		if err != nil {
			return mapErr(err, "build log")
		}
		if n, rerr := res.RowsAffected(); rerr == nil && n > 0 {
			return nil
		}
		// Either the deployment does not belong to this org (ErrNotFound) or its logs were already pruned (no-op).
		var pruned int
		if err := t.d.q.QueryRowContext(ctx, `SELECT logs_pruned FROM deployments WHERE org_id = ? AND id = ?`, t.org, deploymentID).Scan(&pruned); err != nil {
			return mapErr(err, "deployment")
		}
		return nil
	}
	if s.d.pg {
		// Serialize with PruneDeploymentLogs under PostgreSQL READ COMMITTED.
		return s.tx(ctx, write)
	}
	return write(s)
}

// BuildLog returns ErrNotFound for unknown deployments and an empty log if none was written.
func (s *orgStore) BuildLog(ctx context.Context, deploymentID string) ([]byte, error) {
	if _, err := s.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	var log []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT log FROM build_logs WHERE org_id = ? AND deployment_id = ?`, s.org, deploymentID).Scan(&log)
	if err == sql.ErrNoRows {
		return []byte{}, nil
	}
	return log, err
}

// ---- instances ----

const instanceCols = `id, org_id, deployment_id, service_id, environment_id, node_id, container_id, backend_addr, state, weight, created_at, resources, member, dns_code, service_dns_label, extra_backends, kind, healthcheck, grpc_service, health_reason`

func queryInstances(ctx context.Context, q querier, query string, args ...any) ([]core.Instance, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Instance
	for rows.Next() {
		var i core.Instance
		var state string
		var created int64
		var resources sql.NullString
		var extra, kind string
		var healthcheck int
		if err := rows.Scan(&i.ID, &i.OrgID, &i.DeploymentID, &i.ServiceID, &i.EnvironmentID, &i.NodeID, &i.ContainerID, &i.BackendAddr,
			&state, &i.Weight, &created, &resources, &i.Member, &i.DNSCode, &i.ServiceDNSLabel, &extra, &kind, &healthcheck, &i.GRPCService, &i.HealthReason); err != nil {
			return nil, err
		}
		i.Kind, i.Healthcheck = core.ServiceKind(kind), healthcheck == 1
		if extra != "" {
			if err := json.Unmarshal([]byte(extra), &i.ExtraBackends); err != nil {
				return nil, fmt.Errorf("read instance extra backends: %w", err)
			}
		}
		if resources.Valid {
			if err := json.Unmarshal([]byte(resources.String), &i.Resources); err != nil {
				return nil, fmt.Errorf("read instance resources: %w", err)
			}
		}
		i.State, i.CreatedAt = core.InstanceState(state), fromTS(created)
		out = append(out, i)
	}
	return out, rows.Err()
}

// CreateInstance takes service and environment from the deployment.
func (s *orgStore) CreateInstance(ctx context.Context, i *core.Instance) error {
	if i.ID == "" {
		i.ID = ids.New(ids.Instance)
	}
	if i.CreatedAt.IsZero() {
		i.CreatedAt = now()
	}
	if i.State == "" {
		i.State = core.InstanceStarting
	}
	i.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		d, err := t.Deployment(ctx, i.DeploymentID)
		if err != nil {
			return err
		}
		i.ServiceID, i.EnvironmentID = d.ServiceID, d.EnvironmentID
		var resources any
		if i.Resources != nil {
			b, err := json.Marshal(i.Resources)
			if err != nil {
				return err
			}
			resources = string(b)
		}
		extra, err := extraBackendsJSON(i.ExtraBackends)
		if err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO instances(`+instanceCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			i.ID, t.org, i.DeploymentID, i.ServiceID, i.EnvironmentID, i.NodeID, i.ContainerID, i.BackendAddr, i.State, i.Weight, ts(i.CreatedAt), resources, i.Member, i.DNSCode, i.ServiceDNSLabel, extra,
			string(i.Kind), b2i(i.Healthcheck), i.GRPCService, i.HealthReason)
		return mapErr(err, "instance")
	})
}

func (s *orgStore) UpdateInstance(ctx context.Context, i *core.Instance) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE instances SET node_id = ?, container_id = ?, backend_addr = ?, state = ?, weight = ? WHERE org_id = ? AND id = ?`,
		i.NodeID, i.ContainerID, i.BackendAddr, i.State, i.Weight, s.org, i.ID)
	return affected(res, err, "instance")
}

func (s *orgStore) UpdateInstanceAddr(ctx context.Context, id, containerID, backendAddr string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE instances SET container_id = CASE WHEN ? = '' THEN container_id ELSE ? END, backend_addr = ?
		WHERE org_id = ? AND id = ?`, containerID, containerID, backendAddr, s.org, id)
	return affected(res, err, "instance")
}

func (s *orgStore) UpdateInstanceExtraBackends(ctx context.Context, id string, addrs map[int]string) error {
	extra, err := extraBackendsJSON(addrs)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE instances SET extra_backends = ? WHERE org_id = ? AND id = ?`, extra, s.org, id)
	return affected(res, err, "instance")
}

func extraBackendsJSON(m map[int]string) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func (s *orgStore) SetInstanceHealthReason(ctx context.Context, id, reason string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE instances SET health_reason = ? WHERE org_id = ? AND id = ?`, reason, s.org, id)
	return affected(res, err, "instance")
}

func (s *orgStore) UpdateInstanceRouting(ctx context.Context, id string, from, to core.InstanceState, weight int) error {
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE instances SET state = ?, weight = ? WHERE org_id = ? AND id = ? AND (? = '' OR state = ?)`,
			to, weight, t.org, id, from, from)
		if err != nil {
			return mapErr(err, "instance")
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		var one int
		if err := t.d.q.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE org_id = ? AND id = ?`, t.org, id).Scan(&one); err != nil {
			return mapErr(err, "instance")
		}
		return fmt.Errorf("instance %s is not %s: %w", id, from, core.ErrConflict)
	})
}

func (s *orgStore) UpdateInstanceIfState(ctx context.Context, i *core.Instance, from core.InstanceState) error {
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE instances SET node_id = ?, container_id = ?, backend_addr = ?, state = ?, weight = ? WHERE org_id = ? AND id = ? AND state = ?`,
			i.NodeID, i.ContainerID, i.BackendAddr, i.State, i.Weight, t.org, i.ID, from)
		if err != nil {
			return mapErr(err, "instance")
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		var one int
		if err := t.d.q.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE org_id = ? AND id = ?`, t.org, i.ID).Scan(&one); err != nil {
			return mapErr(err, "instance")
		}
		return fmt.Errorf("instance %s is not %s: %w", i.ID, from, core.ErrConflict)
	})
}

func (s *orgStore) Instance(ctx context.Context, id string) (*core.Instance, error) {
	l, err := queryInstances(ctx, s.d.q, `SELECT `+instanceCols+` FROM instances WHERE org_id = ? AND id = ?`, s.org, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, mapErr(sql.ErrNoRows, "instance")
	}
	return &l[0], nil
}

func (s *orgStore) Instances(ctx context.Context, deploymentID string) ([]core.Instance, error) {
	return queryInstances(ctx, s.d.q, `SELECT `+instanceCols+` FROM instances WHERE org_id = ? AND deployment_id = ? ORDER BY created_at, id`, s.org, deploymentID)
}

// ServiceInstances returns the service's instances in the environment that are not stopped or
// failed.
func (s *orgStore) ServiceInstances(ctx context.Context, serviceID, environmentID string) ([]core.Instance, error) {
	return queryInstances(ctx, s.d.q, `SELECT `+instanceCols+` FROM instances WHERE org_id = ? AND service_id = ? AND environment_id = ?
		AND state IN ('starting','healthy','draining') ORDER BY created_at, id`, s.org, serviceID, environmentID)
}

func (s *orgStore) ProjectServiceInstances(ctx context.Context, projectID string) ([]core.Instance, error) {
	return queryInstances(ctx, s.d.q, `SELECT `+instanceCols+` FROM instances WHERE org_id = ? AND `+projectServices+`
		AND state IN ('starting','healthy','draining') ORDER BY created_at, id`, s.org, s.org, projectID)
}

// ---- metrics ----

func (s *orgStore) Metrics(ctx context.Context, instanceIDs []string, since time.Time) ([]store.MetricPoint, error) {
	if len(instanceIDs) == 0 {
		return nil, nil
	}
	args := []any{s.org, ts(since)}
	for _, id := range instanceIDs {
		args = append(args, id)
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, instance_id, node_id, at, cpu_milli, memory_mb, net_rx_bytes, net_tx_bytes FROM metrics
		WHERE org_id = ? AND at >= ? AND instance_id IN (`+placeholders(len(instanceIDs))+`) ORDER BY instance_id, at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.MetricPoint
	for rows.Next() {
		var p store.MetricPoint
		var at int64
		if err := rows.Scan(&p.OrgID, &p.InstanceID, &p.NodeID, &at, &p.CPUMilli, &p.MemoryMB, &p.NetRxBytes, &p.NetTxBytes); err != nil {
			return nil, err
		}
		p.At = fromTS(at)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- audit ----

func (s *orgStore) Audit(ctx context.Context, e *core.AuditEntry) error {
	if e.ID == "" {
		e.ID = ids.New(ids.Audit)
	}
	if e.At.IsZero() {
		e.At = now()
	}
	e.OrgID = s.org
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO audit_log(id, org_id, actor_id, action, target, meta, at) VALUES (?,?,?,?,?,?,?)`,
		e.ID, s.org, e.ActorID, e.Action, e.Target, e.Meta, ts(e.At))
	return mapErr(err, "audit entry")
}

// AuditLog lists newest first (at, then rowid), strictly after the cursor; limit <= 0 means
// 50. Entries share a timestamp (one request audits several), so the cursor carries the last
// entry's id and ties are broken by that entry's rowid; an id from another org (or none)
// matches no ties.
func (s *orgStore) AuditLog(ctx context.Context, limit int, before store.AuditCursor) ([]core.AuditEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT id, org_id, actor_id, action, target, meta, at FROM audit_log WHERE org_id = ?`
	args := []any{s.org}
	switch {
	case before.At.IsZero():
	case before.ID == "":
		q += ` AND at < ?`
		args = append(args, ts(before.At))
	default:
		q += ` AND (at < ? OR (at = ? AND rowid < COALESCE((SELECT rowid FROM audit_log WHERE org_id = ? AND id = ?), -1)))`
		args = append(args, ts(before.At), ts(before.At), s.org, before.ID)
	}
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, q+` ORDER BY at DESC, rowid DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.AuditEntry
	for rows.Next() {
		var e core.AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &e.OrgID, &e.ActorID, &e.Action, &e.Target, &e.Meta, &at); err != nil {
			return nil, err
		}
		e.At = fromTS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- GitHub ----

func (s *orgStore) AddInstallation(ctx context.Context, g *core.GitHubInstallation) error {
	if g.ID == "" {
		g.ID = ids.New(ids.GitHubInst)
	}
	if g.CreatedAt.IsZero() {
		g.CreatedAt = now()
	}
	g.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO github_installations(id, org_id, installation_id, account_login, created_at) VALUES (?,?,?,?,?)`,
			g.ID, t.org, g.InstallationID, g.AccountLogin, ts(g.CreatedAt))
		return mapErr(err, "installation")
	})
}

func (s *orgStore) Installations(ctx context.Context) ([]core.GitHubInstallation, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, installation_id, account_login, created_at FROM github_installations WHERE org_id = ? ORDER BY created_at, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.GitHubInstallation
	for rows.Next() {
		var g core.GitHubInstallation
		var c int64
		if err := rows.Scan(&g.ID, &g.OrgID, &g.InstallationID, &g.AccountLogin, &c); err != nil {
			return nil, err
		}
		g.CreatedAt = fromTS(c)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *orgStore) ServicesByRepo(ctx context.Context, repo core.RepoRef) ([]core.Service, error) {
	if repo.Connection == "" {
		return s.queryServices(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? AND github_repo_id = ? AND git_connection_id = '' ORDER BY created_at, id`, s.org, repo.ID)
	}
	return s.queryServices(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? AND git_connection_id = ? AND git_repo_id = ? ORDER BY created_at, id`, s.org, repo.Connection, repo.ID)
}
