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

type systemStore struct{ d *DB }

var _ store.SystemStore = (*systemStore)(nil)

const userCols = `id, email, name, password_hash, created_at`

func scanUser(s scanner) (*core.User, error) {
	var u core.User
	var created int64
	if err := s.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &created); err != nil {
		return nil, err
	}
	u.CreatedAt = fromTS(created)
	return &u, nil
}

func (s *systemStore) CreateUser(ctx context.Context, u *core.User) error {
	if u.ID == "" {
		u.ID = ids.New(ids.User)
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now()
	}
	u.Email = strings.ToLower(strings.TrimSpace(u.Email))
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO users(`+userCols+`) VALUES (?,?,?,?,?)`,
		u.ID, u.Email, u.Name, u.PasswordHash, ts(u.CreatedAt))
	return mapErr(err, "user")
}

func (s *systemStore) UserByID(ctx context.Context, id string) (*core.User, error) {
	u, err := scanUser(s.d.q.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	return u, mapErr(err, "user")
}

func (s *systemStore) UserByEmail(ctx context.Context, email string) (*core.User, error) {
	// SQLite's email column is NOCASE; PostgreSQL has a unique index on lower(email) instead.
	where := `email = ?`
	if s.d.pg {
		where = `lower(email) = lower(?)`
	}
	u, err := scanUser(s.d.q.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE `+where, strings.TrimSpace(email)))
	return u, mapErr(err, "user")
}

func (s *systemStore) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *systemStore) CreateSession(ctx context.Context, tokenHash []byte, userID string, expires time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO sessions(token_hash, user_id, expires_at, created_at) VALUES (?,?,?,?)`,
		tokenHash, userID, ts(expires), ts(now()))
	return mapErr(err, "session")
}

func (s *systemStore) SessionUser(ctx context.Context, tokenHash []byte, at time.Time) (*core.User, error) {
	u, err := scanUser(s.d.q.QueryRowContext(ctx, `SELECT u.id, u.email, u.name, u.password_hash, u.created_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ? AND s.expires_at > ?`, tokenHash, ts(at)))
	return u, mapErr(err, "session")
}

func (s *systemStore) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return mapErr(err, "session")
}

func (s *systemStore) DeleteExpiredSessions(ctx context.Context, at time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, ts(at))
	return err
}

func (s *systemStore) CreateOrg(ctx context.Context, o *core.Org, ownerID string, key *core.OrgKey) error {
	if o.ID == "" {
		o.ID = ids.New(ids.Org)
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = now()
	}
	if key == nil || len(key.WrappedDEK) == 0 {
		return fmt.Errorf("org key required: %w", core.ErrInvalid)
	}
	return s.d.atomic(ctx, func(t *DB) error {
		if _, err := t.q.ExecContext(ctx, `INSERT INTO orgs(id, slug, name, created_at, max_services, max_memory_mb, max_cpu_milli, max_previews, max_static_sites, max_static_mb, max_public_ports, max_sandboxes, max_sandbox_cpu_milli, max_sandbox_memory_mb, max_paused_sandboxes, max_sandbox_storage_gb)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, o.ID, o.Slug, o.Name, ts(o.CreatedAt), o.MaxServices, o.MaxMemoryMB, o.MaxCPUMilli, o.MaxPreviews, o.MaxStaticSites, o.MaxStaticMB, o.MaxPublicPorts, o.MaxSandboxes, o.MaxSandboxCPUMilli, o.MaxSandboxMemoryMB, o.MaxPausedSandboxes, o.MaxSandboxStorageGB); err != nil {
			return mapErr(err, "org")
		}
		if _, err := t.q.ExecContext(ctx, `INSERT INTO memberships(org_id, user_id, role, access_scope, created_at) VALUES (?,?,?,?,?)`,
			o.ID, ownerID, core.RoleOwner, core.ScopeAllProjects, ts(o.CreatedAt)); err != nil {
			return mapErr(err, "membership")
		}
		key.OrgID = o.ID
		if key.CreatedAt.IsZero() {
			key.CreatedAt = o.CreatedAt
		}
		if _, err := t.q.ExecContext(ctx, `INSERT INTO org_keys(org_id, wrapped_dek, kek_version, created_at) VALUES (?,?,?,?)`,
			o.ID, key.WrappedDEK, key.KEKVersion, ts(key.CreatedAt)); err != nil {
			return mapErr(err, "org key")
		}
		return nil
	})
}

const orgCols = `o.id, o.slug, o.name, o.created_at, o.max_services, o.max_memory_mb, o.max_cpu_milli, o.max_previews, o.max_static_sites, o.max_static_mb, o.max_public_ports, o.max_sandboxes, o.max_sandbox_cpu_milli, o.max_sandbox_memory_mb, o.max_paused_sandboxes, o.max_sandbox_storage_gb, o.terminal_for_members, o.demo_sandbox_exempt`

