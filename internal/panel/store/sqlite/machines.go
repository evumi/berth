package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- Cloud Providers ----------

const cloudProviderCols = `id, name, kind, config_json, credentials_ciphertext, credentials_nonce, credentials_last4,
	max_instances, max_creates_per_hour, enabled, last_validated_at, last_error, created_at, updated_at`

func scanCloudProvider(s scanner) (*core.CloudProvider, error) {
	var p core.CloudProvider
	var kind string
	var enabled int
	var validatedAt, createdAt, updatedAt int64
	if err := s.Scan(&p.ID, &p.Name, &kind, &p.ConfigJSON, &p.CredentialsCiphertext, &p.CredentialsNonce, &p.CredentialsLast4,
		&p.MaxInstances, &p.MaxCreatesPerHour, &enabled, &validatedAt, &p.LastError, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	p.Kind = core.CloudProviderKind(kind)
	p.Enabled = enabled == 1
	p.LastValidatedAt = fromTS(validatedAt)
	p.CreatedAt = fromTS(createdAt)
	p.UpdatedAt = fromTS(updatedAt)
	return &p, nil
}

func (s *systemStore) CreateCloudProvider(ctx context.Context, p *core.CloudProvider) error {
	if p.ID == "" {
		p.ID = ids.New(ids.CloudProvider)
	}
	t := now()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = t
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = t
	}
	cfg := p.ConfigJSON
	if cfg == "" {
		cfg = "{}"
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO cloud_providers(`+cloudProviderCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Name, string(p.Kind), cfg, p.CredentialsCiphertext, p.CredentialsNonce, p.CredentialsLast4,
		p.MaxInstances, p.MaxCreatesPerHour, b2i(p.Enabled), ts(p.LastValidatedAt), p.LastError, ts(p.CreatedAt), ts(p.UpdatedAt))
	return mapErr(err, "cloud provider")
}

func (s *systemStore) UpdateCloudProvider(ctx context.Context, p *core.CloudProvider) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now()
	}
	cfg := p.ConfigJSON
	if cfg == "" {
		cfg = "{}"
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE cloud_providers SET name = ?, config_json = ?, credentials_ciphertext = ?, credentials_nonce = ?,
		credentials_last4 = ?, max_instances = ?, max_creates_per_hour = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		p.Name, cfg, p.CredentialsCiphertext, p.CredentialsNonce, p.CredentialsLast4,
		p.MaxInstances, p.MaxCreatesPerHour, b2i(p.Enabled), ts(p.UpdatedAt), p.ID)
	return affected(res, err, "cloud provider")
}

func (s *systemStore) UpdateCloudProviderValidation(ctx context.Context, id string, validatedAt time.Time, errMsg string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE cloud_providers SET last_validated_at = ?, last_error = ?, updated_at = ? WHERE id = ?`,
		ts(validatedAt), errMsg, ts(now()), id)
	return affected(res, err, "cloud provider")
}

func (s *systemStore) CloudProvider(ctx context.Context, id string) (*core.CloudProvider, error) {
	p, err := scanCloudProvider(s.d.q.QueryRowContext(ctx, `SELECT `+cloudProviderCols+` FROM cloud_providers WHERE id = ?`, id))
	return p, mapErr(err, "cloud provider")
}

func (s *systemStore) ListCloudProviders(ctx context.Context) ([]core.CloudProvider, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+cloudProviderCols+` FROM cloud_providers ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.CloudProvider{}
	for rows.Next() {
		p, err := scanCloudProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *systemStore) DeleteCloudProvider(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM cloud_providers WHERE id = ?`, id)
	return affected(res, err, "cloud provider")
}

// ---------- Machine Pools ----------

const machinePoolCols = `id, name, provider_id, bootstrap_mode, roles_json, region, arch, instance_type, image_ref,
	spot, billing_unit, cost_tier, hourly_cost_cents, min_instances, max_instances, idle_ttl_seconds,
	max_lifetime_seconds, boot_timeout_seconds, reuse_policy, provider_config_json, enabled, created_at, updated_at`

