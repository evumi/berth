package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

type sandboxCheckpointCaps interface {
	SandboxCheckpoint(nodeID string) bool
}

type sandboxEgressCaps interface {
	SandboxEgressIsolation(nodeID string) bool
}

// PauseInput controls memory-level pausing of a running sandbox.
type PauseInput struct {
	ArchiveToS3 bool   `json:"archive_to_s3,omitempty"`
	Fallback    string `json:"fallback,omitempty"` // "" | "stop"
}

// ResumeInput controls restoring a paused sandbox.
type ResumeInput struct {
	Fallback string `json:"fallback,omitempty"` // "" | "cold_start"
}

// ResumeResult wraps the resumed sandbox alongside whether memory or cold_start was used.
type ResumeResult struct {
	Sandbox      *core.Sandbox `json:"sandbox"`
	RestoredMode string        `json:"restored_mode"` // "memory" | "cold_start"
}

// ForkInput configures cloning a running sandbox's workspace into a new sandbox.
type ForkInput struct {
	Name               string                    `json:"name,omitempty"`
	ProjectID          string                    `json:"project_id,omitempty"`
	CPUMilli           int                       `json:"cpu_milli,omitempty"`
	MemoryMB           int                       `json:"memory_mb,omitempty"`
	DiskMB             int                       `json:"disk_mb,omitempty"`
	NetworkMode        core.SandboxNetworkMode   `json:"network_mode,omitempty"`
	EgressAllowlist    []string                  `json:"egress_allowlist,omitempty"`
	WorkspaceMode      core.SandboxWorkspaceMode `json:"workspace_mode,omitempty"`
	StorageMode        core.SandboxStorageMode   `json:"storage_mode,omitempty"`
	LifecycleMode      core.SandboxLifecycleMode `json:"lifecycle_mode,omitempty"`
	IdleAction         core.SandboxIdleAction    `json:"idle_action,omitempty"`
	IdleTimeoutSeconds int                       `json:"idle_timeout_seconds,omitempty"`
	ExternalUserID     string                    `json:"external_user_id,omitempty"`
}

func (m *Manager) nodeSupportsCheckpoint(nodeID string) bool {
	if m.agents == nil || nodeID == "" {
		return false
	}
	if capSrc, ok := m.agents.(sandboxCheckpointCaps); ok {
		return capSrc.SandboxCheckpoint(nodeID)
	}
	return false
}

// openStoredSandboxSecrets decrypts the sandbox's sealed env map, egress secrets, and optional
// registry credential so StartSandbox and cold-start Resume can recreate the container identically.
func (m *Manager) buildStoredCreateSpec(ctx context.Context, orgID string, sbx *core.Sandbox) (*agentpb.CreateSandbox, []string, error) {
	os := m.store.Org(orgID)
	var envMap map[string]string
	var redactVals []string
	if len(sbx.EnvCiphertext) > 0 && len(sbx.EnvNonce) > 0 {
		if m.secrets == nil {
			return nil, nil, &UnavailableError{Message: "secret decryption is unavailable"}
		}
		raw, err := m.secrets.OpenOrgSecret(ctx, orgID, sandboxEnvSecretPurpose, sbx.ID, sbx.EnvCiphertext, sbx.EnvNonce)
		if err != nil {
			return nil, nil, fmt.Errorf("open sandbox env: %w", err)
		}
		err = json.Unmarshal(raw, &envMap)
		clear(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("decode sandbox env: %w", err)
		}
		_, rv, verr := validateEnv(envMap, "env")
		if verr != nil {
			return nil, nil, verr
		}
		redactVals = append(redactVals, rv...)
	}

	startup, err := m.openStartup(ctx, orgID, sbx)
	if err != nil {
		return nil, nil, err
	}
	redactVals = append(redactVals, startup.redact...)

	var pbEgress []*agentpb.SandboxEgressSecret
	if len(sbx.EgressSecretsCiphertext) > 0 && len(sbx.EgressSecretsNonce) > 0 {
		if m.secrets == nil {
			return nil, nil, &UnavailableError{Message: "secret decryption is unavailable"}
		}
		raw, err := m.secrets.OpenOrgSecret(ctx, orgID, sandboxEgressSecretPurpose, sbx.ID, sbx.EgressSecretsCiphertext, sbx.EgressSecretsNonce)
		if err != nil {
			return nil, nil, fmt.Errorf("open sandbox egress secrets: %w", err)
		}
		var list []core.SandboxEgressSecretInput
		err = json.Unmarshal(raw, &list)
		clear(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("decode sandbox egress secrets: %w", err)
		}
		for _, es := range list {
			pbEgress = append(pbEgress, &agentpb.SandboxEgressSecret{
				Name:           es.Name,
				TargetBaseUrl:  es.TargetBaseURL,
				HeaderName:     es.HeaderName,
				HeaderPrefix:   es.HeaderPrefix,
				SecretValue:    es.Value,
				EnvBaseUrl:     es.EnvBaseURL,
				EnvPlaceholder: es.EnvPlaceholder,
			})
			if es.Value != "" {
				redactVals = append(redactVals, es.Value)
			}
		}
	}

	var regAuth *agentpb.RegistryAuth
	if sbx.RegistryCredentialID != "" {
		cred, err := os.RegistryCredential(ctx, sbx.RegistryCredentialID)
		if err != nil {
			return nil, nil, err
		}
		if m.secrets == nil {
			return nil, nil, &UnavailableError{Message: "registry credential decryption is unavailable"}
		}
		sealed, err := os.RegistryCredentialSecret(ctx, cred.ID)
		if err != nil {
			return nil, nil, err
		}
		pw, err := m.secrets.OpenOrgSecret(ctx, orgID, registryCredSecretPurpose, cred.ID, sealed.Cipher, sealed.Nonce)
		if err != nil {
			return nil, nil, fmt.Errorf("decrypt registry credential: %w", err)
		}
		regAuth = &agentpb.RegistryAuth{Username: cred.Username, Password: string(pw)}
		redactVals = append(redactVals, regAuth.Password, regAuth.Username+":"+regAuth.Password)
		clear(pw)
	}

	var hardDL int64
	if !sbx.HardExpiresAt.IsZero() {
		hardDL = sbx.HardExpiresAt.Unix()
	}
	spec := &agentpb.CreateSandbox{
		SandboxId:        sbx.ID,
		OrgId:            orgID,
		Image:            sbx.Image,
		RegistryAuth:     regAuth,
		CpuMilli:         int32(sbx.CPUMilli),
		MemoryMb:         int32(sbx.MemoryMB),
		DiskMb:           int32(sbx.DiskMB),
		PidsLimit:        int32(sbx.PidsLimit),
		NetworkMode:      string(sbx.NetworkMode),
		EgressAllowlist:  slices.Clone(sbx.EgressAllowlist),
		EgressSecrets:    pbEgress,
		UseRunsc:         sbx.RuntimeMode == core.SandboxRuntimeRunsc,
		ReadonlyRootfs:   sbx.RootfsMode == core.SandboxRootfsReadonly,
		Env:              envMap,
		Redact:           redactVals,
		HardDeadlineUnix: hardDL,
		StorageMode:      string(sbx.StorageMode),
		WorkspaceMode:    string(sbx.WorkspaceMode),
		VolumeName:       sbx.VolumeName,
		TokenEpoch:       int32(max(sbx.TokenEpoch, 1)),
		Persistent:       sbx.LifecycleMode == core.SandboxLifecyclePersistent,
		Startup:          startup.proto(),
		NestedSandbox:    imageNestsSandbox(sbx.Image),
	}
	return spec, redactVals, nil
}

