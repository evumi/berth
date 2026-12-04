package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// Isolated ephemeral sandboxes and workspace snapshots (migration 0107).

const sandboxCols = `id, org_id, project_id, created_by, name, template, image, registry_credential_id, node_id, container_id, status, cpu_milli, memory_mb, disk_mb, pids_limit, network_mode, egress_allowlist_json, runtime_mode, rootfs_mode, env_ciphertext, env_nonce, env_meta_json, preview_ports_json, from_snapshot_id, idle_timeout_seconds, last_activity_at, expires_at, hard_expires_at, error, created_at, stopped_at`

const sandboxSnapshotCols = `id, org_id, sandbox_id, name, template, image, storage_key, sha256, size_bytes, created_by, created_at`

const sandboxTemplateCols = `id, org_id, created_by, name, description, image, registry_credential_id, cpu_milli, memory_mb, disk_mb, pids_limit, network_mode, egress_allowlist_json, runtime_mode, rootfs_mode, idle_timeout_seconds, env_ciphertext, env_nonce, env_meta_json, created_at, updated_at`

// storedSandboxPreviewPort mirrors core.SandboxPreviewPort for persistence so TokenHash
// (which carries json:"-" on core.SandboxPreviewPort to keep it out of HTTP responses)
// survives database round-trips.
type storedSandboxPreviewPort struct {
	ContainerPort int       `json:"container_port"`
	HostPort      int       `json:"host_port,omitempty"`
	BackendAddr   string    `json:"backend_addr,omitempty"`
	Hostname      string    `json:"hostname"`
	Protected     bool      `json:"protected"`
	TokenHash     string    `json:"token_hash,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func marshalSandboxPreviewPorts(ports []core.SandboxPreviewPort) (string, error) {
	if len(ports) == 0 {
		return "[]", nil
	}
	raw := make([]storedSandboxPreviewPort, len(ports))
	for i, p := range ports {
		raw[i] = storedSandboxPreviewPort{
			ContainerPort: p.ContainerPort,
			HostPort:      p.HostPort,
			BackendAddr:   p.BackendAddr,
			Hostname:      p.Hostname,
			Protected:     p.Protected,
			TokenHash:     p.TokenHash,
			CreatedAt:     p.CreatedAt,
		}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return "", fmt.Errorf("sandbox preview ports: %w", err)
	}
	return string(b), nil
}

func unmarshalSandboxPreviewPorts(s string) ([]core.SandboxPreviewPort, error) {
	if s == "" || s == "[]" || s == "null" {
		return nil, nil
	}
	var raw []storedSandboxPreviewPort
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("sandbox preview ports: %w", err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]core.SandboxPreviewPort, len(raw))
	for i, p := range raw {
		out[i] = core.SandboxPreviewPort{
			ContainerPort: p.ContainerPort,
			HostPort:      p.HostPort,
			BackendAddr:   p.BackendAddr,
			Hostname:      p.Hostname,
			Protected:     p.Protected,
			TokenHash:     p.TokenHash,
			CreatedAt:     p.CreatedAt,
		}
	}
	return out, nil
}

func scanSandbox(s scanner) (*core.Sandbox, error) {
	var sb core.Sandbox
	var status, netMode, rtMode, rootfsMode string
	var egressJSON, envMetaJSON, previewJSON string
	var lastAct, exp, hardExp, created, stopped int64
	if err := s.Scan(
		&sb.ID, &sb.OrgID, &sb.ProjectID, &sb.CreatedBy, &sb.Name, &sb.Template, &sb.Image,
		&sb.RegistryCredentialID, &sb.NodeID, &sb.ContainerID, &status,
		&sb.CPUMilli, &sb.MemoryMB, &sb.DiskMB, &sb.PidsLimit,
		&netMode, &egressJSON, &rtMode, &rootfsMode,
		&sb.EnvCiphertext, &sb.EnvNonce, &envMetaJSON, &previewJSON,
		&sb.FromSnapshotID, &sb.IdleTimeoutSeconds,
		&lastAct, &exp, &hardExp, &sb.Error, &created, &stopped,
	); err != nil {
		return nil, err
	}
	sb.Status = core.SandboxStatus(status)
	sb.NetworkMode = core.SandboxNetworkMode(netMode)
	sb.RuntimeMode = core.SandboxRuntimeMode(rtMode)
	sb.RootfsMode = core.SandboxRootfsMode(rootfsMode)
	sb.LastActivityAt = fromTS(lastAct)
	sb.ExpiresAt = fromTS(exp)
	sb.HardExpiresAt = fromTS(hardExp)
	sb.CreatedAt = fromTS(created)
	sb.StoppedAt = fromTS(stopped)
	if egressJSON != "" && egressJSON != "[]" && egressJSON != "null" {
		if err := json.Unmarshal([]byte(egressJSON), &sb.EgressAllowlist); err != nil {
			return nil, fmt.Errorf("sandbox %s egress_allowlist: %w", sb.ID, err)
		}
	}
	sb.EnvMeta = []core.SandboxEnvMeta{}
	if envMetaJSON != "" && envMetaJSON != "[]" && envMetaJSON != "null" {
		if err := json.Unmarshal([]byte(envMetaJSON), &sb.EnvMeta); err != nil {
			return nil, fmt.Errorf("sandbox %s env_meta: %w", sb.ID, err)
		}
		if sb.EnvMeta == nil {
			sb.EnvMeta = []core.SandboxEnvMeta{}
		}
	}
	ports, err := unmarshalSandboxPreviewPorts(previewJSON)
	if err != nil {
		return nil, fmt.Errorf("sandbox %s: %w", sb.ID, err)
	}
	sb.PreviewPorts = ports
	return &sb, nil
}

func scanSandboxSnapshot(s scanner) (*core.SandboxSnapshot, error) {
	var snap core.SandboxSnapshot
	var created int64
	if err := s.Scan(
		&snap.ID, &snap.OrgID, &snap.SandboxID, &snap.Name, &snap.Template, &snap.Image,
		&snap.StorageKey, &snap.SHA256, &snap.SizeBytes, &snap.CreatedBy, &created,
	); err != nil {
		return nil, err
	}
	snap.CreatedAt = fromTS(created)
	return &snap, nil
}

func (s *orgStore) CreateSandbox(ctx context.Context, sb *core.Sandbox) error {
	if sb.Image == "" {
		return fmt.Errorf("sandbox image required: %w", core.ErrInvalid)
	}
	if sb.ID == "" {
		sb.ID = ids.New(ids.Sandbox)
	}
	sb.OrgID = s.org
	if sb.CreatedAt.IsZero() {
		sb.CreatedAt = now()
	}
	if sb.LastActivityAt.IsZero() {
		sb.LastActivityAt = sb.CreatedAt
	}
	if sb.Status == "" {
		sb.Status = core.SandboxCreating
	}
	if sb.NetworkMode == "" {
		sb.NetworkMode = core.SandboxNetworkIsolated
	}
	if sb.RuntimeMode == "" {
		sb.RuntimeMode = core.SandboxRuntimeRunsc
	}
	if sb.RootfsMode == "" {
		sb.RootfsMode = core.SandboxRootfsReadonly
	}
	egressJSON := "[]"
	if len(sb.EgressAllowlist) > 0 {
		b, err := json.Marshal(sb.EgressAllowlist)
		if err != nil {
			return fmt.Errorf("sandbox egress_allowlist: %w", err)
		}
		egressJSON = string(b)
	}
	envMetaJSON := "[]"
	if len(sb.EnvMeta) > 0 {
		b, err := json.Marshal(sb.EnvMeta)
		if err != nil {
			return fmt.Errorf("sandbox env_meta: %w", err)
		}
		envMetaJSON = string(b)
	}
	previewJSON, err := marshalSandboxPreviewPorts(sb.PreviewPorts)
	if err != nil {
		return err
	}
	envCipher, envNonce := sb.EnvCiphertext, sb.EnvNonce
	if envCipher == nil {
		envCipher = []byte{}
	}
	if envNonce == nil {
		envNonce = []byte{}
	}
	return s.tx(ctx, func(t *orgStore) error {
		if sb.ProjectID != "" {
			p, err := t.Project(ctx, sb.ProjectID)
			if err != nil {
				return err
			}
			if p.Deleting {
				return fmt.Errorf("project %s is being deleted: %w", sb.ProjectID, core.ErrConflict)
			}
		}
		if sb.FromSnapshotID != "" {
			if _, err := t.SandboxSnapshot(ctx, sb.FromSnapshotID); err != nil {
				return err
			}
		}
		if sb.RegistryCredentialID != "" {
			if _, err := t.RegistryCredential(ctx, sb.RegistryCredentialID); err != nil {
				return err
			}
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO sandboxes(`+sandboxCols+`) VALUES (`+placeholders(31)+`)`,
			sb.ID, t.org, sb.ProjectID, sb.CreatedBy, sb.Name, sb.Template, sb.Image,
			sb.RegistryCredentialID, sb.NodeID, sb.ContainerID, string(sb.Status),
			sb.CPUMilli, sb.MemoryMB, sb.DiskMB, sb.PidsLimit,
			string(sb.NetworkMode), egressJSON, string(sb.RuntimeMode), string(sb.RootfsMode),
			envCipher, envNonce, envMetaJSON, previewJSON,
			sb.FromSnapshotID, sb.IdleTimeoutSeconds,
			ts(sb.LastActivityAt), ts(sb.ExpiresAt), ts(sb.HardExpiresAt), sb.Error, ts(sb.CreatedAt), ts(sb.StoppedAt),
		)
		return mapErr(err, "sandbox")
	})
}