func scanMachinePool(s scanner) (*core.MachinePool, error) {
	var p core.MachinePool
	var bootstrapMode, rolesJSON, billingUnit, reusePolicy string
	var spot, enabled int
	var createdAt, updatedAt int64
	if err := s.Scan(&p.ID, &p.Name, &p.ProviderID, &bootstrapMode, &rolesJSON, &p.Region, &p.Arch, &p.InstanceType, &p.ImageRef,
		&spot, &billingUnit, &p.CostTier, &p.HourlyCostCents, &p.MinInstances, &p.MaxInstances, &p.IdleTTLSeconds,
		&p.MaxLifetimeSeconds, &p.BootTimeoutSeconds, &reusePolicy, &p.ProviderConfigJSON, &enabled, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	p.BootstrapMode = core.BootstrapMode(bootstrapMode)
	p.BillingUnit = core.BillingUnit(billingUnit)
	p.ReusePolicy = core.ReusePolicy(reusePolicy)
	p.Spot = spot == 1
	p.Enabled = enabled == 1
	if rolesJSON != "" {
		_ = json.Unmarshal([]byte(rolesJSON), &p.Roles)
	}
	p.CreatedAt = fromTS(createdAt)
	p.UpdatedAt = fromTS(updatedAt)
	return &p, nil
}

func (s *systemStore) CreateMachinePool(ctx context.Context, p *core.MachinePool) error {
	if p.ID == "" {
		p.ID = ids.New(ids.MachinePool)
	}
	t := now()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = t
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = t
	}
	rolesJSON, err := json.Marshal(p.Roles)
	if err != nil {
		return err
	}
	provCfg := p.ProviderConfigJSON
	if provCfg == "" {
		provCfg = "{}"
	}
	_, err = s.d.q.ExecContext(ctx, `INSERT INTO machine_pools(`+machinePoolCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Name, p.ProviderID, string(p.BootstrapMode), string(rolesJSON), p.Region, p.Arch, p.InstanceType, p.ImageRef,
		b2i(p.Spot), string(p.BillingUnit), p.CostTier, p.HourlyCostCents, p.MinInstances, p.MaxInstances, p.IdleTTLSeconds,
		p.MaxLifetimeSeconds, p.BootTimeoutSeconds, string(p.ReusePolicy), provCfg, b2i(p.Enabled), ts(p.CreatedAt), ts(p.UpdatedAt))
	return mapErr(err, "machine pool")
}

func (s *systemStore) UpdateMachinePool(ctx context.Context, p *core.MachinePool) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now()
	}
	rolesJSON, err := json.Marshal(p.Roles)
	if err != nil {
		return err
	}
	provCfg := p.ProviderConfigJSON
	if provCfg == "" {
		provCfg = "{}"
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE machine_pools SET name = ?, bootstrap_mode = ?, roles_json = ?, region = ?, arch = ?,
		instance_type = ?, image_ref = ?, spot = ?, billing_unit = ?, cost_tier = ?, hourly_cost_cents = ?,
		min_instances = ?, max_instances = ?, idle_ttl_seconds = ?, max_lifetime_seconds = ?, boot_timeout_seconds = ?,
		reuse_policy = ?, provider_config_json = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		p.Name, string(p.BootstrapMode), string(rolesJSON), p.Region, p.Arch,
		p.InstanceType, p.ImageRef, b2i(p.Spot), string(p.BillingUnit), p.CostTier, p.HourlyCostCents,
		p.MinInstances, p.MaxInstances, p.IdleTTLSeconds, p.MaxLifetimeSeconds, p.BootTimeoutSeconds,
		string(p.ReusePolicy), provCfg, b2i(p.Enabled), ts(p.UpdatedAt), p.ID)
	return affected(res, err, "machine pool")
}

func (s *systemStore) MachinePool(ctx context.Context, id string) (*core.MachinePool, error) {
	p, err := scanMachinePool(s.d.q.QueryRowContext(ctx, `SELECT `+machinePoolCols+` FROM machine_pools WHERE id = ?`, id))
	return p, mapErr(err, "machine pool")
}

func (s *systemStore) ListMachinePools(ctx context.Context) ([]core.MachinePool, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+machinePoolCols+` FROM machine_pools ORDER BY cost_tier ASC, name ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.MachinePool{}
	for rows.Next() {
		p, err := scanMachinePool(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *systemStore) DeleteMachinePool(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM machine_pools WHERE id = ?`, id)
	return affected(res, err, "machine pool")
}

// ---------- Machine Instances ----------

const machineInstanceCols = `id, pool_id, provider_id, provider_instance_id, node_id, name, region, arch, public_ip,
	state, bootstrap_mode, reuse_policy, bound_org_id, bootstrap_token_hash, bootstrap_expires_at, bootstrap_used_at,
	runner_token_hash, hourly_cost_cents, jobs_completed, created_at, ready_at, last_active_at, expires_at, deleted_at, last_error`