func scanOrg(s scanner, extra ...any) (*core.Org, error) {
	var o core.Org
	var created int64
	dest := append([]any{&o.ID, &o.Slug, &o.Name, &created, &o.MaxServices, &o.MaxMemoryMB, &o.MaxCPUMilli, &o.MaxPreviews, &o.MaxStaticSites, &o.MaxStaticMB, &o.MaxPublicPorts, &o.MaxSandboxes, &o.MaxSandboxCPUMilli, &o.MaxSandboxMemoryMB, &o.MaxPausedSandboxes, &o.MaxSandboxStorageGB, &o.TerminalForMembers, &o.DemoSandboxExempt}, extra...)
	if err := s.Scan(dest...); err != nil {
		return nil, err
	}
	o.CreatedAt = fromTS(created)
	return &o, nil
}

func (s *systemStore) OrgsForUser(ctx context.Context, userID string) ([]core.Org, []core.Membership, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+orgCols+`, m.role, m.access_scope, m.created_at FROM memberships m JOIN orgs o ON o.id = m.org_id
		WHERE m.user_id = ? ORDER BY o.created_at, o.id`, userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var orgs []core.Org
	var ms []core.Membership
	for rows.Next() {
		var role, scope string
		var mcreated int64
		o, err := scanOrg(rows, &role, &scope, &mcreated)
		if err != nil {
			return nil, nil, err
		}
		orgs = append(orgs, *o)
		ms = append(ms, core.Membership{
			OrgID:       o.ID,
			UserID:      userID,
			Role:        core.NormalizeRole(core.Role(role)),
			AccessScope: core.NormalizeAccessScope(core.AccessScope(scope)),
			CreatedAt:   fromTS(mcreated),
		})
	}
	return orgs, ms, rows.Err()
}

func (s *systemStore) Membership(ctx context.Context, orgID, userID string) (*core.Membership, error) {
	var m core.Membership
	var role, scope string
	var created int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, user_id, role, access_scope, created_at FROM memberships WHERE org_id = ? AND user_id = ?`,
		orgID, userID).Scan(&m.OrgID, &m.UserID, &role, &scope, &created)
	if err != nil {
		return nil, mapErr(err, "membership")
	}
	m.Role = core.NormalizeRole(core.Role(role))
	m.AccessScope = core.NormalizeAccessScope(core.AccessScope(scope))
	m.CreatedAt = fromTS(created)
	return &m, nil
}

func (s *systemStore) OrgKey(ctx context.Context, orgID string) (*core.OrgKey, error) {
	var k core.OrgKey
	var created int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, wrapped_dek, kek_version, created_at FROM org_keys WHERE org_id = ?`, orgID).
		Scan(&k.OrgID, &k.WrappedDEK, &k.KEKVersion, &created)
	if err != nil {
		return nil, mapErr(err, "org key")
	}
	k.CreatedAt = fromTS(created)
	return &k, nil
}

// FirstOrgID returns the oldest org: the one created by /setup, whose owners are platform
// admins. Not part of store.SystemStore (yet); the API reaches it by type assertion.
func (s *systemStore) FirstOrgID(ctx context.Context) (string, error) {
	var id string
	err := s.d.q.QueryRowContext(ctx, `SELECT id FROM orgs ORDER BY created_at, rowid LIMIT 1`).Scan(&id)
	return id, mapErr(err, "org")
}