func (s *orgStore) Sandbox(ctx context.Context, id string) (*core.Sandbox, error) {
	sb, err := scanSandbox(s.d.q.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE org_id = ? AND id = ?`, s.org, id))
	return sb, mapErr(err, "sandbox")
}

func (s *orgStore) Sandboxes(ctx context.Context, status, nodeID string, limit int) ([]core.Sandbox, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT ` + sandboxCols + ` FROM sandboxes WHERE org_id = ?`
	args := []any{s.org}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, status)
	}
	if nodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, nodeID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Sandbox{}
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sb)
	}
	return out, rows.Err()
}

func (s *orgStore) UpdateSandboxRunning(ctx context.Context, id, nodeID, containerID string, expiresAt time.Time) error {
	return s.tx(ctx, func(t *orgStore) error {
		sb, err := t.Sandbox(ctx, id)
		if err != nil {
			return err
		}
		if !sb.IsActive() {
			return fmt.Errorf("sandbox: %w", core.ErrNotFound)
		}
		if nodeID != "" {
			sb.NodeID = nodeID
		}
		sb.ContainerID = containerID
		if !expiresAt.IsZero() {
			if !sb.HardExpiresAt.IsZero() && expiresAt.After(sb.HardExpiresAt) {
				expiresAt = sb.HardExpiresAt
			}
			sb.ExpiresAt = expiresAt
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE sandboxes
			SET status = ?, node_id = ?, container_id = ?, expires_at = ?, error = ''
			WHERE org_id = ? AND id = ? AND status IN ('creating', 'running')`,
			string(core.SandboxRunning), sb.NodeID, sb.ContainerID, ts(sb.ExpiresAt), t.org, id)
		return affected(res, err, "sandbox")
	})
}

func (s *orgStore) UpdateSandboxState(ctx context.Context, id string, status core.SandboxStatus, containerID, errMsg string, stoppedAt time.Time) error {
	return s.tx(ctx, func(t *orgStore) error {
		sb, err := t.Sandbox(ctx, id)
		if err != nil {
			return err
		}
		if containerID != "" {
			sb.ContainerID = containerID
		}
		if !stoppedAt.IsZero() {
			sb.StoppedAt = stoppedAt
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE sandboxes
			SET status = ?, container_id = ?, error = ?, stopped_at = ?
			WHERE org_id = ? AND id = ?`,
			string(status), sb.ContainerID, errMsg, ts(sb.StoppedAt), t.org, id)
		return affected(res, err, "sandbox")
	})
}

