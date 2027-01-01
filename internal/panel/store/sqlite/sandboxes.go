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

// Isolated sandboxes, workspace snapshots, custom templates, and usage ledger (migrations 0107, 0108, 0110, 0111, 0129).

const sandboxCols = `id, org_id, project_id, created_by, name, template, image, registry_credential_id, node_id, container_id, status, cpu_milli, memory_mb, disk_mb, pids_limit, network_mode, egress_allowlist_json, runtime_mode, rootfs_mode, env_ciphertext, env_nonce, env_meta_json, preview_ports_json, from_snapshot_id, idle_timeout_seconds, last_activity_at, expires_at, hard_expires_at, error, created_at, stopped_at, storage_mode, workspace_mode, lifecycle_mode, idle_action, volume_name, external_user_id, token_epoch, checkpoint_state, checkpoint_id, checkpoint_key, checkpoint_size_bytes, checkpoint_cpu_sig, last_metered_at, egress_secrets_ciphertext, egress_secrets_nonce, egress_secrets_meta_json, startup_json, startup_env_ciphertext, startup_env_nonce`

const sandboxSnapshotCols = `id, org_id, sandbox_id, project_id, name, template, image, storage_key, sha256, size_bytes, created_by, created_at`

const sandboxTemplateCols = `id, org_id, created_by, name, description, image, registry_credential_id, cpu_milli, memory_mb, disk_mb, pids_limit, network_mode, egress_allowlist_json, runtime_mode, rootfs_mode, idle_timeout_seconds, env_ciphertext, env_nonce, env_meta_json, created_at, updated_at`