// ListOrgs returns every organization, sorted by name then id (T7: the platform admin UI's
// organization picker, GET /platform/orgs). Organizations are platform-wide and few; the API
// caller, not this query, enforces a safety limit.
func (s *systemStore) ListOrgs(ctx context.Context) ([]core.Org, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+orgCols+` FROM orgs o ORDER BY o.name, o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Org
	for rows.Next() {
		o, err := scanOrg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

func (s *systemStore) CreateJoinToken(ctx context.Context, t *core.JoinToken) error {
	if t.ID == "" {
		t.ID = ids.New(ids.JoinToken)
	}
	worker := true
	if t.Worker != nil {
		worker = *t.Worker
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO join_tokens(id, token_hash, ingress, expires_at, used_at, created_by,
		machine_id, ephemeral, worker, builder, runner, dedicated_ci, region, cost_tier) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.TokenHash, b2i(t.Ingress), ts(t.ExpiresAt), ts(t.UsedAt), t.CreatedBy,
		t.MachineID, b2i(t.Ephemeral), b2i(worker), b2i(t.Builder), b2i(t.Runner), b2i(t.DedicatedCI), t.Region, t.CostTier)
	return mapErr(err, "join token")
}

func (s *systemStore) UseJoinToken(ctx context.Context, tokenHash []byte, at time.Time) (*core.JoinToken, error) {
	var t core.JoinToken
	var ingress, ephemeral, worker, builder, runner, dedicatedCI int
	var exp, used int64
	err := s.d.q.QueryRowContext(ctx, `UPDATE join_tokens SET used_at = ? WHERE token_hash = ? AND used_at = 0 AND expires_at > ?
		RETURNING id, token_hash, ingress, expires_at, used_at, created_by,
		machine_id, ephemeral, worker, builder, runner, dedicated_ci, region, cost_tier`, ts(at), tokenHash, ts(at)).
		Scan(&t.ID, &t.TokenHash, &ingress, &exp, &used, &t.CreatedBy,
			&t.MachineID, &ephemeral, &worker, &builder, &runner, &dedicatedCI, &t.Region, &t.CostTier)
	if err != nil {
		return nil, mapErr(err, "join token")
	}
	w := worker == 1
	t.Ingress, t.ExpiresAt, t.UsedAt = ingress == 1, fromTS(exp), fromTS(used)
	t.Ephemeral, t.Worker, t.Builder, t.Runner, t.DedicatedCI = ephemeral == 1, &w, builder == 1, runner == 1, dedicatedCI == 1
	return &t, nil
}

// nodeWriteCols are what UpsertNode writes; the offline columns are SetNodeOffline's alone.
const nodeWriteCols = `id, name, status, ingress, worker, backend_ip, public_ip, mesh_relayed, runsc, version, cpu_milli, memory_mb, cert_serial, last_seen, created_at, warnings,
	external_allowlist, external_allowlist_error, external_ports, public_address, edge_proxy, edge_port, capacity_reported_at,
	arch, builder, cordoned, short_environment_dns, short_service_dns, container_engine, engine_version, tailscale_version,
	runner, dedicated_ci, ephemeral, machine_id, cost_tier`

const nodeCols = nodeWriteCols + `, offline_state, offline_error, offline_at, region, ingress_phase, ingress_error, ingress_backends, database_ingress`

func scanNode(s scanner) (*core.Node, error) {
	var n core.Node
	var status string
	var ingress, worker, relayed, runsc, extAllow, edge, builder, cordoned, dbIngress int
	var runner, dedicatedCI, ephemeral int
	var seen, created, reported, offlineAt int64
	var warnings, offlineState, backends string
	if err := s.Scan(&n.ID, &n.Name, &status, &ingress, &worker, &n.BackendIP, &n.PublicIP, &relayed, &runsc, &n.Version,
		&n.CPUMilli, &n.MemoryMB, &n.CertSerial, &seen, &created, &warnings,
		&extAllow, &n.ExternalAllowlistError, &n.ExternalPorts, &n.PublicAddress, &edge, &n.EdgePort, &reported,
		&n.Arch, &builder, &cordoned, &n.ShortEnvironmentDNS, &n.ShortServiceDNS, &n.ContainerEngine, &n.EngineVersion, &n.TailscaleVersion,
		&runner, &dedicatedCI, &ephemeral, &n.MachineID, &n.CostTier,
		&offlineState, &n.OfflineError, &offlineAt, &n.Region, &n.IngressPhase, &n.IngressError, &backends, &dbIngress); err != nil {
		return nil, err
	}
	if backends != "" {
		_ = json.Unmarshal([]byte(backends), &n.IngressBackends)
	}
	n.ExternalAllowlist = extAllow == 1
	n.EdgeProxy = edge == 1
	n.Builder, n.Cordoned, n.DatabaseIngress = builder == 1, cordoned == 1, dbIngress == 1
	n.Runner, n.DedicatedCI, n.Ephemeral = runner == 1, dedicatedCI == 1, ephemeral == 1
	n.OfflineState = core.NodeOfflineState(offlineState)
	if offlineAt != 0 {
		at := fromTS(offlineAt)
		n.OfflineAt = &at
	}
	n.Warnings = []string{}
	_ = json.Unmarshal([]byte(warnings), &n.Warnings)
	n.Status = core.NodeStatus(status)
	n.Ingress, n.Worker, n.MeshRelayed, n.Runsc = ingress == 1, worker == 1, relayed == 1, runsc == 1
	n.LastSeen, n.CreatedAt, n.CapacityReportedAt = fromTS(seen), fromTS(created), fromTS(reported)
	return &n, nil
}

// nodeEngine is the stored engine: a node written without one (enrollment, before its first
// Hello) is a Docker node, like the column default says.
func nodeEngine(e string) string {
	if e == "" {
		return core.EngineDocker
	}
	return e
}

func (s *systemStore) UpsertNode(ctx context.Context, n *core.Node) error {
	if n.ID == "" {
		n.ID = ids.New(ids.Node)
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = now()
	}
	warnings := n.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	wj, err := json.Marshal(warnings)
	if err != nil {
		return err
	}
	_, err = s.d.q.ExecContext(ctx, `INSERT INTO nodes(`+nodeWriteCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, status=excluded.status, ingress=excluded.ingress, worker=excluded.worker,
		backend_ip=excluded.backend_ip, public_ip=excluded.public_ip, mesh_relayed=excluded.mesh_relayed, runsc=excluded.runsc,
		version=excluded.version, cpu_milli=excluded.cpu_milli, memory_mb=excluded.memory_mb, cert_serial=excluded.cert_serial,
		last_seen=excluded.last_seen, warnings=excluded.warnings, external_allowlist=excluded.external_allowlist,
		external_allowlist_error=excluded.external_allowlist_error, external_ports=excluded.external_ports,
		edge_proxy=excluded.edge_proxy, edge_port=excluded.edge_port, capacity_reported_at=excluded.capacity_reported_at,
		arch=excluded.arch, short_environment_dns=excluded.short_environment_dns, short_service_dns=excluded.short_service_dns,
		container_engine=excluded.container_engine, engine_version=excluded.engine_version,
		tailscale_version=excluded.tailscale_version`,
		n.ID, n.Name, n.Status, b2i(n.Ingress), b2i(n.Worker), n.BackendIP, n.PublicIP, b2i(n.MeshRelayed), b2i(n.Runsc), n.Version,
		n.CPUMilli, n.MemoryMB, n.CertSerial, ts(n.LastSeen), ts(n.CreatedAt), string(wj),
		b2i(n.ExternalAllowlist), n.ExternalAllowlistError, n.ExternalPorts, n.PublicAddress, b2i(n.EdgeProxy), n.EdgePort, ts(n.CapacityReportedAt),
		n.Arch, b2i(n.Builder), b2i(n.Cordoned), b2i(n.ShortEnvironmentDNS), b2i(n.ShortServiceDNS),
		nodeEngine(n.ContainerEngine), n.EngineVersion, n.TailscaleVersion,
		b2i(n.Runner), b2i(n.DedicatedCI), b2i(n.Ephemeral), n.MachineID, n.CostTier)
	return mapErr(err, "node")
}