// Stop cleanly stops a volume-backed sandbox while preserving its named workspace volume and
// encrypted env/egress_secrets so Start can boot it back up later.
func (m *Manager) Stop(ctx context.Context, orgID, actorUserID, sandboxID string) (*core.Sandbox, error) {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()
	return m.stopLocked(ctx, orgID, actorUserID, sandboxID, "")
}

func (m *Manager) stopLocked(ctx context.Context, orgID, actorUserID, sandboxID, reason string) (*core.Sandbox, error) {
	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.StorageMode != core.SandboxStorageVolume {
		return nil, &StateError{Message: "stop is only supported for storage_mode=volume sandboxes; use kill for tmpfs sandboxes"}
	}
	if sbx.Status == core.SandboxStopped {
		return m.sanitizeSandbox(sbx), nil
	}
	if sbx.Status != core.SandboxRunning && sbx.Status != core.SandboxPaused {
		return nil, &StateError{Message: fmt.Sprintf("cannot stop sandbox in status %s", sbx.Status)}
	}

	m.settleBeforeTransition(ctx, sbx)

	if sbx.NodeID != "" && m.agents != nil {
		callCtx, cancel := context.WithTimeout(ctx, defaultStopTimeout)
		res, sendErr := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
			Cmd: &agentpb.PanelMessage_StopSandbox{
				StopSandbox: &agentpb.StopSandbox{
					SandboxId:  sbx.ID,
					OrgId:      orgID,
					KeepVolume: true,
				},
			},
		})
		cancel()
		if sendErr != nil {
			if errors.Is(sendErr, agentsrv.ErrNodeOffline) || errors.Is(sendErr, agentsrv.ErrSandboxesUnsupported) {
				return nil, &UnavailableError{Message: sendErr.Error(), Err: sendErr}
			}
			return nil, fmt.Errorf("stop sandbox on node: %w", sendErr)
		}
		if !res.GetOk() {
			return nil, &UnavailableError{Message: res.GetError()}
		}
	}

	hadPreview := len(sbx.PreviewPorts) > 0
	now := m.now()
	if err := os.UpdateSandboxState(ctx, sbx.ID, core.SandboxStopped, "", reason, now); err != nil {
		return nil, err
	}
	if sbx.CheckpointState != "" && sbx.CheckpointState != core.SandboxCheckpointNone {
		_ = os.UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointNone, "", "", 0, "")
	}
	if sbx.CheckpointKey != "" {
		m.deleteCheckpointArchiveBestEffort(ctx, orgID, sbx.CheckpointKey)
	}
	if hadPreview {
		_ = os.UpdateSandboxPreviewPorts(ctx, sbx.ID, nil)
		m.bestEffortRefreshRoutes(ctx)
	}
	m.recordAudit(ctx, orgID, actorUserID, "sandbox.stop", audit.Target("sandbox", sbx.ID), map[string]any{
		"reason": reason,
	})
	return m.Get(ctx, orgID, sbx.ID)
}

// Start boots a previously stopped volume-backed sandbox back up on its pinned worker node.
func (m *Manager) Start(ctx context.Context, orgID, actorUserID, sandboxID string) (*core.Sandbox, error) {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.StorageMode != core.SandboxStorageVolume {
		return nil, &StateError{Message: "start is only supported for storage_mode=volume sandboxes"}
	}
	if sbx.Status != core.SandboxStopped {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s, not stopped", sbx.Status)}
	}
	if sbx.VolumeName == "" {
		return nil, &StateError{Message: "sandbox was killed and its workspace volume was removed"}
	}
	if sbx.NodeID == "" || m.agents == nil {
		return nil, &UnavailableError{Message: "sandbox worker node is unavailable"}
	}

	m.settleBeforeTransition(ctx, sbx)

	spec, secretsList, err := m.buildStoredCreateSpec(ctx, orgID, sbx)
	if err != nil {
		return nil, err
	}
	now := m.now()
	var hardExp time.Time
	if sbx.LifecycleMode != core.SandboxLifecyclePersistent {
		hardExp = now.Add(core.MaxSandboxHardLifetime)
		spec.HardDeadlineUnix = hardExp.Unix()
	}

	unmark := m.markCreating(sbx.ID)
	defer unmark()

	unlockQuota := quota.Lock(orgID)
	if m.quota != nil {
		if err := m.quota.CheckSandbox(ctx, os, sbx.CPUMilli, sbx.MemoryMB); err != nil {
			unlockQuota()
			return nil, err
		}
	}
	if err := os.UpdateSandboxState(ctx, sbx.ID, core.SandboxStarting, "", "", time.Time{}); err != nil {
		unlockQuota()
		return nil, err
	}
	unlockQuota()

	callCtx, cancel := context.WithTimeout(ctx, m.createTimeout)
	res, sendErr := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_StartSandbox{
			StartSandbox: &agentpb.StartSandbox{Spec: spec},
		},
	})
	cancel()
	if sendErr != nil || !res.GetOk() {
		rawErr := ""
		if sendErr != nil {
			rawErr = sendErr.Error()
		} else {
			rawErr = res.GetError()
		}
		safeErr := scrubSecrets(rawErr, secretsList...)
		if sendErr != nil && !isSandboxCmdNotDispatched(sendErr) {
			// The node may still finish this start; do not leave a container behind a stopped record.
			m.bestEffortStop(sbx.NodeID, orgID, sbx.ID, true)
		}
		_ = os.UpdateSandboxState(context.WithoutCancel(ctx), sbx.ID, core.SandboxStopped, "", safeErr, m.now())
		if sendErr != nil {
			return nil, &UnavailableError{Message: "worker node could not start sandbox: " + safeErr, Err: sendErr}
		}
		return nil, &UnavailableError{Message: safeErr}
	}

	containerID := res.GetStartSandbox().GetContainerId()
	startedAt := m.now()
	idleSec := sbx.IdleTimeoutSeconds
	if idleSec <= 0 {
		idleSec = core.DefaultSandboxIdleTimeoutSeconds
	}
	idleDur := time.Duration(idleSec) * time.Second
	if sbx.LifecycleMode != core.SandboxLifecyclePersistent {
		hardExp = startedAt.Add(core.MaxSandboxHardLifetime)
	}
	expiresAt := clampExpiry(startedAt.Add(idleDur), hardExp)
	commitCtx, commitCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer commitCancel()
	if !hardExp.IsZero() {
		if err := os.SetSandboxHardExpiresAt(commitCtx, sbx.ID, hardExp); err != nil {
			m.bestEffortStop(sbx.NodeID, orgID, sbx.ID, true)
			_ = os.UpdateSandboxState(commitCtx, sbx.ID, core.SandboxStopped, "", "update sandbox hard expiry failed", m.now())
			return nil, err
		}
	}
	if err := os.UpdateSandboxRunning(commitCtx, sbx.ID, sbx.NodeID, containerID, expiresAt); err != nil {
		m.bestEffortStop(sbx.NodeID, orgID, sbx.ID, true)
		_ = os.UpdateSandboxState(commitCtx, sbx.ID, core.SandboxStopped, "", "mark sandbox running failed", m.now())
		return nil, err
	}
	m.initNetBaselineZero(sbx.ID, containerID)
	_ = os.UpdateSandboxMeteredAt(commitCtx, sbx.ID, startedAt)
	m.recordAudit(commitCtx, orgID, actorUserID, "sandbox.start", audit.Target("sandbox", sbx.ID), map[string]any{
		"node_id": sbx.NodeID,
	})
	return m.Get(commitCtx, orgID, sbx.ID)
}