const sandboxUsageSliceCols = `org_id, project_id, sandbox_id, external_user_id, template, node_id, state, storage_mode, cpu_milli, memory_mb, disk_mb, window_start, duration_seconds, vcpu_seconds, cpu_core_seconds, memory_gib_seconds, storage_gib_seconds, net_rx_bytes, net_tx_bytes, data_rx_bytes, data_tx_bytes, exec_count`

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
	var storageMode, workspaceMode, lifecycleMode, idleAction, ckptState string
	var egressJSON, envMetaJSON, previewJSON, egressSecMetaJSON, startupJSON string
	var lastAct, exp, hardExp, created, stopped, lastMetered int64
	if err := s.Scan(
		&sb.ID, &sb.OrgID, &sb.ProjectID, &sb.CreatedBy, &sb.Name, &sb.Template, &sb.Image,
		&sb.RegistryCredentialID, &sb.NodeID, &sb.ContainerID, &status,
		&sb.CPUMilli, &sb.MemoryMB, &sb.DiskMB, &sb.PidsLimit,
		&netMode, &egressJSON, &rtMode, &rootfsMode,
		&sb.EnvCiphertext, &sb.EnvNonce, &envMetaJSON, &previewJSON,
		&sb.FromSnapshotID, &sb.IdleTimeoutSeconds,
		&lastAct, &exp, &hardExp, &sb.Error, &created, &stopped,
		&storageMode, &workspaceMode, &lifecycleMode, &idleAction,
		&sb.VolumeName, &sb.ExternalUserID, &sb.TokenEpoch,
		&ckptState, &sb.CheckpointID, &sb.CheckpointKey, &sb.CheckpointSizeBytes, &sb.CheckpointCPUSig,
		&lastMetered, &sb.EgressSecretsCiphertext, &sb.EgressSecretsNonce, &egressSecMetaJSON,
		&startupJSON, &sb.StartupEnvCiphertext, &sb.StartupEnvNonce,
	); err != nil {
		return nil, err
	}
	sb.Status = core.SandboxStatus(status)
	sb.NetworkMode = core.SandboxNetworkMode(netMode)
	sb.RuntimeMode = core.SandboxRuntimeMode(rtMode)
	sb.RootfsMode = core.SandboxRootfsMode(rootfsMode)
	sb.StorageMode = core.SandboxStorageMode(storageMode)
	if sb.StorageMode == "" {
		sb.StorageMode = core.SandboxStorageTmpfs
	}
	sb.WorkspaceMode = core.SandboxWorkspaceMode(workspaceMode)
	if sb.WorkspaceMode == "" {
		sb.WorkspaceMode = core.SandboxWorkspaceWrite
	}
	sb.LifecycleMode = core.SandboxLifecycleMode(lifecycleMode)
	if sb.LifecycleMode == "" {
		sb.LifecycleMode = core.SandboxLifecycleEphemeral
	}
	sb.IdleAction = core.SandboxIdleAction(idleAction)
	if sb.IdleAction == "" {
		sb.IdleAction = core.SandboxIdleKill
	}
	sb.CheckpointState = core.SandboxCheckpointState(ckptState)
	if sb.CheckpointState == "" {
		sb.CheckpointState = core.SandboxCheckpointNone
	}
	if sb.TokenEpoch <= 0 {
		sb.TokenEpoch = 1
	}
	sb.LastActivityAt = fromTS(lastAct)
	sb.ExpiresAt = fromTS(exp)
	sb.HardExpiresAt = fromTS(hardExp)
	sb.CreatedAt = fromTS(created)
	sb.StoppedAt = fromTS(stopped)
	sb.LastMeteredAt = fromTS(lastMetered)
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
	if egressSecMetaJSON != "" && egressSecMetaJSON != "[]" && egressSecMetaJSON != "null" {
		if err := json.Unmarshal([]byte(egressSecMetaJSON), &sb.EgressSecretsMeta); err != nil {
			return nil, fmt.Errorf("sandbox %s egress_secrets_meta: %w", sb.ID, err)
		}
	}
	if startupJSON != "" {
		if err := json.Unmarshal([]byte(startupJSON), &sb.Startup); err != nil {
			return nil, fmt.Errorf("sandbox %s startup: %w", sb.ID, err)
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
		&snap.ID, &snap.OrgID, &snap.SandboxID, &snap.ProjectID, &snap.Name, &snap.Template, &snap.Image,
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
	if sb.StorageMode == "" {
		sb.StorageMode = core.SandboxStorageTmpfs
	}
	if sb.WorkspaceMode == "" {
		sb.WorkspaceMode = core.SandboxWorkspaceWrite
	}
	if sb.LifecycleMode == "" {
		sb.LifecycleMode = core.SandboxLifecycleEphemeral
	}
	if sb.IdleAction == "" {
		sb.IdleAction = core.SandboxIdleKill
	}
	if sb.TokenEpoch <= 0 {
		sb.TokenEpoch = 1
	}
	if sb.CheckpointState == "" {
		sb.CheckpointState = core.SandboxCheckpointNone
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
	egressSecMetaJSON := "[]"
	if len(sb.EgressSecretsMeta) > 0 {
		b, err := json.Marshal(sb.EgressSecretsMeta)
		if err != nil {
			return fmt.Errorf("sandbox egress_secrets_meta: %w", err)
		}
		egressSecMetaJSON = string(b)
	}
	startupJSON := ""
	if sb.Startup != nil {
		st := *sb.Startup
		st.Status = nil
		b, err := json.Marshal(st)
		if err != nil {
			return fmt.Errorf("sandbox startup: %w", err)
		}
		startupJSON = string(b)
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
	esCipher, esNonce := sb.EgressSecretsCiphertext, sb.EgressSecretsNonce
	if esCipher == nil {
		esCipher = []byte{}
	}
	if esNonce == nil {
		esNonce = []byte{}
	}
	suCipher, suNonce := sb.StartupEnvCiphertext, sb.StartupEnvNonce
	if suCipher == nil {
		suCipher = []byte{}
	}
	if suNonce == nil {
		suNonce = []byte{}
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
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO sandboxes(`+sandboxCols+`) VALUES (`+placeholders(50)+`)`,
			sb.ID, t.org, sb.ProjectID, sb.CreatedBy, sb.Name, sb.Template, sb.Image,
			sb.RegistryCredentialID, sb.NodeID, sb.ContainerID, string(sb.Status),
			sb.CPUMilli, sb.MemoryMB, sb.DiskMB, sb.PidsLimit,
			string(sb.NetworkMode), egressJSON, string(sb.RuntimeMode), string(sb.RootfsMode),
			envCipher, envNonce, envMetaJSON, previewJSON,
			sb.FromSnapshotID, sb.IdleTimeoutSeconds,
			ts(sb.LastActivityAt), ts(sb.ExpiresAt), ts(sb.HardExpiresAt), sb.Error, ts(sb.CreatedAt), ts(sb.StoppedAt),
			string(sb.StorageMode), string(sb.WorkspaceMode), string(sb.LifecycleMode), string(sb.IdleAction),
			sb.VolumeName, sb.ExternalUserID, sb.TokenEpoch,
			string(sb.CheckpointState), sb.CheckpointID, sb.CheckpointKey, sb.CheckpointSizeBytes, sb.CheckpointCPUSig,
			ts(sb.LastMeteredAt), esCipher, esNonce, egressSecMetaJSON,
			startupJSON, suCipher, suNonce,
		)
		return mapErr(err, "sandbox")
	})
}

func (s *orgStore) Sandbox(ctx context.Context, id string) (*core.Sandbox, error) {
	sb, err := scanSandbox(s.d.q.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE org_id = ? AND id = ?`, s.org, id))
	return sb, mapErr(err, "sandbox")
}

func (s *orgStore) Sandboxes(ctx context.Context, status, nodeID string, limit int) ([]core.Sandbox, error) {
	return s.SandboxesFiltered(ctx, store.SandboxFilter{
		Status: status,
		NodeID: nodeID,
		Limit:  limit,
	})
}

func (s *orgStore) SandboxesFiltered(ctx context.Context, f store.SandboxFilter) ([]core.Sandbox, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT ` + sandboxCols + ` FROM sandboxes WHERE org_id = ?`
	args := []any{s.org}
	if f.Status != "" {
		q += ` AND status = ?`
		args = append(args, f.Status)
	}
	if f.NodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, f.NodeID)
	}
	if f.ProjectID != "" {
		q += ` AND project_id = ?`
		args = append(args, f.ProjectID)
	}
	if f.ExternalUserID != "" {
		q += ` AND external_user_id = ?`
		args = append(args, f.ExternalUserID)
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
			WHERE org_id = ? AND id = ? AND status IN ('creating', 'running', 'starting', 'resuming')`,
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

func (s *orgStore) SetSandboxHardExpiresAt(ctx context.Context, id string, hardExpiresAt time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE sandboxes SET hard_expires_at = ? WHERE org_id = ? AND id = ?`, ts(hardExpiresAt), s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) UpdateSandboxCheckpoint(ctx context.Context, id string, state core.SandboxCheckpointState, checkpointID, checkpointKey string, sizeBytes int64, cpuSig string) error {
	if state == "" {
		state = core.SandboxCheckpointNone
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE sandboxes
		SET checkpoint_state = ?, checkpoint_id = ?, checkpoint_key = ?, checkpoint_size_bytes = ?, checkpoint_cpu_sig = ?
		WHERE org_id = ? AND id = ?`,
		string(state), checkpointID, checkpointKey, sizeBytes, cpuSig, s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) BumpSandboxTokenEpoch(ctx context.Context, id string) (int, error) {
	var epoch int
	err := s.tx(ctx, func(t *orgStore) error {
		if err := t.d.q.QueryRowContext(ctx, `UPDATE sandboxes
			SET token_epoch = token_epoch + 1
			WHERE org_id = ? AND id = ?
			RETURNING token_epoch`, t.org, id).Scan(&epoch); err != nil {
			return mapErr(err, "sandbox")
		}
		return nil
	})
	return epoch, err
}

func (s *orgStore) UpdateSandboxMeteredAt(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE sandboxes
		SET last_metered_at = CASE WHEN last_metered_at < ? THEN ? ELSE last_metered_at END
		WHERE org_id = ? AND id = ?`, ts(at), ts(at), s.org, id)
	return affected(res, err, "sandbox")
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
			WHERE org_id = ? AND id = ? AND status IN ('creating', 'running', 'starting', 'resuming')`,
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
	res, err := s.d.q.ExecContext(ctx, `UPDATE sandboxes SET env_ciphertext = ?, env_nonce = ?, egress_secrets_ciphertext = ?, egress_secrets_nonce = ?, startup_env_ciphertext = ?, startup_env_nonce = ? WHERE org_id = ? AND id = ?`,
		[]byte{}, []byte{}, []byte{}, []byte{}, []byte{}, []byte{}, s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) ReleaseSandboxVolume(ctx context.Context, id string, final core.SandboxStatus, reason string, at, retryAt time.Time) error {
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE sandboxes SET volume_name = '', status = ?, error = ?, stopped_at = ?
			WHERE org_id = ? AND id = ?`, string(final), reason, ts(at), t.org, id)
		if err := affected(res, err, "sandbox"); err != nil {
			return err
		}
		if err := t.ClearSandboxSecrets(ctx, id); err != nil {
			return err
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO sandbox_removals (sandbox_id, org_id, node_id, created_at, next_at)
			SELECT id, org_id, node_id, CAST(? AS BIGINT), CAST(? AS BIGINT) FROM sandboxes
			WHERE org_id = ? AND id = ? AND node_id IN (SELECT id FROM nodes)
			ON CONFLICT (sandbox_id) DO NOTHING`, ts(at), ts(retryAt), t.org, id)
		return err
	})
}

func (s *orgStore) FinishSandboxRemoval(ctx context.Context, id string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM sandbox_removals WHERE org_id = ? AND sandbox_id = ?`, s.org, id)
	return err
}

func (s *orgStore) UpdateSandboxImage(ctx context.Context, id, template, image, registryCredentialID string) error {
	if image == "" {
		return fmt.Errorf("sandbox image required: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		if registryCredentialID != "" {
			if _, err := t.RegistryCredential(ctx, registryCredentialID); err != nil {
				return err
			}
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE sandboxes SET template = ?, image = ?, registry_credential_id = ?
			WHERE org_id = ? AND id = ? AND status = 'stopped' AND storage_mode = 'volume' AND volume_name <> ''`,
			template, image, registryCredentialID, t.org, id)
		return affected(res, err, "sandbox")
	})
}