func (s *systemStore) SetNodePublicAddress(ctx context.Context, id, addr string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET public_address = ? WHERE id = ?`, addr, id)
	if err != nil {
		return mapErr(err, "node")
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return fmt.Errorf("node %s: %w", id, core.ErrNotFound)
	}
	return nil
}

func (s *systemStore) SetNodeScheduling(ctx context.Context, id string, sc store.NodeScheduling) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET worker = ?, builder = ?, cordoned = ? WHERE id = ?`,
		b2i(sc.Worker), b2i(sc.Builder), b2i(sc.Cordoned), id)
	return affected(res, err, "node")
}

func (s *systemStore) SetNodeCompute(ctx context.Context, id string, c store.NodeCompute) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET runner = ?, dedicated_ci = ?, cost_tier = ? WHERE id = ?`,
		b2i(c.Runner), b2i(c.DedicatedCI), c.CostTier, id)
	return affected(res, err, "node")
}

func (s *systemStore) SetNodeDatabaseIngress(ctx context.Context, id string, on bool) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET database_ingress = ? WHERE id = ?`, b2i(on), id)
	return affected(res, err, "node")
}

func (s *systemStore) SetNodeOffline(ctx context.Context, id string, state core.NodeOfflineState, errMsg string, at *time.Time) error {
	var atNS int64
	if at != nil {
		atNS = ts(*at)
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET offline_state = ?, offline_error = ?, offline_at = ? WHERE id = ?`,
		string(state), errMsg, atNS, id)
	return affected(res, err, "node")
}

func (s *systemStore) UpdateNodeIfSerial(ctx context.Context, n *core.Node, serial string) error {
	warnings := n.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	wj, err := json.Marshal(warnings)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET name = ?, status = ?, backend_ip = ?, public_ip = ?,
		mesh_relayed = ?, runsc = ?, version = ?, cpu_milli = ?, memory_mb = ?, cert_serial = ?, last_seen = ?, warnings = ?,
		external_allowlist = ?, external_allowlist_error = ?, external_ports = ?, edge_proxy = ?, edge_port = ?, capacity_reported_at = ?,
		arch = ?, short_environment_dns = ?, short_service_dns = ?, container_engine = ?, engine_version = ?, tailscale_version = ?
		WHERE id = ? AND cert_serial = ?`,
		n.Name, n.Status, n.BackendIP, n.PublicIP, b2i(n.MeshRelayed), b2i(n.Runsc), n.Version,
		n.CPUMilli, n.MemoryMB, n.CertSerial, ts(n.LastSeen), string(wj),
		b2i(n.ExternalAllowlist), n.ExternalAllowlistError, n.ExternalPorts, b2i(n.EdgeProxy), n.EdgePort, ts(n.CapacityReportedAt), n.Arch, b2i(n.ShortEnvironmentDNS), b2i(n.ShortServiceDNS),
		nodeEngine(n.ContainerEngine), n.EngineVersion, n.TailscaleVersion, n.ID, serial)
	if err != nil {
		return mapErr(err, "node")
	}
	if c, _ := res.RowsAffected(); c == 1 {
		return nil
	}
	if _, err := s.Node(ctx, n.ID); err != nil {
		return err
	}
	return fmt.Errorf("node %s: certificate changed: %w", n.ID, core.ErrConflict)
}