func (s *orgStore) TouchSandbox(ctx context.Context, id string, lastActivity, expiresAt time.Time, idleTimeoutSec int) (*core.Sandbox, error) {
	var out *core.Sandbox
	err := s.tx(ctx, func(t *orgStore) error {
		sb, err := t.Sandbox(ctx, id)
		if err != nil {
			return err
		}
		if !sb.IsActive() {
			return fmt.Errorf("sandbox: %w", core.ErrNotFound)
		}
		if lastActivity.IsZero() {
			lastActivity = now()
		}
		if sb.LastActivityAt.IsZero() || lastActivity.After(sb.LastActivityAt) {
			sb.LastActivityAt = fromTS(ts(lastActivity))
		}
		if idleTimeoutSec > 0 {
			sb.IdleTimeoutSeconds = idleTimeoutSec
			if !expiresAt.IsZero() {
				if !sb.HardExpiresAt.IsZero() && expiresAt.After(sb.HardExpiresAt) {
					expiresAt = sb.HardExpiresAt
				}
				sb.ExpiresAt = fromTS(ts(expiresAt))
			}
		} else {
			// Activity keep-alive: recompute from the current persisted idle timeout (in case
			// ExtendTimeout raised it concurrently) and take the later of that or expiresAt,
			// clamped to hard_expires_at, never shrinking expires_at.
			var cand time.Time
			if sb.IdleTimeoutSeconds > 0 && !sb.LastActivityAt.IsZero() {
				cand = sb.LastActivityAt.Add(time.Duration(sb.IdleTimeoutSeconds) * time.Second)
			}
			if !expiresAt.IsZero() && expiresAt.After(cand) {
				cand = expiresAt
			}
			if !cand.IsZero() {
				if !sb.HardExpiresAt.IsZero() && cand.After(sb.HardExpiresAt) {
					cand = sb.HardExpiresAt
				}
				cand = fromTS(ts(cand))
				if sb.ExpiresAt.IsZero() || cand.After(sb.ExpiresAt) {
					sb.ExpiresAt = cand
				}
			}
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE sandboxes
			SET last_activity_at = ?, expires_at = ?, idle_timeout_seconds = ?
			WHERE org_id = ? AND id = ? AND status IN ('creating', 'running')`,
			ts(sb.LastActivityAt), ts(sb.ExpiresAt), sb.IdleTimeoutSeconds, t.org, id)
		if err := affected(res, err, "sandbox"); err != nil {
			return err
		}
		out = sb
		return nil
	})
	return out, err
}

func (s *orgStore) UpdateSandboxPreviewPorts(ctx context.Context, id string, ports []core.SandboxPreviewPort) error {
	previewJSON, err := marshalSandboxPreviewPorts(ports)
	if err != nil {
		return err
	}
	q := `UPDATE sandboxes SET preview_ports_json = ? WHERE org_id = ? AND id = ?`
	if len(ports) > 0 {
		q += ` AND status = 'running'`
	}
	res, err := s.d.q.ExecContext(ctx, q, previewJSON, s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) ClearSandboxSecrets(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE sandboxes SET env_ciphertext = ?, env_nonce = ? WHERE org_id = ? AND id = ?`,
		[]byte{}, []byte{}, s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) DeleteSandbox(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandboxes WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) ActiveSandboxUsage(ctx context.Context) (count, cpuMilli, memoryMB int, err error) {
	var c, cpu, mem int64
	err = s.d.q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(cpu_milli), 0), COALESCE(SUM(memory_mb), 0)
		FROM sandboxes WHERE org_id = ? AND status IN ('creating', 'running')`, s.org).
		Scan(&c, &cpu, &mem)
	return int(c), int(cpu), int(mem), err
}

func (s *orgStore) CreateSandboxSnapshot(ctx context.Context, snap *core.SandboxSnapshot) error {
	if snap.Name == "" || snap.Image == "" || snap.StorageKey == "" {
		return fmt.Errorf("sandbox snapshot: name, image and storage_key required: %w", core.ErrInvalid)
	}
	if snap.ID == "" {
		snap.ID = ids.New(ids.SandboxSnapshot)
	}
	snap.OrgID = s.org
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		if snap.SandboxID != "" {
			if _, err := t.Sandbox(ctx, snap.SandboxID); err != nil {
				return err
			}
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO sandbox_snapshots(`+sandboxSnapshotCols+`) VALUES (`+placeholders(11)+`)`,
			snap.ID, t.org, snap.SandboxID, snap.Name, snap.Template, snap.Image,
			snap.StorageKey, snap.SHA256, snap.SizeBytes, snap.CreatedBy, ts(snap.CreatedAt))
		return mapErr(err, "sandbox snapshot")
	})
}