func scanMachineInstance(s scanner) (*core.MachineInstance, error) {
	var m core.MachineInstance
	var state, bootstrapMode, reusePolicy string
	var bootExp, bootUsed, createdAt, readyAt, lastActiveAt, expiresAt, deletedAt int64
	if err := s.Scan(&m.ID, &m.PoolID, &m.ProviderID, &m.ProviderInstanceID, &m.NodeID, &m.Name, &m.Region, &m.Arch, &m.PublicIP,
		&state, &bootstrapMode, &reusePolicy, &m.BoundOrgID, &m.BootstrapTokenHash, &bootExp, &bootUsed,
		&m.RunnerTokenHash, &m.HourlyCostCents, &m.JobsCompleted, &createdAt, &readyAt, &lastActiveAt, &expiresAt, &deletedAt, &m.LastError); err != nil {
		return nil, err
	}
	m.State = core.MachineState(state)
	m.BootstrapMode = core.BootstrapMode(bootstrapMode)
	m.ReusePolicy = core.ReusePolicy(reusePolicy)
	m.BootstrapExpiresAt = fromTS(bootExp)
	m.BootstrapUsedAt = fromTS(bootUsed)
	m.CreatedAt = fromTS(createdAt)
	m.ReadyAt = fromTS(readyAt)
	m.LastActiveAt = fromTS(lastActiveAt)
	m.ExpiresAt = fromTS(expiresAt)
	m.DeletedAt = fromTS(deletedAt)
	return &m, nil
}

func (s *systemStore) CreateMachine(ctx context.Context, m *core.MachineInstance) error {
	if m.ID == "" {
		m.ID = ids.New(ids.Machine)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now()
	}
	if m.LastActiveAt.IsZero() {
		m.LastActiveAt = m.CreatedAt
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO machine_instances(`+machineInstanceCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.PoolID, m.ProviderID, m.ProviderInstanceID, m.NodeID, m.Name, m.Region, m.Arch, m.PublicIP,
		string(m.State), string(m.BootstrapMode), string(m.ReusePolicy), m.BoundOrgID,
		m.BootstrapTokenHash, ts(m.BootstrapExpiresAt), ts(m.BootstrapUsedAt),
		m.RunnerTokenHash, m.HourlyCostCents, m.JobsCompleted,
		ts(m.CreatedAt), ts(m.ReadyAt), ts(m.LastActiveAt), ts(m.ExpiresAt), ts(m.DeletedAt), m.LastError)
	return mapErr(err, "machine")
}

func (s *systemStore) Machine(ctx context.Context, id string) (*core.MachineInstance, error) {
	m, err := scanMachineInstance(s.d.q.QueryRowContext(ctx, `SELECT `+machineInstanceCols+` FROM machine_instances WHERE id = ?`, id))
	return m, mapErr(err, "machine")
}

func (s *systemStore) MachineByNodeID(ctx context.Context, nodeID string) (*core.MachineInstance, error) {
	m, err := scanMachineInstance(s.d.q.QueryRowContext(ctx, `SELECT `+machineInstanceCols+` FROM machine_instances WHERE node_id = ? ORDER BY created_at DESC LIMIT 1`, nodeID))
	return m, mapErr(err, "machine")
}

func (s *systemStore) MachineByProviderID(ctx context.Context, providerID, providerInstanceID string) (*core.MachineInstance, error) {
	m, err := scanMachineInstance(s.d.q.QueryRowContext(ctx, `SELECT `+machineInstanceCols+` FROM machine_instances WHERE provider_id = ? AND provider_instance_id = ? ORDER BY created_at DESC LIMIT 1`, providerID, providerInstanceID))
	return m, mapErr(err, "machine")
}

func (s *systemStore) ListMachines(ctx context.Context, poolID string, includeDeleted bool) ([]core.MachineInstance, error) {
	var conds []string
	var args []any
	if poolID != "" {
		conds = append(conds, "pool_id = ?")
		args = append(args, poolID)
	}
	if !includeDeleted {
		conds = append(conds, "state NOT IN ('deleted', 'failed')")
	}
	q := `SELECT ` + machineInstanceCols + ` FROM machine_instances`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.MachineInstance{}
	for rows.Next() {
		m, err := scanMachineInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

func (s *systemStore) CountActiveMachinesByPool(ctx context.Context, poolID string) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_instances WHERE pool_id = ? AND state NOT IN ('deleted', 'failed')`, poolID).Scan(&n)
	return n, err
}

func (s *systemStore) CountActiveMachinesByProvider(ctx context.Context, providerID string) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_instances WHERE provider_id = ? AND state NOT IN ('deleted', 'failed')`, providerID).Scan(&n)
	return n, err
}

func (s *systemStore) CountRecentMachinesByProvider(ctx context.Context, providerID string, since time.Time) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_instances WHERE provider_id = ? AND created_at >= ?`, providerID, ts(since)).Scan(&n)
	return n, err
}