func (s *orgStore) DeleteSandbox(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandboxes WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "sandbox")
}

func (s *orgStore) ActiveSandboxUsage(ctx context.Context) (count, cpuMilli, memoryMB int, err error) {
	var c, cpu, mem int64
	err = s.d.q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(cpu_milli), 0), COALESCE(SUM(memory_mb), 0)
		FROM sandboxes WHERE org_id = ? AND status IN ('creating', 'running', 'starting', 'resuming')`, s.org).
		Scan(&c, &cpu, &mem)
	return int(c), int(cpu), int(mem), err
}

func (s *orgStore) RetainedSandboxUsage(ctx context.Context) (pausedCount int, storageMB int64, err error) {
	var paused, volMB, ckptBytes int64
	err = s.d.q.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN status IN ('paused', 'pausing') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN storage_mode = 'volume' AND status NOT IN ('expired', 'failed') THEN disk_mb ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN checkpoint_state <> 'none' AND status NOT IN ('expired', 'failed') THEN checkpoint_size_bytes ELSE 0 END), 0)
		FROM sandboxes WHERE org_id = ?`, s.org).Scan(&paused, &volMB, &ckptBytes)
	if err != nil {
		return 0, 0, err
	}
	ckptMB := (ckptBytes + (1 << 20) - 1) >> 20
	return int(paused), volMB + ckptMB, nil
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
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO sandbox_snapshots(`+sandboxSnapshotCols+`) VALUES (`+placeholders(12)+`)`,
			snap.ID, t.org, snap.SandboxID, snap.ProjectID, snap.Name, snap.Template, snap.Image,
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

// ---- P2f immutable sandbox usage ledger (migration 0111) ----

func (s *orgStore) InsertSandboxUsageSlice(ctx context.Context, slice *core.SandboxUsageSlice) (bool, error) {
	if slice == nil || slice.SandboxID == "" || slice.WindowStart.IsZero() {
		return false, fmt.Errorf("sandbox usage slice: sandbox_id and window_start required: %w", core.ErrInvalid)
	}
	win := slice.WindowStart.UTC().Truncate(time.Second)
	storageMode := slice.StorageMode
	if storageMode == "" {
		storageMode = core.SandboxStorageTmpfs
	}
	var inserted bool
	err := s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO sandbox_usage_slices(`+sandboxUsageSliceCols+`)
			VALUES (`+placeholders(22)+`)
			ON CONFLICT(sandbox_id, window_start) DO NOTHING`,
			t.org, slice.ProjectID, slice.SandboxID, slice.ExternalUserID, slice.Template, slice.NodeID,
			string(slice.State), string(storageMode), slice.CPUMilli, slice.MemoryMB, slice.DiskMB,
			ts(win), slice.DurationSeconds,
			slice.VCPUSeconds, slice.CPUCoreSeconds, slice.MemoryGiBSeconds, slice.StorageGiBSeconds,
			slice.NetRxBytes, slice.NetTxBytes, slice.DataRxBytes, slice.DataTxBytes, slice.ExecCount,
		)
		if err != nil {
			return mapErr(err, "sandbox usage slice")
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		inserted = true
		var activeSec, pausedSec, stoppedSec int64
		switch slice.State {
		case core.SandboxPaused, core.SandboxPausing:
			pausedSec = slice.DurationSeconds
		case core.SandboxStopped:
			stoppedSec = slice.DurationSeconds
		default:
			activeSec = slice.DurationSeconds
		}
		dayUTC := win.Format("2006-01-02")
		storageHours := slice.StorageGiBSeconds / 3600.0
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO sandbox_usage_daily(
				org_id, day_utc, project_id, external_user_id, template,
				active_seconds, paused_seconds, stopped_seconds,
				vcpu_seconds, cpu_core_seconds, memory_gib_seconds, storage_gib_hours,
				net_rx_bytes, net_tx_bytes, data_rx_bytes, data_tx_bytes, exec_count
			) VALUES (`+placeholders(17)+`)
			ON CONFLICT(org_id, day_utc, project_id, external_user_id, template) DO UPDATE SET
				active_seconds = sandbox_usage_daily.active_seconds + excluded.active_seconds,
				paused_seconds = sandbox_usage_daily.paused_seconds + excluded.paused_seconds,
				stopped_seconds = sandbox_usage_daily.stopped_seconds + excluded.stopped_seconds,
				vcpu_seconds = sandbox_usage_daily.vcpu_seconds + excluded.vcpu_seconds,
				cpu_core_seconds = sandbox_usage_daily.cpu_core_seconds + excluded.cpu_core_seconds,
				memory_gib_seconds = sandbox_usage_daily.memory_gib_seconds + excluded.memory_gib_seconds,
				storage_gib_hours = sandbox_usage_daily.storage_gib_hours + excluded.storage_gib_hours,
				net_rx_bytes = sandbox_usage_daily.net_rx_bytes + excluded.net_rx_bytes,
				net_tx_bytes = sandbox_usage_daily.net_tx_bytes + excluded.net_tx_bytes,
				data_rx_bytes = sandbox_usage_daily.data_rx_bytes + excluded.data_rx_bytes,
				data_tx_bytes = sandbox_usage_daily.data_tx_bytes + excluded.data_tx_bytes,
				exec_count = sandbox_usage_daily.exec_count + excluded.exec_count`,
			t.org, dayUTC, slice.ProjectID, slice.ExternalUserID, slice.Template,
			activeSec, pausedSec, stoppedSec,
			slice.VCPUSeconds, slice.CPUCoreSeconds, slice.MemoryGiBSeconds, storageHours,
			slice.NetRxBytes, slice.NetTxBytes, slice.DataRxBytes, slice.DataTxBytes, slice.ExecCount,
		)
		return mapErr(err, "sandbox usage daily")
	})
	return inserted, err
}

func (s *orgStore) QuerySandboxUsage(ctx context.Context, q store.SandboxUsageQuery) ([]core.SandboxUsageBucket, error) {
	gran := q.Granularity
	if gran == "" {
		gran = "day"
	}
	groupBy := q.GroupBy
	if groupBy == "" {
		groupBy = "org"
	}
	limit := q.Limit
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}

	// Daily rollup path (permanent retention, fast pre-aggregated table).
	if gran == "day" && groupBy != "sandbox" {
		dimSelect, dimGroup := "''", ""
		switch groupBy {
		case "project":
			dimSelect, dimGroup = "project_id", ", project_id"
		case "external_user":
			dimSelect, dimGroup = "external_user_id", ", external_user_id"
		case "template":
			dimSelect, dimGroup = "template", ", template"
		case "org":
			dimSelect, dimGroup = "''", ""
		default:
			return nil, fmt.Errorf("invalid group_by %q: %w", groupBy, core.ErrInvalid)
		}
		sqlStr := `SELECT day_utc, ` + dimSelect + `,
			COALESCE(SUM(active_seconds), 0), COALESCE(SUM(paused_seconds), 0), COALESCE(SUM(stopped_seconds), 0),
			COALESCE(SUM(vcpu_seconds), 0), COALESCE(SUM(cpu_core_seconds), 0),
			COALESCE(SUM(memory_gib_seconds), 0), COALESCE(SUM(storage_gib_hours), 0),
			COALESCE(SUM(net_rx_bytes), 0), COALESCE(SUM(net_tx_bytes), 0),
			COALESCE(SUM(data_rx_bytes), 0), COALESCE(SUM(data_tx_bytes), 0),
			COALESCE(SUM(exec_count), 0)
			FROM sandbox_usage_daily WHERE org_id = ?`
		args := []any{s.org}
		if !q.From.IsZero() {
			sqlStr += ` AND day_utc >= ?`
			args = append(args, q.From.UTC().Format("2006-01-02"))
		}
		if !q.To.IsZero() {
			sqlStr += ` AND day_utc <= ?`
			args = append(args, q.To.UTC().Format("2006-01-02"))
		}
		if q.ProjectID != "" {
			sqlStr += ` AND project_id = ?`
			args = append(args, q.ProjectID)
		}
		if q.ExternalUserID != "" {
			sqlStr += ` AND external_user_id = ?`
			args = append(args, q.ExternalUserID)
		}
		if q.Template != "" {
			sqlStr += ` AND template = ?`
			args = append(args, q.Template)
		}
		sqlStr += ` GROUP BY day_utc` + dimGroup + ` ORDER BY day_utc ASC` + dimGroup + ` LIMIT ?`
		args = append(args, limit)
		rows, err := s.d.q.QueryContext(ctx, sqlStr, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []core.SandboxUsageBucket{}
		for rows.Next() {
			var b core.SandboxUsageBucket
			var dim string
			if err := rows.Scan(
				&b.Bucket, &dim,
				&b.ActiveSeconds, &b.PausedSeconds, &b.StoppedSeconds,
				&b.VCPUSeconds, &b.CPUCoreSeconds, &b.MemoryGiBSeconds, &b.StorageGiBHours,
				&b.NetRxBytes, &b.NetTxBytes, &b.DataRxBytes, &b.DataTxBytes, &b.ExecCount,
			); err != nil {
				return nil, err
			}
			assignUsageGroupDim(&b, groupBy, dim)
			out = append(out, b)
		}
		return out, rows.Err()
	}

	// High-resolution slice path (hourly or per-sandbox grouping).
	var bucketDiv int64
	switch gran {
	case "hour":
		bucketDiv = int64(time.Hour)
	case "day":
		bucketDiv = int64(24 * time.Hour)
	default:
		return nil, fmt.Errorf("invalid granularity %q: %w", gran, core.ErrInvalid)
	}
	dimSelect, dimGroup := "''", ""
	switch groupBy {
	case "org":
		dimSelect, dimGroup = "''", ""
	case "project":
		dimSelect, dimGroup = "project_id", ", project_id"
	case "external_user":
		dimSelect, dimGroup = "external_user_id", ", external_user_id"
	case "template":
		dimSelect, dimGroup = "template", ", template"
	case "sandbox":
		dimSelect, dimGroup = "sandbox_id", ", sandbox_id"
	default:
		return nil, fmt.Errorf("invalid group_by %q: %w", groupBy, core.ErrInvalid)
	}
	bucketExpr := fmt.Sprintf("(window_start / %d)", bucketDiv)
	sqlStr := `SELECT ` + bucketExpr + ` AS bucket_n, ` + dimSelect + `,
		COALESCE(SUM(CASE WHEN state NOT IN ('paused', 'pausing', 'stopped') THEN duration_seconds ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state IN ('paused', 'pausing') THEN duration_seconds ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'stopped' THEN duration_seconds ELSE 0 END), 0),
		COALESCE(SUM(vcpu_seconds), 0), COALESCE(SUM(cpu_core_seconds), 0),
		COALESCE(SUM(memory_gib_seconds), 0), COALESCE(SUM(storage_gib_seconds), 0) / 3600.0,
		COALESCE(SUM(net_rx_bytes), 0), COALESCE(SUM(net_tx_bytes), 0),
		COALESCE(SUM(data_rx_bytes), 0), COALESCE(SUM(data_tx_bytes), 0),
		COALESCE(SUM(exec_count), 0)
		FROM sandbox_usage_slices WHERE org_id = ?`
	args := []any{s.org}
	if !q.From.IsZero() {
		sqlStr += ` AND window_start >= ?`
		args = append(args, ts(q.From.UTC()))
	}
	if !q.To.IsZero() {
		sqlStr += ` AND window_start <= ?`
		args = append(args, ts(q.To.UTC()))
	}
	if q.ProjectID != "" {
		sqlStr += ` AND project_id = ?`
		args = append(args, q.ProjectID)
	}
	if q.ExternalUserID != "" {
		sqlStr += ` AND external_user_id = ?`
		args = append(args, q.ExternalUserID)
	}
	if q.Template != "" {
		sqlStr += ` AND template = ?`
		args = append(args, q.Template)
	}
	sqlStr += ` GROUP BY ` + bucketExpr + dimGroup + ` ORDER BY bucket_n ASC` + dimGroup + ` LIMIT ?`
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.SandboxUsageBucket{}
	for rows.Next() {
		var b core.SandboxUsageBucket
		var bucketN int64
		var dim string
		if err := rows.Scan(
			&bucketN, &dim,
			&b.ActiveSeconds, &b.PausedSeconds, &b.StoppedSeconds,
			&b.VCPUSeconds, &b.CPUCoreSeconds, &b.MemoryGiBSeconds, &b.StorageGiBHours,
			&b.NetRxBytes, &b.NetTxBytes, &b.DataRxBytes, &b.DataTxBytes, &b.ExecCount,
		); err != nil {
			return nil, err
		}
		bt := time.Unix(0, bucketN*bucketDiv).UTC()
		if gran == "hour" {
			b.Bucket = bt.Format("2006-01-02T15:00:00Z")
		} else {
			b.Bucket = bt.Format("2006-01-02")
		}
		assignUsageGroupDim(&b, groupBy, dim)
		out = append(out, b)
	}
	return out, rows.Err()
}

func assignUsageGroupDim(b *core.SandboxUsageBucket, groupBy, dim string) {
	switch groupBy {
	case "project":
		b.ProjectID = dim
	case "external_user":
		b.ExternalUserID = dim
	case "template":
		b.Template = dim
	case "sandbox":
		b.SandboxID = dim
	}
}

func (s *orgStore) ListSandboxUsageSlices(ctx context.Context, q store.SandboxUsageQuery) ([]core.SandboxUsageSlice, error) {
	limit := q.Limit
	if limit <= 0 || limit > 50000 {
		limit = 10000
	}
	sqlStr := `SELECT ` + sandboxUsageSliceCols + ` FROM sandbox_usage_slices WHERE org_id = ?`
	args := []any{s.org}
	if !q.From.IsZero() {
		sqlStr += ` AND window_start >= ?`
		args = append(args, ts(q.From.UTC()))
	}
	if !q.To.IsZero() {
		sqlStr += ` AND window_start <= ?`
		args = append(args, ts(q.To.UTC()))
	}
	if q.ProjectID != "" {
		sqlStr += ` AND project_id = ?`
		args = append(args, q.ProjectID)
	}
	if q.ExternalUserID != "" {
		sqlStr += ` AND external_user_id = ?`
		args = append(args, q.ExternalUserID)
	}
	if q.Template != "" {
		sqlStr += ` AND template = ?`
		args = append(args, q.Template)
	}
	sqlStr += ` ORDER BY window_start ASC, sandbox_id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.SandboxUsageSlice{}
	for rows.Next() {
		var sl core.SandboxUsageSlice
		var state, storageMode string
		var win int64
		if err := rows.Scan(
			&sl.OrgID, &sl.ProjectID, &sl.SandboxID, &sl.ExternalUserID, &sl.Template, &sl.NodeID,
			&state, &storageMode, &sl.CPUMilli, &sl.MemoryMB, &sl.DiskMB, &win, &sl.DurationSeconds,
			&sl.VCPUSeconds, &sl.CPUCoreSeconds, &sl.MemoryGiBSeconds, &sl.StorageGiBSeconds,
			&sl.NetRxBytes, &sl.NetTxBytes, &sl.DataRxBytes, &sl.DataTxBytes, &sl.ExecCount,
		); err != nil {
			return nil, err
		}
		sl.State = core.SandboxStatus(state)
		sl.StorageMode = core.SandboxStorageMode(storageMode)
		sl.WindowStart = fromTS(win)
		out = append(out, sl)
	}
	return out, rows.Err()
}