// Pause takes a gVisor memory-level checkpoint of a running sandbox, freeing active CPU/RAM.
// When the node does not support memory checkpointing and in.Fallback == "stop" (with volume
// storage), Pause transparently degrades to Stop.
func (m *Manager) Pause(ctx context.Context, orgID, actorUserID, sandboxID string, in PauseInput) (*core.Sandbox, error) {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()
	return m.pauseLocked(ctx, orgID, actorUserID, sandboxID, in)
}

func (m *Manager) pauseLocked(ctx context.Context, orgID, actorUserID, sandboxID string, in PauseInput) (*core.Sandbox, error) {
	fb := strings.ToLower(strings.TrimSpace(in.Fallback))
	if fb != "" && fb != "stop" {
		return nil, invalid("fallback", "fallback must be empty or stop")
	}

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.Status == core.SandboxPaused {
		return m.sanitizeSandbox(sbx), nil
	}
	if sbx.Status != core.SandboxRunning {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s, not running", sbx.Status)}
	}
	if m.agents == nil || sbx.NodeID == "" {
		return nil, &UnavailableError{Message: "sandbox worker node is unavailable"}
	}
	if !m.nodeSupportsCheckpoint(sbx.NodeID) {
		if fb == "stop" && sbx.StorageMode == core.SandboxStorageVolume {
			return m.stopLocked(ctx, orgID, actorUserID, sandboxID, "paused fallback to stop (checkpoint unsupported)")
		}
		return nil, &UnavailableError{Message: "worker node does not support gVisor memory checkpointing; pass fallback=stop with storage_mode=volume"}
	}
	// Memory-checkpointed allowlist sandboxes hold ephemeral host proxy credentials and ports in
	// container memory that are torn down on pause; degrade to stop or refuse cleanly (B9).
	if sbx.NetworkMode == core.SandboxNetworkAllowlist {
		if fb == "stop" && sbx.StorageMode == core.SandboxStorageVolume {
			return m.stopLocked(ctx, orgID, actorUserID, sandboxID, "paused fallback to stop (allowlist proxy)")
		}
		return nil, &StateError{Message: "memory pause is not supported for network_mode=allowlist sandboxes; use stop or pass fallback=stop with storage_mode=volume"}
	}

	m.settleBeforeTransition(ctx, sbx)

	unmark := m.markCreating(sbx.ID)
	defer unmark()

	ckptID := ids.New(ids.SandboxCheckpoint)
	prevCkptState := sbx.CheckpointState
	prevCkptID := sbx.CheckpointID
	prevArchiveKey := sbx.CheckpointKey
	prevCkptSize := sbx.CheckpointSizeBytes
	prevCkptSig := sbx.CheckpointCPUSig
	reservedBytes := int64(sbx.MemoryMB) << 20

	unlockQuota := quota.Lock(orgID)
	if m.quota != nil {
		if sq, ok := m.quota.(StorageQuotaChecker); ok {
			if err := sq.CheckSandboxPause(ctx, os, int64(sbx.MemoryMB)); err != nil {
				unlockQuota()
				return nil, err
			}
		}
	}
	if err := os.UpdateSandboxState(ctx, sbx.ID, core.SandboxPausing, sbx.ContainerID, "", time.Time{}); err != nil {
		unlockQuota()
		return nil, err
	}
	// Reserve checkpoint bytes and persist the pending checkpoint ID BEFORE releasing quota.Lock
	// so concurrent Pause calls in the same org see the in-flight reservation and a panel restart
	// mid-pause can recover the completed checkpoint on reconnect.
	if err := os.UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointLocal, ckptID, "", reservedBytes, ""); err != nil {
		_ = os.UpdateSandboxState(context.WithoutCancel(ctx), sbx.ID, core.SandboxRunning, sbx.ContainerID, "", time.Time{})
		unlockQuota()
		return nil, err
	}
	unlockQuota()

	rollbackPauseMeta := func() {
		rctx := context.WithoutCancel(ctx)
		_ = os.UpdateSandboxCheckpoint(rctx, sbx.ID, prevCkptState, prevCkptID, prevArchiveKey, prevCkptSize, prevCkptSig)
		_ = os.UpdateSandboxState(rctx, sbx.ID, core.SandboxRunning, sbx.ContainerID, "", time.Time{})
	}

	req := &agentpb.PauseSandbox{
		SandboxId:       sbx.ID,
		OrgId:           orgID,
		CheckpointId:    ckptID,
		MaxArchiveBytes: core.MaxSandboxCheckpointBytes,
	}
	var archiveKey string
	var s3Secrets []string
	if in.ArchiveToS3 {
		if m.snapshots == nil {
			rollbackPauseMeta()
			return nil, &UnavailableError{Message: "S3 archival requires an organization backup target"}
		}
		s3t, err := m.snapshots.ResolveSnapshotS3(ctx, orgID, ckptID)
		if err != nil {
			rollbackPauseMeta()
			return nil, err
		}
		defer clearSnapshotS3(s3t)
		s3Secrets = collectS3Secrets(s3t)
		archiveKey = path.Join(strings.Trim(s3t.KeyPrefix, "/"), "sandbox-checkpoints", orgID, sbx.ID, ckptID+".tar.gz.enc")
		req.ArchiveS3 = s3t.Target
		req.ArchiveKey = archiveKey
		req.ArchiveEncryption = s3t.Encryption
	}

	reqID := agentsrv.NewRequestID()
	callCtx, cancel := context.WithTimeout(ctx, defaultSnapshotTimeout)
	res, sendErr := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		RequestId: reqID,
		Cmd:       &agentpb.PanelMessage_PauseSandbox{PauseSandbox: req},
	})
	cancel()

	if sendErr != nil {
		safeErr := scrubSecrets(sendErr.Error(), s3Secrets...)
		if isSandboxCmdNotDispatched(sendErr) {
			rollbackPauseMeta()
			if fb == "stop" && sbx.StorageMode == core.SandboxStorageVolume {
				return m.stopLocked(ctx, orgID, actorUserID, sandboxID, "paused fallback to stop")
			}
			return nil, &UnavailableError{Message: "pause sandbox failed: " + safeErr, Err: sendErr}
		}
		// Transport, timeout, or cancellation errors after possible dispatch leave the worker's
		// PauseSandbox outcome unknown: the worker may still finish checkpointing and stop the
		// container. Preserve status=pausing + pending CheckpointID and schedule online recovery
		// using the exact same idempotent RequestId; archival credentials are re-resolved only
		// during replay so no S3 secrets are retained in memory.
		m.trackPendingTransition(&pendingTransition{
			sandboxID:      sbx.ID,
			orgID:          orgID,
			nodeID:         sbx.NodeID,
			reqID:          reqID,
			kind:           "pause",
			expectedStatus: core.SandboxPausing,
			actorUserID:    actorUserID,
			ckptID:         ckptID,
			archiveToS3:    in.ArchiveToS3,
			archiveKey:     archiveKey,
			prevCkptState:  prevCkptState,
			prevCkptID:     prevCkptID,
			prevArchiveKey: prevArchiveKey,
			prevCkptSize:   prevCkptSize,
			prevCkptSig:    prevCkptSig,
		})
		return nil, &UnavailableError{Message: "pause sandbox outcome unknown: " + safeErr, Err: sendErr}
	}
	if !res.GetOk() {
		safeErr := scrubSecrets(res.GetError(), s3Secrets...)
		rollbackPauseMeta()
		if fb == "stop" && sbx.StorageMode == core.SandboxStorageVolume {
			return m.stopLocked(ctx, orgID, actorUserID, sandboxID, "paused fallback to stop")
		}
		return nil, &UnavailableError{Message: safeErr}
	}

	commitCtx, commitCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer commitCancel()
	if err := m.commitPauseResult(commitCtx, os, sbx, actorUserID, ckptID, archiveKey, prevArchiveKey, res.GetPauseSandbox()); err != nil {
		return nil, err
	}
	return m.Get(commitCtx, orgID, sbx.ID)
}