func (s *orgStore) SandboxSnapshot(ctx context.Context, id string) (*core.SandboxSnapshot, error) {
	snap, err := scanSandboxSnapshot(s.d.q.QueryRowContext(ctx, `SELECT `+sandboxSnapshotCols+` FROM sandbox_snapshots WHERE org_id = ? AND id = ?`, s.org, id))
	return snap, mapErr(err, "sandbox snapshot")
}

func (s *orgStore) SandboxSnapshots(ctx context.Context) ([]core.SandboxSnapshot, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+sandboxSnapshotCols+` FROM sandbox_snapshots WHERE org_id = ? ORDER BY created_at DESC, id DESC`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.SandboxSnapshot{}
	for rows.Next() {
		snap, err := scanSandboxSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *snap)
	}
	return out, rows.Err()
}

func (s *orgStore) DeleteSandboxSnapshot(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandbox_snapshots WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "sandbox snapshot")
}

// ---- Org-scoped custom sandbox templates (migration 0108) ----

func scanSandboxTemplate(s scanner) (*core.CustomSandboxTemplate, error) {
	var tpl core.CustomSandboxTemplate
	var netMode, rtMode, rootfsMode string
	var egressJSON, envMetaJSON string
	var created, updated int64
	if err := s.Scan(
		&tpl.ID, &tpl.OrgID, &tpl.CreatedBy, &tpl.Name, &tpl.Description, &tpl.Image,
		&tpl.RegistryCredentialID, &tpl.CPUMilli, &tpl.MemoryMB, &tpl.DiskMB, &tpl.PidsLimit,
		&netMode, &egressJSON, &rtMode, &rootfsMode, &tpl.IdleTimeoutSeconds,
		&tpl.EnvCiphertext, &tpl.EnvNonce, &envMetaJSON, &created, &updated,
	); err != nil {
		return nil, err
	}
	tpl.NetworkMode = core.SandboxNetworkMode(netMode)
	tpl.RuntimeMode = core.SandboxRuntimeMode(rtMode)
	tpl.RootfsMode = core.SandboxRootfsMode(rootfsMode)
	tpl.CreatedAt = fromTS(created)
	tpl.UpdatedAt = fromTS(updated)
	if egressJSON != "" && egressJSON != "[]" && egressJSON != "null" {
		if err := json.Unmarshal([]byte(egressJSON), &tpl.EgressAllowlist); err != nil {
			return nil, fmt.Errorf("sandbox template %s egress_allowlist: %w", tpl.ID, err)
		}
	}
	tpl.EnvMeta = []core.SandboxEnvMeta{}
	if envMetaJSON != "" && envMetaJSON != "[]" && envMetaJSON != "null" {
		if err := json.Unmarshal([]byte(envMetaJSON), &tpl.EnvMeta); err != nil {
			return nil, fmt.Errorf("sandbox template %s env_meta: %w", tpl.ID, err)
		}
		if tpl.EnvMeta == nil {
			tpl.EnvMeta = []core.SandboxEnvMeta{}
		}
	}
	return &tpl, nil
}