func (s *systemStore) TransitionMachineState(ctx context.Context, id string, expected, next core.MachineState, upd store.MachineUpdate) error {
	sets := []string{"state = ?"}
	args := []any{string(next)}
	if upd.ProviderInstanceID != nil {
		sets = append(sets, "provider_instance_id = ?")
		args = append(args, *upd.ProviderInstanceID)
	}
	if upd.NodeID != nil {
		sets = append(sets, "node_id = ?")
		args = append(args, *upd.NodeID)
	}
	if upd.PublicIP != nil {
		sets = append(sets, "public_ip = ?")
		args = append(args, *upd.PublicIP)
	}
	if upd.BoundOrgID != nil {
		sets = append(sets, "bound_org_id = ?")
		args = append(args, *upd.BoundOrgID)
	}
	if upd.ReusePolicy != nil {
		sets = append(sets, "reuse_policy = ?")
		args = append(args, string(*upd.ReusePolicy))
	}
	if upd.RunnerTokenHash != nil {
		sets = append(sets, "runner_token_hash = ?")
		args = append(args, upd.RunnerTokenHash)
	}
	if upd.ReadyAt != nil {
		sets = append(sets, "ready_at = ?")
		args = append(args, ts(*upd.ReadyAt))
	}
	if upd.LastActiveAt != nil {
		sets = append(sets, "last_active_at = ?")
		args = append(args, ts(*upd.LastActiveAt))
	}
	if upd.DeletedAt != nil {
		sets = append(sets, "deleted_at = ?")
		args = append(args, ts(*upd.DeletedAt))
	}
	if upd.LastError != nil {
		sets = append(sets, "last_error = ?")
		args = append(args, *upd.LastError)
	}
	if upd.IncJobsCompleted {
		sets = append(sets, "jobs_completed = jobs_completed + 1")
	}
	q := `UPDATE machine_instances SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
	args = append(args, id)
	if expected != "" {
		q += ` AND state = ?`
		args = append(args, string(expected))
	}
	res, err := s.d.q.ExecContext(ctx, q, args...)
	if err != nil {
		return mapErr(err, "machine")
	}
	if c, _ := res.RowsAffected(); c == 1 {
		return nil
	}
	if expected != "" {
		if _, err := s.Machine(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("machine %s: unexpected state: %w", id, core.ErrConflict)
	}
	return fmt.Errorf("machine %s: %w", id, core.ErrNotFound)
}

func (s *systemStore) ConsumeBootstrapToken(ctx context.Context, tokenHash []byte, at time.Time) (*core.MachineInstance, error) {
	m, err := scanMachineInstance(s.d.q.QueryRowContext(ctx, `UPDATE machine_instances
		SET bootstrap_used_at = ?
		WHERE bootstrap_token_hash = ? AND bootstrap_used_at = 0 AND bootstrap_expires_at > ? AND state IN ('creating', 'booting')
		RETURNING `+machineInstanceCols, ts(at), tokenHash, ts(at)))
	return m, mapErr(err, "bootstrap token")
}

func (s *systemStore) MachineByRunnerToken(ctx context.Context, tokenHash []byte) (*core.MachineInstance, error) {
	m, err := scanMachineInstance(s.d.q.QueryRowContext(ctx, `SELECT `+machineInstanceCols+`
		FROM machine_instances
		WHERE runner_token_hash = ? AND state IN ('booting', 'ready', 'draining') LIMIT 1`, tokenHash))
	return m, mapErr(err, "runner token")
}

func (s *systemStore) FindReusableHourlyMachine(ctx context.Context, poolIDs []string, orgID string, at time.Time, minRemaining time.Duration) (*core.MachineInstance, error) {
	if orgID == "" {
		return nil, core.ErrNotFound
	}
	var conds []string
	var args []any
	conds = append(conds,
		"bootstrap_mode = 'standalone_runner'",
		"reuse_policy = 'same_org_hourly'",
		"state = 'ready'",
		"bound_org_id = ?",
		"(expires_at = 0 OR expires_at > ?)",
		"NOT EXISTS (SELECT 1 FROM machine_leases l WHERE l.machine_id = machine_instances.id AND l.released_at = 0 AND l.expires_at > ?)",
	)
	args = append(args, orgID, ts(at.Add(minRemaining)), ts(at))
	if len(poolIDs) > 0 {
		ph := make([]string, len(poolIDs))
		for i, id := range poolIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		conds = append(conds, "pool_id IN ("+strings.Join(ph, ",")+")")
	}
	q := `SELECT ` + machineInstanceCols + ` FROM machine_instances WHERE ` + strings.Join(conds, " AND ") + ` ORDER BY created_at ASC`
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMachineInstance(rows)
		if err != nil {
			return nil, err
		}
		// Ensure enough time remains before the next billable hour boundary so a reused hourly
		// VM does not accidentally roll into a new billed hour.
		elapsed := at.Sub(m.CreatedAt)
		if elapsed < 0 {
			elapsed = 0
		}
		remInHour := time.Hour - (elapsed % time.Hour)
		if remInHour >= minRemaining {
			return m, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, core.ErrNotFound
}

// ---------- Machine Leases ----------

const machineLeaseCols = `id, machine_id, node_id, pool_id, consumer, consumer_ref, org_id, acquired_at, expires_at, released_at, outcome`

func scanMachineLease(s scanner) (*core.MachineLease, error) {
	var l core.MachineLease
	var acq, exp, rel int64
	if err := s.Scan(&l.ID, &l.MachineID, &l.NodeID, &l.PoolID, &l.Consumer, &l.ConsumerRef, &l.OrgID, &acq, &exp, &rel, &l.Outcome); err != nil {
		return nil, err
	}
	l.AcquiredAt = fromTS(acq)
	l.ExpiresAt = fromTS(exp)
	l.ReleasedAt = fromTS(rel)
	return &l, nil
}

func (s *systemStore) CreateMachineLease(ctx context.Context, l *core.MachineLease) error {
	if l.ID == "" {
		l.ID = ids.New(ids.MachineLease)
	}
	if l.AcquiredAt.IsZero() {
		l.AcquiredAt = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO machine_leases(`+machineLeaseCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		l.ID, l.MachineID, l.NodeID, l.PoolID, l.Consumer, l.ConsumerRef, l.OrgID,
		ts(l.AcquiredAt), ts(l.ExpiresAt), ts(l.ReleasedAt), l.Outcome)
	return mapErr(err, "machine lease")
}