func (s *systemStore) Node(ctx context.Context, id string) (*core.Node, error) {
	n, err := scanNode(s.d.q.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id = ?`, id))
	return n, mapErr(err, "node")
}

func (s *systemStore) ListNodes(ctx context.Context) ([]core.Node, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *n)
	}
	return out, rows.Err()
}

func (s *systemStore) SetNodeStatus(ctx context.Context, id string, status core.NodeStatus, lastSeen time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET status = ?, last_seen = ? WHERE id = ?`, status, ts(lastSeen), id)
	return affected(res, err, "node")
}

func (s *systemStore) UpsertCertificate(ctx context.Context, c *core.Certificate) error {
	if c.ID == "" {
		c.ID = ids.New(ids.Certificate)
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now()
	}
	doms, _ := json.Marshal(c.Domains)
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO certificates(id, domains, cert_pem, key_cipher, key_nonce, not_after, renew_after, updated_at, org_id, project_id, dns_managed, purpose)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET domains=excluded.domains, cert_pem=excluded.cert_pem,
		key_cipher=excluded.key_cipher, key_nonce=excluded.key_nonce, not_after=excluded.not_after, renew_after=excluded.renew_after,
		updated_at=excluded.updated_at, org_id=excluded.org_id, project_id=excluded.project_id, dns_managed=excluded.dns_managed, purpose=excluded.purpose`,
		c.ID, string(doms), c.CertPEM, c.KeyCipher, c.KeyNonce, ts(c.NotAfter), ts(c.RenewAfter), ts(c.UpdatedAt), c.OrgID, c.ProjectID, c.DNSManaged, c.Purpose)
	return mapErr(err, "certificate")
}

func (s *systemStore) Certificates(ctx context.Context) ([]core.Certificate, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, domains, cert_pem, key_cipher, key_nonce, not_after, renew_after, updated_at, org_id, project_id, dns_managed, purpose FROM certificates ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Certificate
	for rows.Next() {
		var c core.Certificate
		var doms string
		var na, ra, ua int64
		if err := rows.Scan(&c.ID, &doms, &c.CertPEM, &c.KeyCipher, &c.KeyNonce, &na, &ra, &ua, &c.OrgID, &c.ProjectID, &c.DNSManaged, &c.Purpose); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(doms), &c.Domains); err != nil {
			return nil, fmt.Errorf("certificate %s domains: %w", c.ID, err)
		}
		c.NotAfter, c.RenewAfter, c.UpdatedAt = fromTS(na), fromTS(ra), fromTS(ua)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *systemStore) CertificatesMeta(ctx context.Context) ([]core.Certificate, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, domains, cert_pem, not_after, renew_after, updated_at, org_id, project_id, dns_managed, purpose FROM certificates ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Certificate
	for rows.Next() {
		var c core.Certificate
		var doms string
		var na, ra, ua int64
		if err := rows.Scan(&c.ID, &doms, &c.CertPEM, &na, &ra, &ua, &c.OrgID, &c.ProjectID, &c.DNSManaged, &c.Purpose); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(doms), &c.Domains); err != nil {
			return nil, fmt.Errorf("certificate %s domains: %w", c.ID, err)
		}
		c.NotAfter, c.RenewAfter, c.UpdatedAt = fromTS(na), fromTS(ra), fromTS(ua)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *systemStore) UserProjectMembershipsAll(ctx context.Context, userID string) ([]core.ProjectMembership, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, project_id, user_id, role, created_by, created_at, updated_at
		FROM project_memberships WHERE user_id = ? ORDER BY org_id, created_at, project_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ProjectMembership{}
	for rows.Next() {
		var pm core.ProjectMembership
		var role string
		var cr, up int64
		if err := rows.Scan(&pm.OrgID, &pm.ProjectID, &pm.UserID, &role, &pm.CreatedBy, &cr, &up); err != nil {
			return nil, err
		}
		pm.Role = core.NormalizeRole(core.Role(role))
		pm.CreatedAt, pm.UpdatedAt = fromTS(cr), fromTS(up)
		out = append(out, pm)
	}
	return out, rows.Err()
}

func (s *systemStore) SystemSetting(ctx context.Context, key string) ([]byte, error) {
	var v []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = ?`, key).Scan(&v)
	return v, mapErr(err, "setting")
}