// ---- SystemStore methods for reaper, Hello reconciliation, drain, metering, and preview routes ----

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
		var status, storageMode string
		var created int64
		if err := rows.Scan(&r.ID, &r.OrgID, &r.NodeID, &r.ContainerID, &status, &storageMode, &created); err != nil {
			return nil, err
		}
		r.Status = core.SandboxStatus(status)
		r.StorageMode = core.SandboxStorageMode(storageMode)
		if r.StorageMode == "" {
			r.StorageMode = core.SandboxStorageTmpfs
		}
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
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, node_id, container_id, status, storage_mode, created_at
		FROM sandboxes
		WHERE status IN ('creating', 'running', 'starting')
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
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, node_id, container_id, status, storage_mode, created_at
		FROM sandboxes
		WHERE node_id = ? AND status IN ('creating', 'running', 'starting', 'resuming')
		ORDER BY created_at ASC, id ASC`, nodeID)
	if err != nil {
		return nil, err
	}
	return scanSandboxRefs(rows)
}

func (s *systemStore) PausedSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error) {
	if nodeID == "" {
		return nil, nil
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, node_id, container_id, status, storage_mode, created_at
		FROM sandboxes
		WHERE node_id = ? AND status IN ('paused', 'pausing')
		ORDER BY created_at ASC, id ASC`, nodeID)
	if err != nil {
		return nil, err
	}
	return scanSandboxRefs(rows)
}