// Resume restores a paused sandbox from its memory checkpoint (or cold-starts on fallback).
func (m *Manager) Resume(ctx context.Context, orgID, actorUserID, sandboxID string, in ResumeInput) (*ResumeResult, error) {
	fb := strings.ToLower(strings.TrimSpace(in.Fallback))
	if fb != "" && fb != "cold_start" {
		return nil, invalid("fallback", "fallback must be empty or cold_start")
	}

	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.Status != core.SandboxPaused {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s, not paused", sbx.Status)}
	}
	if sbx.NetworkMode == core.SandboxNetworkAllowlist && fb != "cold_start" {
		return nil, &StateError{Message: "memory resume is not supported for network_mode=allowlist sandboxes; pass fallback=cold_start"}
	}
	if sbx.NodeID == "" || m.agents == nil {
		return nil, &UnavailableError{Message: "sandbox worker node is unavailable"}
	}

	m.settleBeforeTransition(ctx, sbx)

	spec, secretsList, err := m.buildStoredCreateSpec(ctx, orgID, sbx)
	if err != nil {
		return nil, err
	}
	now := m.now()
	if sbx.LifecycleMode != core.SandboxLifecyclePersistent {
		spec.HardDeadlineUnix = now.Add(core.MaxSandboxHardLifetime).Unix()
	}

	req := &agentpb.ResumeSandbox{
		SandboxId:         sbx.ID,
		OrgId:             orgID,
		CheckpointId:      sbx.CheckpointID,
		FallbackSpec:      spec,
		AllowColdFallback: fb == "cold_start",
	}
	if sbx.CheckpointKey != "" && m.snapshots != nil {
		if s3t, err := m.snapshots.ResolveSnapshotS3(ctx, orgID, sbx.CheckpointID); err == nil {
			defer clearSnapshotS3(s3t)
			secretsList = append(secretsList, collectS3Secrets(s3t)...)
			req.ArchiveS3 = s3t.Target
			req.ArchiveKey = sbx.CheckpointKey
			req.ArchiveEncryption = s3t.Encryption
			req.ArchiveDecryptionKeys = s3t.DecryptionKeys
		}
	}

	unmark := m.markCreating(sbx.ID)
	defer unmark()

	unlockQuota := quota.Lock(orgID)
	if m.quota != nil {
		if err := m.quota.CheckSandbox(ctx, os, sbx.CPUMilli, sbx.MemoryMB); err != nil {
			unlockQuota()
			return nil, err
		}
	}
	if err := os.UpdateSandboxState(ctx, sbx.ID, core.SandboxResuming, sbx.ContainerID, "", time.Time{}); err != nil {
		unlockQuota()
		return nil, err
	}
	unlockQuota()

	reqID := agentsrv.NewRequestID()
	callCtx, cancel := context.WithTimeout(ctx, defaultSnapshotTimeout)
	res, sendErr := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		RequestId: reqID,
		Cmd:       &agentpb.PanelMessage_ResumeSandbox{ResumeSandbox: req},
	})
	cancel()
	if sendErr != nil {
		safeErr := scrubSecrets(sendErr.Error(), secretsList...)
		if isSandboxCmdNotDispatched(sendErr) {
			_ = os.UpdateSandboxState(context.WithoutCancel(ctx), sbx.ID, core.SandboxPaused, sbx.ContainerID, safeErr, m.now())
			return nil, &UnavailableError{Message: "resume sandbox failed: " + safeErr, Err: sendErr}
		}
		// Transport, timeout, or cancellation errors after possible dispatch leave ResumeSandbox
		// outcome unknown. Keep status=resuming and schedule online recovery using the exact same
		// idempotent RequestId; network policy and credentials are reconstructed on replay from
		// the persisted sandbox so no secrets are retained in memory.
		m.trackPendingTransition(&pendingTransition{
			sandboxID:         sbx.ID,
			orgID:             orgID,
			nodeID:            sbx.NodeID,
			reqID:             reqID,
			kind:              "resume",
			expectedStatus:    core.SandboxResuming,
			actorUserID:       actorUserID,
			allowColdFallback: fb == "cold_start",
		})
		return nil, &UnavailableError{Message: "resume sandbox outcome unknown: " + safeErr, Err: sendErr}
	}
	if !res.GetOk() {
		safeErr := scrubSecrets(res.GetError(), secretsList...)
		_ = os.UpdateSandboxState(context.WithoutCancel(ctx), sbx.ID, core.SandboxPaused, sbx.ContainerID, safeErr, m.now())
		return nil, &UnavailableError{Message: safeErr}
	}

	commitCtx, commitCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer commitCancel()
	mode, err := m.commitResumeResult(commitCtx, os, sbx, actorUserID, res.GetResumeSandbox())
	if err != nil {
		return nil, err
	}
	updated, err := m.Get(commitCtx, orgID, sbx.ID)
	if err != nil {
		return nil, err
	}
	return &ResumeResult{Sandbox: updated, RestoredMode: mode}, nil
}

const defaultPendingProbeTimeout = 10 * time.Second

type pendingTransition struct {
	sandboxID         string
	orgID             string
	nodeID            string
	reqID             string
	kind              string // "pause" | "resume"
	expectedStatus    core.SandboxStatus
	actorUserID       string
	ckptID            string
	archiveToS3       bool
	archiveKey        string
	allowColdFallback bool
	prevCkptState     core.SandboxCheckpointState
	prevCkptID        string
	prevArchiveKey    string
	prevCkptSize      int64
	prevCkptSig       string
}

func (m *Manager) trackPendingTransition(pt *pendingTransition) {
	if pt == nil || pt.sandboxID == "" {
		return
	}
	m.pendingMu.Lock()
	if m.pending == nil {
		m.pending = map[string]*pendingTransition{}
	}
	m.pending[pt.sandboxID] = pt
	m.pendingMu.Unlock()
	m.wakePendingTransitions()
}