func (s *systemStore) PutSystemSetting(ctx context.Context, key string, value []byte) error {
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO system_settings(key, value, updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, ts(now()))
	return mapErr(err, "setting")
}

func (s *systemStore) DeleteSystemSetting(ctx context.Context, key string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM system_settings WHERE key = ?`, key)
	return mapErr(err, "setting")
}

func (s *systemStore) PutACMEToken(ctx context.Context, token, keyAuth string, expires time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO acme_tokens(token, key_auth, expires_at) VALUES (?,?,?)
		ON CONFLICT(token) DO UPDATE SET key_auth=excluded.key_auth, expires_at=excluded.expires_at`, token, keyAuth, ts(expires))
	if err != nil {
		return mapErr(err, "acme token")
	}
	_, err = s.d.q.ExecContext(ctx, `DELETE FROM acme_tokens WHERE expires_at <= ?`, ts(now()))
	return err
}

func (s *systemStore) ACMEToken(ctx context.Context, token string, at time.Time) (string, error) {
	var ka string
	err := s.d.q.QueryRowContext(ctx, `SELECT key_auth FROM acme_tokens WHERE token = ? AND expires_at > ?`, token, ts(at)).Scan(&ka)
	return ka, mapErr(err, "acme token")
}

func (s *systemStore) QueuedDeployments(ctx context.Context, limit int) ([][2]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, id FROM deployments WHERE status = 'queued' AND awaiting_since = 0 ORDER BY created_at, rowid LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ActiveDeployments lists deployments the orchestrator was in the middle of, across orgs, so
// it can recover them after a restart.
func (s *systemStore) ActiveDeployments(ctx context.Context) ([][2]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, id FROM deployments WHERE status IN ('dispatching','waiting_runner','building','artifact_ready','staging','starting','healthy','switching') ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteNode removes a node row. Instances keep their node_id for history. Database external
// access placed on the node is unpinned (its next deployment reserves the port where it lands),
// and the node's cleanup queue goes with it.
func (s *systemStore) DeleteNode(ctx context.Context, id string) error {
	return s.d.atomic(ctx, func(d *DB) error {
		res, err := d.q.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("node %s: %w", id, core.ErrNotFound)
		}
		if _, err := d.q.ExecContext(ctx, `UPDATE database_external_access SET node_id = '' WHERE node_id = ?`, id); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM database_external_ingress WHERE node_id = ?`, id); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM node_port_reservations WHERE node_id = ?`, id); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `UPDATE service_public_ports SET listener_node_id = '' WHERE listener_node_id = ?`, id); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM node_disconnects WHERE node_id = ?`, id); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM node_metrics WHERE node_id = ?`, id); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM removals WHERE node_id = ?`, id); err != nil {
			return err
		}
		return clearGeoDefaultNode(ctx, d, id)
	})
}

// clearGeoDefaultNode drops a deleted node from the geo routing platform setting. Without
// this, snapshot() keeps surfacing a 404-at-save default_node and the operator sees
// "automatic" in the form while the draft still points at the removed node (GEO-ROUTING.md).
func clearGeoDefaultNode(ctx context.Context, d *DB, id string) error {
	var b []byte
	err := d.q.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = 'geo_routing'`).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var p core.GeoPlatform
	if err := json.Unmarshal(b, &p); err != nil || p.DefaultNode != id {
		return nil
	}
	p.DefaultNode = ""
	nb, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = d.q.ExecContext(ctx, `UPDATE system_settings SET value = ?, updated_at = ? WHERE key = 'geo_routing'`, nb, ts(now()))
	return err
}

func (s *systemStore) AllLiveInstances(ctx context.Context) ([]core.Instance, error) {
	return queryInstances(ctx, s.d.q, `SELECT `+instanceCols+` FROM instances WHERE state IN ('starting','healthy','draining') ORDER BY created_at, id`)
}