func marshalSandboxTemplateJSON(tpl *core.CustomSandboxTemplate) (egressJSON, envMetaJSON string, envCipher, envNonce []byte, err error) {
	egressJSON = "[]"
	if len(tpl.EgressAllowlist) > 0 {
		b, merr := json.Marshal(tpl.EgressAllowlist)
		if merr != nil {
			return "", "", nil, nil, fmt.Errorf("sandbox template egress_allowlist: %w", merr)
		}
		egressJSON = string(b)
	}
	envMetaJSON = "[]"
	if len(tpl.EnvMeta) > 0 {
		b, merr := json.Marshal(tpl.EnvMeta)
		if merr != nil {
			return "", "", nil, nil, fmt.Errorf("sandbox template env_meta: %w", merr)
		}
		envMetaJSON = string(b)
	}
	envCipher, envNonce = tpl.EnvCiphertext, tpl.EnvNonce
	if envCipher == nil {
		envCipher = []byte{}
	}
	if envNonce == nil {
		envNonce = []byte{}
	}
	return egressJSON, envMetaJSON, envCipher, envNonce, nil
}

func (s *orgStore) CreateSandboxTemplate(ctx context.Context, tpl *core.CustomSandboxTemplate) error {
	if tpl.Name == "" || tpl.Image == "" {
		return fmt.Errorf("sandbox template name and image required: %w", core.ErrInvalid)
	}
	if tpl.ID == "" {
		tpl.ID = ids.New(ids.SandboxTemplate)
	}
	tpl.OrgID = s.org
	if tpl.CreatedAt.IsZero() {
		tpl.CreatedAt = now()
	}
	if tpl.UpdatedAt.IsZero() {
		tpl.UpdatedAt = tpl.CreatedAt
	}
	if tpl.NetworkMode == "" {
		tpl.NetworkMode = core.SandboxNetworkIsolated
	}
	if tpl.RuntimeMode == "" {
		tpl.RuntimeMode = core.SandboxRuntimeRunsc
	}
	if tpl.RootfsMode == "" {
		tpl.RootfsMode = core.SandboxRootfsReadonly
	}
	egressJSON, envMetaJSON, envCipher, envNonce, err := marshalSandboxTemplateJSON(tpl)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *orgStore) error {
		if tpl.RegistryCredentialID != "" {
			if _, err := t.RegistryCredential(ctx, tpl.RegistryCredentialID); err != nil {
				return err
			}
		}
		var n int
		if err := t.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sandbox_templates WHERE org_id = ?`, t.org).Scan(&n); err != nil {
			return mapErr(err, "sandbox templates")
		}
		if n >= core.MaxCustomSandboxTemplatesPerOrg {
			return fmt.Errorf("at most %d custom sandbox templates per organization: %w", core.MaxCustomSandboxTemplatesPerOrg, core.ErrQuotaExceeded)
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO sandbox_templates(`+sandboxTemplateCols+`) VALUES (`+placeholders(21)+`)`,
			tpl.ID, t.org, tpl.CreatedBy, tpl.Name, tpl.Description, tpl.Image,
			tpl.RegistryCredentialID, tpl.CPUMilli, tpl.MemoryMB, tpl.DiskMB, tpl.PidsLimit,
			string(tpl.NetworkMode), egressJSON, string(tpl.RuntimeMode), string(tpl.RootfsMode),
			tpl.IdleTimeoutSeconds, envCipher, envNonce, envMetaJSON,
			ts(tpl.CreatedAt), ts(tpl.UpdatedAt),
		)
		return mapErr(err, "sandbox template")
	})
}