func (m *Manager) hasPendingTransition(sandboxID string) bool {
	if sandboxID == "" {
		return false
	}
	m.pendingMu.Lock()
	_, ok := m.pending[sandboxID]
	m.pendingMu.Unlock()
	return ok
}

func (m *Manager) wakePendingTransitions() {
	if m.pendingWake != nil {
		select {
		case m.pendingWake <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) clearPendingTransition(sandboxID, reqID string) {
	if sandboxID == "" {
		return
	}
	m.pendingMu.Lock()
	if cur, ok := m.pending[sandboxID]; ok && (reqID == "" || cur.reqID == reqID) {
		delete(m.pending, sandboxID)
	}
	m.pendingMu.Unlock()
}

func (m *Manager) reconcilePendingTransitions(ctx context.Context) {
	if m.agents == nil || m.store == nil {
		return
	}
	m.pendingMu.Lock()
	if len(m.pending) == 0 {
		m.pendingMu.Unlock()
		return
	}
	list := make([]*pendingTransition, 0, len(m.pending))
	for _, pt := range m.pending {
		list = append(list, pt)
	}
	m.pendingMu.Unlock()

	for _, pt := range list {
		if ctx.Err() != nil {
			return
		}
		m.reconcileOnePendingTransition(ctx, pt)
	}
}

func (m *Manager) reconcileOnePendingTransition(ctx context.Context, pt *pendingTransition) {
	if m.isCreating(pt.sandboxID) {
		return
	}
	os := m.store.Org(pt.orgID)
	sbx, err := os.Sandbox(ctx, pt.sandboxID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			m.clearPendingTransition(pt.sandboxID, pt.reqID)
		}
		return
	}
	if sbx.Status != pt.expectedStatus {
		m.clearPendingTransition(pt.sandboxID, pt.reqID)
		return
	}

	var msg *agentpb.PanelMessage
	var scrubList []string
	switch pt.kind {
	case "pause":
		preq := &agentpb.PauseSandbox{
			SandboxId:       sbx.ID,
			OrgId:           pt.orgID,
			CheckpointId:    pt.ckptID,
			MaxArchiveBytes: core.MaxSandboxCheckpointBytes,
			ArchiveKey:      pt.archiveKey,
		}
		if pt.archiveToS3 {
			if m.snapshots == nil {
				return
			}
			s3t, serr := m.snapshots.ResolveSnapshotS3(ctx, pt.orgID, pt.ckptID)
			if serr != nil {
				// Transient archival resolution error: keep pending so the next tick retries with
				// archival credentials instead of silently degrading an archived pause to local-only.
				return
			}
			defer clearSnapshotS3(s3t)
			scrubList = append(scrubList, collectS3Secrets(s3t)...)
			preq.ArchiveS3 = s3t.Target
			preq.ArchiveEncryption = s3t.Encryption
		}
		msg = &agentpb.PanelMessage{
			RequestId: pt.reqID,
			Cmd:       &agentpb.PanelMessage_PauseSandbox{PauseSandbox: preq},
		}
	case "resume":
		spec, specSecrets, serr := m.buildStoredCreateSpec(ctx, pt.orgID, sbx)
		if serr != nil {
			// Cannot reconstruct persisted network/env policy yet; keep pending for retry or Hello.
			return
		}
		scrubList = append(scrubList, specSecrets...)
		if sbx.LifecycleMode != core.SandboxLifecyclePersistent {
			spec.HardDeadlineUnix = m.now().Add(core.MaxSandboxHardLifetime).Unix()
		}
		rreq := &agentpb.ResumeSandbox{
			SandboxId:         sbx.ID,
			OrgId:             pt.orgID,
			CheckpointId:      sbx.CheckpointID,
			FallbackSpec:      spec,
			AllowColdFallback: pt.allowColdFallback,
		}
		if sbx.CheckpointKey != "" {
			if m.snapshots == nil {
				return
			}
			s3t, serr := m.snapshots.ResolveSnapshotS3(ctx, pt.orgID, sbx.CheckpointID)
			if serr != nil {
				// Transient S3 resolution error: keep pending for retry instead of replaying an
				// archived resume without download credentials.
				return
			}
			defer clearSnapshotS3(s3t)
			scrubList = append(scrubList, collectS3Secrets(s3t)...)
			rreq.ArchiveS3 = s3t.Target
			rreq.ArchiveKey = sbx.CheckpointKey
			rreq.ArchiveEncryption = s3t.Encryption
			rreq.ArchiveDecryptionKeys = s3t.DecryptionKeys
		}
		msg = &agentpb.PanelMessage{
			RequestId: pt.reqID,
			Cmd:       &agentpb.PanelMessage_ResumeSandbox{ResumeSandbox: rreq},
		}
	default:
		m.clearPendingTransition(pt.sandboxID, pt.reqID)
		return
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultPendingProbeTimeout)
	res, sendErr := m.agents.Send(probeCtx, pt.nodeID, msg)
	cancel()
	if sendErr != nil {
		// Still unreachable or timed out: keep pending for next reaper tick or ReconcileHello.
		return
	}

	unlock := m.lockSandbox(pt.sandboxID)
	defer unlock()

	sbx, err = os.Sandbox(ctx, pt.sandboxID)
	if err != nil || sbx.Status != pt.expectedStatus {
		m.clearPendingTransition(pt.sandboxID, pt.reqID)
		return
	}

	commitCtx, commitCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer commitCancel()

	switch pt.kind {
	case "pause":
		if !res.GetOk() {
			_ = os.UpdateSandboxCheckpoint(commitCtx, sbx.ID, pt.prevCkptState, pt.prevCkptID, pt.prevArchiveKey, pt.prevCkptSize, pt.prevCkptSig)
			_ = os.UpdateSandboxState(commitCtx, sbx.ID, core.SandboxRunning, sbx.ContainerID, "", time.Time{})
			m.clearPendingTransition(pt.sandboxID, pt.reqID)
			return
		}
		if err := m.commitPauseResult(commitCtx, os, sbx, pt.actorUserID, pt.ckptID, pt.archiveKey, pt.prevArchiveKey, res.GetPauseSandbox()); err == nil {
			m.clearPendingTransition(pt.sandboxID, pt.reqID)
		}
	case "resume":
		if !res.GetOk() {
			safeErr := scrubSecrets(res.GetError(), scrubList...)
			_ = os.UpdateSandboxState(commitCtx, sbx.ID, core.SandboxPaused, sbx.ContainerID, safeErr, m.now())
			m.clearPendingTransition(pt.sandboxID, pt.reqID)
			return
		}
		if _, err := m.commitResumeResult(commitCtx, os, sbx, pt.actorUserID, res.GetResumeSandbox()); err == nil {
			m.clearPendingTransition(pt.sandboxID, pt.reqID)
		}
	}
}

func (m *Manager) commitPauseResult(ctx context.Context, os store.OrgStore, sbx *core.Sandbox, actorUserID, ckptID, archiveKey, prevArchiveKey string, pr *agentpb.PauseSandboxResult) error {
	ckptState := core.SandboxCheckpointLocal
	savedArchiveKey := ""
	if pr.GetArchived() {
		ckptState = core.SandboxCheckpointArchived
		savedArchiveKey = archiveKey
	}
	now := m.now()
	if err := os.UpdateSandboxCheckpoint(ctx, sbx.ID, ckptState, ckptID, savedArchiveKey, pr.GetSizeBytes(), pr.GetCpuSignature()); err != nil {
		return err
	}
	if prevArchiveKey != "" && prevArchiveKey != savedArchiveKey {
		m.deleteCheckpointArchiveBestEffort(ctx, sbx.OrgID, prevArchiveKey)
	}
	if err := os.UpdateSandboxState(ctx, sbx.ID, core.SandboxPaused, sbx.ContainerID, "", now); err != nil {
		return err
	}
	if len(sbx.PreviewPorts) > 0 {
		_ = os.UpdateSandboxPreviewPorts(ctx, sbx.ID, nil)
		m.bestEffortRefreshRoutes(ctx)
	}
	m.recordAudit(ctx, sbx.OrgID, actorUserID, "sandbox.pause", audit.Target("sandbox", sbx.ID), map[string]any{
		"checkpoint_id": ckptID,
		"size_bytes":    pr.GetSizeBytes(),
		"archived":      pr.GetArchived(),
	})
	return nil
}

func (m *Manager) commitResumeResult(ctx context.Context, os store.OrgStore, sbx *core.Sandbox, actorUserID string, rr *agentpb.ResumeSandboxResult) (string, error) {
	resumedAt := m.now()
	idleSec := sbx.IdleTimeoutSeconds
	if idleSec <= 0 {
		idleSec = core.DefaultSandboxIdleTimeoutSeconds
	}
	idleDur := time.Duration(idleSec) * time.Second
	var hardExp time.Time
	if sbx.LifecycleMode != core.SandboxLifecyclePersistent {
		hardExp = resumedAt.Add(core.MaxSandboxHardLifetime)
	}
	expiresAt := clampExpiry(resumedAt.Add(idleDur), hardExp)
	if !hardExp.IsZero() {
		if err := os.SetSandboxHardExpiresAt(ctx, sbx.ID, hardExp); err != nil {
			_ = os.UpdateSandboxState(ctx, sbx.ID, core.SandboxPaused, sbx.ContainerID, "update sandbox hard expiry failed", m.now())
			return "", err
		}
	}
	containerID := rr.GetContainerId()
	if containerID == "" {
		containerID = sbx.ContainerID
	}
	if err := os.UpdateSandboxRunning(ctx, sbx.ID, sbx.NodeID, containerID, expiresAt); err != nil {
		_ = os.UpdateSandboxState(ctx, sbx.ID, core.SandboxPaused, sbx.ContainerID, "mark sandbox running failed", m.now())
		return "", err
	}
	if sbx.CheckpointState == core.SandboxCheckpointLocal || sbx.CheckpointState == core.SandboxCheckpointArchived {
		// Reclaim consumed checkpoint metadata (and any archived S3 object) once restore succeeds
		// so RetainedSandboxUsage releases its quota bytes and no untracked S3 objects accumulate.
		_ = os.UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointNone, "", "", 0, "")
		if sbx.CheckpointKey != "" {
			m.deleteCheckpointArchiveBestEffort(ctx, sbx.OrgID, sbx.CheckpointKey)
		}
	}
	_ = os.UpdateSandboxMeteredAt(ctx, sbx.ID, resumedAt)
	mode := rr.GetRestoredMode()
	if mode == "" {
		mode = "memory"
	}
	m.recordAudit(ctx, sbx.OrgID, actorUserID, "sandbox.resume", audit.Target("sandbox", sbx.ID), map[string]any{
		"restored_mode": mode,
		"checkpoint_id": sbx.CheckpointID,
	})
	return mode, nil
}