func (s *systemStore) LiveInstance(ctx context.Context, id string) (*core.Instance, error) {
	l, err := queryInstances(ctx, s.d.q, `SELECT `+instanceCols+` FROM instances WHERE id = ? AND state IN ('starting','healthy','draining')`, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, mapErr(sql.ErrNoRows, "instance")
	}
	return &l[0], nil
}

func (s *systemStore) AllDomains(ctx context.Context) ([]core.Domain, error) {
	return queryDomains(ctx, s.d.q, `SELECT `+domainCols+` FROM domains ORDER BY hostname`)
}

func (s *systemStore) PutMetrics(ctx context.Context, points []store.MetricPoint) error {
	if len(points) == 0 {
		return nil
	}
	return s.d.atomic(ctx, func(t *DB) error {
		stmt, err := t.q.PrepareContext(ctx, `INSERT INTO metrics(org_id, instance_id, node_id, at, cpu_milli, memory_mb, net_rx_bytes, net_tx_bytes)
			VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(instance_id, at) DO UPDATE SET cpu_milli=excluded.cpu_milli, memory_mb=excluded.memory_mb,
			net_rx_bytes=excluded.net_rx_bytes, net_tx_bytes=excluded.net_tx_bytes`)
		if err != nil {
			return mapErr(err, "metrics")
		}
		defer stmt.Close()
		for _, p := range points {
			if _, err := stmt.ExecContext(ctx, p.OrgID, p.InstanceID, p.NodeID, ts(p.At), p.CPUMilli, p.MemoryMB, p.NetRxBytes, p.NetTxBytes); err != nil {
				return mapErr(err, "metrics")
			}
		}
		return nil
	})
}

// A backlog deleted in one statement holds SQLite's only writer for over a second, so the
// prune commits every pruneChunk rows and pauses to let waiting writers in.
const (
	pruneChunk = 2000
	prunePause = 25 * time.Millisecond
)

// pruneQueries pick their rows by primary key: these tables have no rowid to share between
// SQLite and PostgreSQL.
var pruneQueries = []string{
	`DELETE FROM metrics WHERE (instance_id, at) IN (SELECT instance_id, at FROM metrics WHERE at < ? LIMIT ?)`,
	`DELETE FROM node_metrics WHERE (node_id, at) IN (SELECT node_id, at FROM node_metrics WHERE at < ? LIMIT ?)`,
	`DELETE FROM http_metrics WHERE (org_id, service_id, environment_id, at, node_id, router) IN
		(SELECT org_id, service_id, environment_id, at, node_id, router FROM http_metrics WHERE at < ? LIMIT ?)`,
}

const pruneEdgeTraffic = `DELETE FROM edge_traffic_hourly WHERE (org_id, service_id, environment_id, hour_unix) IN
	(SELECT org_id, service_id, environment_id, hour_unix FROM edge_traffic_hourly WHERE hour_unix < ? LIMIT ?)`

func (s *systemStore) PruneMetrics(ctx context.Context, before time.Time) error {
	for _, q := range pruneQueries {
		if err := s.pruneInChunks(ctx, q, ts(before)); err != nil {
			return err
		}
	}
	return nil
}

// pruneInChunks runs a delete whose last parameter is its row limit until a short chunk.
func (s *systemStore) pruneInChunks(ctx context.Context, query string, before int64) error {
	return pruneChunks(ctx, s.d.q, query, before, pruneChunk)
}

// pruneChunks executes a bounded DELETE statement repeatedly until fewer than pruneChunk rows
// are deleted, yielding the SQLite writer lock between chunks so concurrent writes proceed.
func pruneChunks(ctx context.Context, q querier, query string, args ...any) error {
	for {
		res, err := q.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n < pruneChunk {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(prunePause):
		}
	}
}

const nodeMetricCols = `node_id, at, detailed, mem_total_mb, mem_used_mb, workloads_mb, buildkit_mb, ingress_mb,
	proxies_mb, registry_mb, agent_mb, panel_mb, system_other_mb, headscale_mb`