func (s *orgStore) SandboxTemplate(ctx context.Context, id string) (*core.CustomSandboxTemplate, error) {
	tpl, err := scanSandboxTemplate(s.d.q.QueryRowContext(ctx, `SELECT `+sandboxTemplateCols+` FROM sandbox_templates WHERE org_id = ? AND id = ?`, s.org, id))
	return tpl, mapErr(err, "sandbox template")
}

func (s *orgStore) SandboxTemplates(ctx context.Context) ([]core.CustomSandboxTemplate, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+sandboxTemplateCols+` FROM sandbox_templates WHERE org_id = ? ORDER BY created_at DESC, id DESC`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.CustomSandboxTemplate{}
	for rows.Next() {
		tpl, err := scanSandboxTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *tpl)
	}
	return out, rows.Err()
}

func (s *orgStore) UpdateSandboxTemplate(ctx context.Context, tpl *core.CustomSandboxTemplate) error {
	if tpl.ID == "" || tpl.Name == "" || tpl.Image == "" {
		return fmt.Errorf("sandbox template id, name, and image required: %w", core.ErrInvalid)
	}
	tpl.OrgID = s.org
	if tpl.UpdatedAt.IsZero() {
		tpl.UpdatedAt = now()
	}
	egressJSON, envMetaJSON, envCipher, envNonce, err := marshalSandboxTemplateJSON(tpl)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *orgStore) error {
		if tpl.RegistryCredentialID != "" {
			if _, err := t.RegistryCredential(ctx, tpl.RegistryCredentialID); err != nil {
				return err
			}
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE sandbox_templates SET
			name = ?, description = ?, image = ?, registry_credential_id = ?,
			cpu_milli = ?, memory_mb = ?, disk_mb = ?, pids_limit = ?,
			network_mode = ?, egress_allowlist_json = ?, runtime_mode = ?, rootfs_mode = ?,
			idle_timeout_seconds = ?, env_ciphertext = ?, env_nonce = ?, env_meta_json = ?,
			updated_at = ?
			WHERE org_id = ? AND id = ?`,
			tpl.Name, tpl.Description, tpl.Image, tpl.RegistryCredentialID,
			tpl.CPUMilli, tpl.MemoryMB, tpl.DiskMB, tpl.PidsLimit,
			string(tpl.NetworkMode), egressJSON, string(tpl.RuntimeMode), string(tpl.RootfsMode),
			tpl.IdleTimeoutSeconds, envCipher, envNonce, envMetaJSON,
			ts(tpl.UpdatedAt), t.org, tpl.ID,
		)
		return affected(res, err, "sandbox template")
	})
}

func (s *orgStore) DeleteSandboxTemplate(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandbox_templates WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "sandbox template")
}

// ---- SystemStore methods for reaper, Hello reconciliation, drain, and preview routes ----

func scanSandboxRefs(rows interface {
	Next() bool
	Scan(...any) error
	Close() error
	Err() error
}) ([]core.SandboxRef, error) {
	defer rows.Close()
	var out []core.SandboxRef
	for rows.Next() {
		var r core.SandboxRef
		var status string
		var created int64
		if err := rows.Scan(&r.ID, &r.OrgID, &r.NodeID, &r.ContainerID, &status, &created); err != nil {
			return nil, err
		}
		r.Status = core.SandboxStatus(status)
		r.CreatedAt = fromTS(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *systemStore) ExpiredSandboxes(ctx context.Context, at time.Time, limit int) ([]core.SandboxRef, error) {
	if limit <= 0 {
		limit = 100
	}
	t := ts(at)
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, node_id, container_id, status, created_at
		FROM sandboxes
		WHERE status IN ('creating', 'running')
		  AND ((expires_at > 0 AND expires_at <= ?) OR (hard_expires_at > 0 AND hard_expires_at <= ?))
		ORDER BY expires_at ASC, created_at ASC, id ASC
		LIMIT ?`, t, t, limit)
	if err != nil {
		return nil, err
	}
	return scanSandboxRefs(rows)
}