// isSandboxCmdNotDispatched reports errors returned by Registry.Send before any command is
// written onto the agent stream, where the worker is guaranteed not to have acted on it.
func isSandboxCmdNotDispatched(err error) bool {
	return errors.Is(err, agentsrv.ErrNodeOffline) ||
		errors.Is(err, agentsrv.ErrSandboxesUnsupported) ||
		errors.Is(err, agentsrv.ErrSandboxEgressUnsupported) ||
		errors.Is(err, agentsrv.ErrSandboxStartupUnsupported)
}

func (m *Manager) deleteCheckpointArchiveBestEffort(ctx context.Context, orgID, archiveKey string) {
	if archiveKey == "" || m.snapshots == nil {
		return
	}
	del, ok := m.snapshots.(SnapshotS3Deleter)
	if !ok {
		return
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := del.DeleteSnapshotObject(dctx, orgID, archiveKey); err != nil && m.log != nil {
		m.log.Warn("delete superseded sandbox checkpoint archive failed", "org", orgID, "key", archiveKey, "err", err)
	}
}

// Revert clears /home/user in a running sandbox and restores an org-scoped snapshot in place.
func (m *Manager) Revert(ctx context.Context, orgID, actorUserID, sandboxID, snapshotID string) (*core.Sandbox, error) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return nil, invalid("snapshot_id", "snapshot_id is required")
	}
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.Status != core.SandboxRunning {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s, not running", sbx.Status)}
	}
	if sbx.WorkspaceMode == core.SandboxWorkspaceReadOnly {
		return nil, &StateError{Message: "cannot revert a sandbox whose workspace is read-only"}
	}
	snap, err := os.SandboxSnapshot(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	if scopedProj, scoped := projectScopeFromContext(ctx); scoped {
		if snap.ProjectID == "" || snap.ProjectID != scopedProj {
			return nil, fmt.Errorf("sandbox snapshot: %w", core.ErrNotFound)
		}
	}
	if m.snapshots == nil || m.agents == nil {
		return nil, &UnavailableError{Message: "sandbox snapshot revert requires object storage"}
	}
	s3t, err := m.snapshots.ResolveSnapshotS3(ctx, orgID, snap.ID)
	if err != nil {
		return nil, err
	}
	defer clearSnapshotS3(s3t)
	s3Secrets := collectS3Secrets(s3t)

	callCtx, cancel := context.WithTimeout(ctx, defaultSnapshotTimeout)
	res, sendErr := m.agents.Send(callCtx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_RevertSandbox{
			RevertSandbox: &agentpb.RevertSandbox{
				SandboxId:              sbx.ID,
				OrgId:                  orgID,
				DiskMb:                 int32(sbx.DiskMB),
				SnapshotS3:             s3t.Target,
				SnapshotKey:            snap.StorageKey,
				SnapshotEncryption:     s3t.Encryption,
				SnapshotDecryptionKeys: s3t.DecryptionKeys,
			},
		},
	})
	cancel()
	if sendErr != nil || !res.GetOk() {
		rawErr := ""
		if sendErr != nil {
			rawErr = sendErr.Error()
		} else {
			rawErr = res.GetError()
		}
		safeErr := scrubSecrets(rawErr, s3Secrets...)
		if sendErr != nil {
			return nil, &UnavailableError{Message: "revert sandbox failed: " + safeErr, Err: sendErr}
		}
		return nil, &UnavailableError{Message: safeErr}
	}
	_ = m.touchActivity(ctx, orgID, sbx)
	m.recordAudit(ctx, orgID, actorUserID, "sandbox.revert", audit.Target("sandbox", sbx.ID), map[string]any{
		"snapshot_id": snap.ID,
	})
	return m.Get(ctx, orgID, sbx.ID)
}