func (s *systemStore) SandboxRemovalsByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT sandbox_id, org_id, node_id FROM sandbox_removals
		WHERE node_id = ? ORDER BY created_at, sandbox_id`, nodeID)
	if err != nil {
		return nil, err
	}
	return scanRemovals(rows)
}

func (s *systemStore) ClaimSandboxRemovals(ctx context.Context, now, next time.Time, limit int) ([]core.SandboxRef, error) {
	rows, err := s.d.q.QueryContext(ctx, `UPDATE sandbox_removals SET next_at = ?
		WHERE sandbox_id IN (SELECT sandbox_id FROM sandbox_removals WHERE next_at <= ? ORDER BY next_at, sandbox_id LIMIT ?)
		RETURNING sandbox_id, org_id, node_id`, ts(next), ts(now), limit)
	if err != nil {
		return nil, err
	}
	return scanRemovals(rows)
}

func scanRemovals(rows *sql.Rows) ([]core.SandboxRef, error) {
	defer rows.Close()
	var out []core.SandboxRef
	for rows.Next() {
		var r core.SandboxRef
		if err := rows.Scan(&r.ID, &r.OrgID, &r.NodeID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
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

func (s *systemStore) MeterableSandboxes(ctx context.Context) ([]core.Sandbox, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes
		WHERE status IN ('running', 'paused', 'pausing')
		   OR (status = 'stopped' AND storage_mode = 'volume')
		ORDER BY org_id, id`)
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