func (s *systemStore) ActiveSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error) {
	if nodeID == "" {
		return nil, nil
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, node_id, container_id, status, created_at
		FROM sandboxes
		WHERE node_id = ? AND status IN ('creating', 'running')
		ORDER BY created_at ASC, id ASC`, nodeID)
	if err != nil {
		return nil, err
	}
	return scanSandboxRefs(rows)
}

func (s *systemStore) AllActiveSandboxPreviewRoutes(ctx context.Context) ([]core.SandboxPreviewRoute, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, node_id, preview_ports_json
		FROM sandboxes
		WHERE status = 'running' AND preview_ports_json <> '' AND preview_ports_json <> '[]'
		ORDER BY org_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.SandboxPreviewRoute
	for rows.Next() {
		var sbID, orgID, nodeID, previewJSON string
		if err := rows.Scan(&sbID, &orgID, &nodeID, &previewJSON); err != nil {
			return nil, err
		}
		ports, err := unmarshalSandboxPreviewPorts(previewJSON)
		if err != nil {
			return nil, fmt.Errorf("sandbox %s: %w", sbID, err)
		}
		for _, p := range ports {
			if p.Hostname == "" || p.BackendAddr == "" {
				continue
			}
			out = append(out, core.SandboxPreviewRoute{
				SandboxID:   sbID,
				OrgID:       orgID,
				NodeID:      nodeID,
				Hostname:    p.Hostname,
				BackendAddr: p.BackendAddr,
				Protected:   p.Protected,
				TokenHash:   p.TokenHash,
			})
		}
	}
	return out, rows.Err()
}

func (s *systemStore) PruneOldSandboxes(ctx context.Context, before time.Time) (int64, error) {
	b := ts(before)
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandboxes
		WHERE status NOT IN ('creating', 'running')
		  AND ((stopped_at > 0 AND stopped_at < ?) OR (stopped_at = 0 AND created_at < ?))`, b, b)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