func (s *systemStore) PutNodeMetrics(ctx context.Context, points []store.NodeMetricPoint) error {
	if len(points) == 0 {
		return nil
	}
	return s.d.atomic(ctx, func(t *DB) error {
		known := make(map[string]bool, len(points))
		if rows, err := t.q.QueryContext(ctx, `SELECT id FROM nodes`); err != nil {
			return mapErr(err, "node metrics")
		} else {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return mapErr(err, "node metrics")
				}
				known[id] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return mapErr(err, "node metrics")
			}
			rows.Close()
		}
		stmt, err := t.q.PrepareContext(ctx, `INSERT INTO node_metrics(`+nodeMetricCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(node_id, at) DO UPDATE SET detailed = excluded.detailed, mem_total_mb = excluded.mem_total_mb,
			mem_used_mb = excluded.mem_used_mb, workloads_mb = excluded.workloads_mb, buildkit_mb = excluded.buildkit_mb,
			ingress_mb = excluded.ingress_mb, proxies_mb = excluded.proxies_mb, registry_mb = excluded.registry_mb,
			agent_mb = excluded.agent_mb, panel_mb = excluded.panel_mb, system_other_mb = excluded.system_other_mb,
			headscale_mb = excluded.headscale_mb`)
		if err != nil {
			return mapErr(err, "node metrics")
		}
		defer stmt.Close()
		for _, p := range points {
			// A point for a node deleted since its heartbeats were summed is dropped.
			if !known[p.NodeID] {
				continue
			}
			if _, err := stmt.ExecContext(ctx,
				p.NodeID, ts(p.At), p.Detailed, p.TotalMB, p.UsedMB, p.WorkloadsMB, p.BuildkitMB, p.IngressMB,
				p.ProxiesMB, p.RegistryMB, p.AgentMB, p.PanelMB, p.SystemOtherMB, p.HeadscaleMB); err != nil {
				return mapErr(err, "node metrics")
			}
		}
		return nil
	})
}

func (s *systemStore) NodeMetrics(ctx context.Context, nodeID string, since time.Time) ([]store.NodeMetricPoint, error) {
	return s.queryNodeMetrics(ctx, `SELECT `+nodeMetricCols+` FROM node_metrics WHERE node_id = ? AND at >= ? ORDER BY at`, nodeID, ts(since))
}

// latestNodeMetricsQuery seeks the primary key (node_id, at) once per node instead of grouping
// every retained minute. The telemetry store reads its own table the same way.
const latestNodeMetricsQuery = `WITH RECURSIVE seen(nid) AS (
		SELECT MIN(node_id) FROM node_metrics
		UNION ALL
		SELECT (SELECT MIN(node_id) FROM node_metrics WHERE node_id > nid) FROM seen WHERE nid IS NOT NULL
	)
	SELECT m.node_id, m.at, m.detailed, m.mem_total_mb, m.mem_used_mb, m.workloads_mb, m.buildkit_mb, m.ingress_mb,
		m.proxies_mb, m.registry_mb, m.agent_mb, m.panel_mb, m.system_other_mb, m.headscale_mb
	FROM seen
	JOIN node_metrics m ON m.node_id = seen.nid
		AND m.at = (SELECT MAX(at) FROM node_metrics WHERE node_id = seen.nid AND at >= ?)
	WHERE seen.nid IS NOT NULL`

func (s *systemStore) LatestNodeMetrics(ctx context.Context, since time.Time) (map[string]store.NodeMetricPoint, error) {
	pts, err := s.queryNodeMetrics(ctx, latestNodeMetricsQuery, ts(since))
	if err != nil {
		return nil, err
	}
	out := make(map[string]store.NodeMetricPoint, len(pts))
	for _, p := range pts {
		out[p.NodeID] = p
	}
	return out, nil
}

func (s *systemStore) queryNodeMetrics(ctx context.Context, query string, args ...any) ([]store.NodeMetricPoint, error) {
	rows, err := s.d.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.NodeMetricPoint
	for rows.Next() {
		var p store.NodeMetricPoint
		var at int64
		if err := rows.Scan(&p.NodeID, &at, &p.Detailed, &p.TotalMB, &p.UsedMB, &p.WorkloadsMB, &p.BuildkitMB, &p.IngressMB,
			&p.ProxiesMB, &p.RegistryMB, &p.AgentMB, &p.PanelMB, &p.SystemOtherMB, &p.HeadscaleMB); err != nil {
			return nil, err
		}
		p.At = fromTS(at)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *systemStore) InstallationByGitHubID(ctx context.Context, installationID int64) (*core.GitHubInstallation, error) {
	var g core.GitHubInstallation
	var created int64
	err := s.d.q.QueryRowContext(ctx, `SELECT id, org_id, installation_id, account_login, created_at FROM github_installations WHERE installation_id = ?`,
		installationID).Scan(&g.ID, &g.OrgID, &g.InstallationID, &g.AccountLogin, &created)
	if err != nil {
		return nil, mapErr(err, "installation")
	}
	g.CreatedAt = fromTS(created)
	return &g, nil
}

func (s *systemStore) SetNodeRegion(ctx context.Context, id, region string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE nodes SET region = ? WHERE id = ?`, region, id)
	return affected(res, err, "node")
}