func (s *systemStore) PruneOldSandboxes(ctx context.Context, before time.Time) (int64, error) {
	b := ts(before)
	// Never prune active sandboxes, paused sandboxes, stopped sandboxes that still own a
	// persistent volume or memory checkpoint, or persistent sandboxes an older release marked
	// expired when a stop failed: the row is the only record of where their files are. Usage ledger tables have no FK to sandboxes,
	// so billing history survives row pruning.
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandboxes
		WHERE (status IN ('expired', 'failed')
		       OR (status = 'stopped' AND storage_mode <> 'volume' AND checkpoint_state = 'none'))
		  AND NOT (status = 'expired' AND lifecycle_mode = 'persistent' AND volume_name <> '')
		  AND ((stopped_at > 0 AND stopped_at < ?) OR (stopped_at = 0 AND created_at < ?))`, b, b)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *systemStore) PruneOldSandboxUsageSlices(ctx context.Context, before time.Time) (int64, error) {
	const (
		chunkSize = 5000
		maxChunks = 20
	)
	cutoff := ts(before.UTC())
	var total int64
	for range maxChunks {
		res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandbox_usage_slices
			WHERE (sandbox_id, window_start) IN (
				SELECT sandbox_id, window_start FROM sandbox_usage_slices WHERE window_start < ? LIMIT ?
			)`, cutoff, chunkSize)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < chunkSize {
			break
		}
	}
	return total, nil
}