// Fork clones a running sandbox's /home/user workspace directly into a new sandbox on the same
// worker node without an S3 round-trip.
func (m *Manager) Fork(ctx context.Context, orgID, actorUserID, sourceSandboxID string, in ForkInput) (*core.Sandbox, error) {
	os := m.store.Org(orgID)
	src, err := os.Sandbox(ctx, sourceSandboxID)
	if err != nil {
		return nil, err
	}
	if src.Status != core.SandboxRunning {
		return nil, &StateError{Message: fmt.Sprintf("source sandbox is %s, not running", src.Status)}
	}
	if src.NodeID == "" || m.agents == nil {
		return nil, &UnavailableError{Message: "source sandbox node is unavailable"}
	}

	name := strings.TrimSpace(in.Name)
	if name == "" && src.Name != "" {
		name = truncateUTF8(src.Name+"-fork", maxSandboxNameLen)
	}
	if !validSandboxName(name) {
		return nil, invalid("name", fmt.Sprintf("name must be at most %d characters with no control characters", maxSandboxNameLen))
	}
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		projectID = src.ProjectID
	}
	if projectID != "" {
		p, err := os.Project(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if p.Deleting {
			return nil, &StateError{Message: "project is being deleted"}
		}
	}

	cpuMilli := in.CPUMilli
	if cpuMilli == 0 {
		cpuMilli = src.CPUMilli
	}
	if cpuMilli < core.MinSandboxCPUMilli || cpuMilli > core.MaxSandboxCPUMilliLimit {
		return nil, invalid("cpu_milli", fmt.Sprintf("cpu_milli must be between %d and %d", core.MinSandboxCPUMilli, core.MaxSandboxCPUMilliLimit))
	}
	memMB := in.MemoryMB
	if memMB == 0 {
		memMB = src.MemoryMB
	}
	if memMB < core.MinSandboxMemoryMB || memMB > core.MaxSandboxMemoryMBLimit {
		return nil, invalid("memory_mb", fmt.Sprintf("memory_mb must be between %d and %d", core.MinSandboxMemoryMB, core.MaxSandboxMemoryMBLimit))
	}
	storageMode := in.StorageMode
	if storageMode == "" {
		storageMode = src.StorageMode
	}
	if storageMode == "" {
		storageMode = core.SandboxStorageTmpfs
	}
	if !core.ValidSandboxStorageMode(storageMode) {
		return nil, invalid("storage_mode", "storage_mode must be tmpfs or volume")
	}
	wsMode := in.WorkspaceMode
	if wsMode == "" {
		wsMode = src.WorkspaceMode
	}
	if wsMode == "" {
		wsMode = core.SandboxWorkspaceWrite
	}
	if !core.ValidSandboxWorkspaceMode(wsMode) {
		return nil, invalid("workspace_mode", "workspace_mode must be workspace-write or read-only")
	}
	if wsMode == core.SandboxWorkspaceReadOnly && storageMode != core.SandboxStorageVolume {
		return nil, invalid("workspace_mode", "fork with workspace_mode=read-only requires storage_mode=volume")
	}
	lifecycleMode := in.LifecycleMode
	if lifecycleMode == "" {
		lifecycleMode = src.LifecycleMode
	}
	if lifecycleMode == "" {
		lifecycleMode = core.SandboxLifecycleEphemeral
	}
	if !core.ValidSandboxLifecycleMode(lifecycleMode) {
		return nil, invalid("lifecycle_mode", "lifecycle_mode must be ephemeral or persistent")
	}
	if lifecycleMode == core.SandboxLifecyclePersistent || storageMode == core.SandboxStorageVolume {
		node, err := m.store.System().Node(ctx, src.NodeID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return nil, &UnavailableError{Message: "source sandbox node is unavailable", Err: err}
			}
			return nil, fmt.Errorf("load source sandbox node: %w", err)
		}
		if node.Ephemeral {
			return nil, &UnavailableError{Message: "cannot fork a persistent or volume-backed sandbox onto an ephemeral cloud node"}
		}
	}
	idleAction := in.IdleAction
	if idleAction == "" {
		idleAction = src.IdleAction
		if idleAction == core.SandboxIdleStop && storageMode != core.SandboxStorageVolume {
			idleAction = core.SandboxIdleKill
		}
	}
	if idleAction == "" {
		idleAction = core.SandboxIdleKill
	}
	if !core.ValidSandboxIdleAction(idleAction) {
		return nil, invalid("idle_action", "idle_action must be kill, stop, or pause")
	}
	if idleAction == core.SandboxIdleStop && storageMode != core.SandboxStorageVolume {
		return nil, invalid("idle_action", "idle_action=stop requires storage_mode=volume")
	}
	diskMB := in.DiskMB
	explicitDisk := in.DiskMB != 0
	if diskMB == 0 {
		diskMB = src.DiskMB
	}
	if storageMode == core.SandboxStorageVolume {
		if !explicitDisk && diskMB < core.MinSandboxVolumeDiskMB {
			diskMB = core.MinSandboxVolumeDiskMB
		}
		if diskMB < core.MinSandboxVolumeDiskMB || diskMB > core.MaxSandboxVolumeDiskMBLimit {
			return nil, invalid("disk_mb", fmt.Sprintf("disk_mb for volume storage must be between %d and %d", core.MinSandboxVolumeDiskMB, core.MaxSandboxVolumeDiskMBLimit))
		}
	} else {
		if diskMB < core.MinSandboxDiskMB || diskMB > core.MaxSandboxDiskMBLimit {
			return nil, invalid("disk_mb", fmt.Sprintf("disk_mb must be between %d and %d", core.MinSandboxDiskMB, core.MaxSandboxDiskMBLimit))
		}
		if maxTmpfs := core.MaxSandboxTmpfsDiskMB(memMB); diskMB > maxTmpfs {
			if !explicitDisk {
				diskMB = maxTmpfs
			} else {
				return nil, invalid("disk_mb", fmt.Sprintf("disk_mb (%d MB) exceeds the tmpfs limit (%d MB, 75%% of %d MB memory_mb); increase memory_mb or use storage_mode=volume", diskMB, maxTmpfs, memMB))
			}
		}
	}
	netMode := in.NetworkMode
	if netMode == "" {
		netMode = src.NetworkMode
	}
	if !core.ValidSandboxNetworkMode(netMode) {
		return nil, invalid("network_mode", "network_mode must be isolated, internet, or allowlist")
	}
	rawAllowlist := in.EgressAllowlist
	if len(rawAllowlist) == 0 && netMode == core.SandboxNetworkAllowlist {
		rawAllowlist = src.EgressAllowlist
	}
	allowlist := core.NormalizeEgressAllowlist(rawAllowlist)
	if netMode == core.SandboxNetworkAllowlist {
		if len(allowlist) == 0 {
			return nil, invalid("egress_allowlist", "egress_allowlist requires at least one domain when network_mode is allowlist")
		}
		if len(allowlist) > core.MaxSandboxEgressDomains {
			return nil, invalid("egress_allowlist", fmt.Sprintf("at most %d egress domains are allowed", core.MaxSandboxEgressDomains))
		}
		for _, dom := range allowlist {
			if !validEgressPattern(dom) {
				return nil, invalid("egress_allowlist", fmt.Sprintf("invalid egress domain pattern %q", dom))
			}
		}
	} else if len(in.EgressAllowlist) > 0 {
		return nil, invalid("egress_allowlist", "egress_allowlist is only allowed when network_mode is allowlist")
	} else {
		allowlist = nil
	}
	if netMode != core.SandboxNetworkIsolated {
		if ec, ok := m.agents.(sandboxEgressCaps); ok && !ec.SandboxEgressIsolation(src.NodeID) {
			return nil, &UnavailableError{Message: agentsrv.ErrSandboxEgressUnsupported.Error(), Err: agentsrv.ErrSandboxEgressUnsupported}
		}
	}
	idleSec := in.IdleTimeoutSeconds
	if idleSec == 0 {
		idleSec = src.IdleTimeoutSeconds
		if idleSec == 0 {
			idleSec = core.DefaultSandboxIdleTimeoutSeconds
		}
	}
	if idleSec < core.MinSandboxIdleTimeoutSeconds || idleSec > core.MaxSandboxIdleTimeoutSeconds {
		return nil, invalid("idle_timeout_seconds", fmt.Sprintf("idle_timeout_seconds must be between %d and %d", core.MinSandboxIdleTimeoutSeconds, core.MaxSandboxIdleTimeoutSeconds))
	}
	extUser := strings.TrimSpace(in.ExternalUserID)
	if extUser == "" {
		extUser = src.ExternalUserID
	}
	if !validExternalUserID(extUser) {
		return nil, invalid("external_user_id", "external_user_id must be at most 128 characters with no control characters")
	}

	targetID := ids.New(ids.Sandbox)
	volName := ""
	if storageMode == core.SandboxStorageVolume {
		volName = sandboxVolumeName(orgID, targetID)
	}
	now := m.now()
	idleDur := time.Duration(idleSec) * time.Second
	var hardExp time.Time
	if lifecycleMode != core.SandboxLifecyclePersistent {
		hardExp = now.Add(core.MaxSandboxHardLifetime)
	}
	target := &core.Sandbox{
		ID:                   targetID,
		OrgID:                orgID,
		ProjectID:            projectID,
		CreatedBy:            actorUserID,
		Name:                 name,
		Template:             src.Template,
		Image:                src.Image,
		RegistryCredentialID: src.RegistryCredentialID,
		NodeID:               src.NodeID,
		Status:               core.SandboxCreating,
		CPUMilli:             cpuMilli,
		MemoryMB:             memMB,
		DiskMB:               diskMB,
		PidsLimit:            src.PidsLimit,
		NetworkMode:          netMode,
		EgressAllowlist:      allowlist,
		RuntimeMode:          src.RuntimeMode,
		RootfsMode:           src.RootfsMode,
		StorageMode:          storageMode,
		WorkspaceMode:        wsMode,
		LifecycleMode:        lifecycleMode,
		IdleAction:           idleAction,
		VolumeName:           volName,
		ExternalUserID:       extUser,
		TokenEpoch:           1,
		CheckpointState:      core.SandboxCheckpointNone,
		EnvMeta:              []core.SandboxEnvMeta{},
		IdleTimeoutSeconds:   idleSec,
		LastActivityAt:       now,
		ExpiresAt:            clampExpiry(now.Add(max(idleDur, m.createTimeout+reconcileCreatingGrace)), hardExp),
		HardExpiresAt:        hardExp,
		CreatedAt:            now,
	}

	unmarkCreating := m.markCreating(target.ID)
	defer unmarkCreating()

	unlockQuota := quota.Lock(orgID)
	if m.quota != nil {
		if err := m.quota.CheckSandbox(ctx, os, cpuMilli, memMB); err != nil {
			unlockQuota()
			return nil, err
		}
		if storageMode == core.SandboxStorageVolume {
			if sq, ok := m.quota.(StorageQuotaChecker); ok {
				if err := sq.CheckSandboxStorage(ctx, os, int64(diskMB)); err != nil {
					unlockQuota()
					return nil, err
				}
			}
		}
	}
	if err := os.CreateSandbox(ctx, target); err != nil {
		unlockQuota()
		return nil, fmt.Errorf("create forked sandbox record: %w", err)
	}
	unlockQuota()

	targetSpec, secretsList, err := m.buildStoredCreateSpec(ctx, orgID, target)
	if err != nil {
		_ = os.UpdateSandboxState(context.WithoutCancel(ctx), target.ID, core.SandboxFailed, "", err.Error(), m.now())
		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultSnapshotTimeout)
	res, sendErr := m.agents.Send(callCtx, src.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_ForkSandbox{
			ForkSandbox: &agentpb.ForkSandbox{
				SourceSandboxId: src.ID,
				SourceOrgId:     orgID,
				Target:          targetSpec,
			},
		},
	})
	cancel()
	if sendErr != nil || !res.GetOk() {
		rawErr := ""
		if sendErr != nil {
			rawErr = sendErr.Error()
		} else {
			rawErr = res.GetError()
		}
		safeErr := scrubSecrets(rawErr, secretsList...)
		m.bestEffortDestroy(src.NodeID, orgID, target.ID)
		_ = os.UpdateSandboxState(context.WithoutCancel(ctx), target.ID, core.SandboxFailed, "", safeErr, m.now())
		if sendErr != nil {
			return nil, &UnavailableError{Message: "fork sandbox failed: " + safeErr, Err: sendErr}
		}
		return nil, &UnavailableError{Message: safeErr}
	}

	containerID := res.GetCreateSandbox().GetContainerId()
	startedAt := m.now()
	expiresAt := clampExpiry(startedAt.Add(idleDur), hardExp)
	commitCtx, commitCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer commitCancel()
	if err := os.UpdateSandboxRunning(commitCtx, target.ID, src.NodeID, containerID, expiresAt); err != nil {
		m.bestEffortDestroy(src.NodeID, orgID, target.ID)
		_ = os.UpdateSandboxState(commitCtx, target.ID, core.SandboxFailed, "", "mark forked sandbox running failed", m.now())
		_ = os.ClearSandboxSecrets(commitCtx, target.ID)
		return nil, err
	}
	m.recordAudit(commitCtx, orgID, actorUserID, "sandbox.fork", audit.Target("sandbox", target.ID), map[string]any{
		"source_sandbox_id": src.ID,
		"node_id":           src.NodeID,
	})
	return m.Get(commitCtx, orgID, target.ID)
}

func (m *Manager) sanitizeSandbox(sbx *core.Sandbox) *core.Sandbox {
	if sbx == nil {
		return nil
	}
	cp := *sbx
	cp.EnvCiphertext = nil
	cp.EnvNonce = nil
	cp.EgressSecretsCiphertext = nil
	cp.EgressSecretsNonce = nil
	cp.StartupEnvCiphertext = nil
	cp.StartupEnvNonce = nil
	cp.DataURL = m.sandboxDataURL(cp.NodeID, cp.ID)
	m.attachLiveUsage(&cp)
	return &cp
}

// settleBeforeTransition is a hook filled in by P2f metering (no-op when metering is disabled).
func (m *Manager) settleBeforeTransition(ctx context.Context, sbx *core.Sandbox) {
	if m == nil || sbx == nil || m.store == nil {
		return
	}
	m.settleSandboxNow(ctx, sbx, m.now())
}