func (s *systemStore) MachineLease(ctx context.Context, id string) (*core.MachineLease, error) {
	l, err := scanMachineLease(s.d.q.QueryRowContext(ctx, `SELECT `+machineLeaseCols+` FROM machine_leases WHERE id = ?`, id))
	return l, mapErr(err, "machine lease")
}

func (s *systemStore) ReleaseMachineLease(ctx context.Context, id, outcome string, at time.Time) error {
	if at.IsZero() {
		at = now()
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE machine_leases SET released_at = ?, outcome = ? WHERE id = ? AND released_at = 0`,
		ts(at), outcome, id)
	if err != nil {
		return mapErr(err, "machine lease")
	}
	if c, _ := res.RowsAffected(); c > 0 {
		return nil
	}
	// Idempotent if already released; ErrNotFound only if ID does not exist.
	var exists int
	if err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_leases WHERE id = ?`, id).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return fmt.Errorf("machine lease %s: %w", id, core.ErrNotFound)
	}
	return nil
}

func (s *systemStore) ActiveLeasesByMachine(ctx context.Context, machineID string, at time.Time) ([]core.MachineLease, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+machineLeaseCols+` FROM machine_leases WHERE machine_id = ? AND released_at = 0 AND expires_at > ? ORDER BY acquired_at`,
		machineID, ts(at))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.MachineLease{}
	for rows.Next() {
		l, err := scanMachineLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

func (s *systemStore) ActiveLeasesByNode(ctx context.Context, nodeID string, at time.Time) ([]core.MachineLease, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+machineLeaseCols+` FROM machine_leases WHERE node_id = ? AND released_at = 0 AND expires_at > ? ORDER BY acquired_at`,
		nodeID, ts(at))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.MachineLease{}
	for rows.Next() {
		l, err := scanMachineLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

func (s *systemStore) CountActiveLeasesByNode(ctx context.Context, nodeID string, at time.Time) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_leases WHERE node_id = ? AND released_at = 0 AND expires_at > ?`,
		nodeID, ts(at)).Scan(&n)
	return n, err
}

func (s *systemStore) ExpireStaleLeases(ctx context.Context, at time.Time) (int64, error) {
	res, err := s.d.q.ExecContext(ctx, `UPDATE machine_leases SET released_at = ?, outcome = 'expired' WHERE released_at = 0 AND expires_at <= ?`,
		ts(at), ts(at))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