func (s *systemStore) RecordRevokedSandboxJTI(ctx context.Context, jti, orgID, sandboxID string, expiresAt time.Time) error {
	if jti == "" || orgID == "" || sandboxID == "" {
		return fmt.Errorf("revoked sandbox jti: jti, org_id and sandbox_id required: %w", core.ErrInvalid)
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO sandbox_revoked_jtis(jti, org_id, sandbox_id, expires_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(jti) DO UPDATE SET expires_at = CASE WHEN excluded.expires_at > sandbox_revoked_jtis.expires_at THEN excluded.expires_at ELSE sandbox_revoked_jtis.expires_at END`,
		jti, orgID, sandboxID, ts(expiresAt.UTC()))
	return mapErr(err, "sandbox revoked jti")
}

func (s *systemStore) ListActiveRevokedSandboxJTIs(ctx context.Context, at time.Time) (map[string]int64, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT jti, expires_at FROM sandbox_revoked_jtis WHERE expires_at > ?`, ts(at.UTC()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var jti string
		var expNS int64
		if err := rows.Scan(&jti, &expNS); err != nil {
			return nil, err
		}
		out[jti] = fromTS(expNS).Unix()
	}
	return out, rows.Err()
}

func (s *systemStore) PruneExpiredSandboxJTIs(ctx context.Context, at time.Time) (int64, error) {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM sandbox_revoked_jtis WHERE expires_at <= ?`, ts(at.UTC()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *systemStore) ListSandboxTokenEpochs(ctx context.Context) (map[string]int, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, token_epoch FROM sandboxes WHERE token_epoch > 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var ep int
		if err := rows.Scan(&id, &ep); err != nil {
			return nil, err
		}
		out[id] = ep
	}
	return out, rows.Err()
}
