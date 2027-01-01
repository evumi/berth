package docker

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/klauspost/compress/gzip"
	"github.com/minio/minio-go/v7"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
)

const (
	defaultCheckpointBaseDir    = "/var/lib/berth-agent/sandbox-checkpoints"
	defaultVolumeBaseDir        = "/var/lib/berth-agent/sandbox-volumes"
	maxCheckpointArchiveName    = 128
	maxCheckpointArchiveEntries = 65536
	maxPersistedSandboxSecrets  = 512
	sandboxPausedMarkerFile     = ".paused"
	sandboxArchivedMarkerFile   = ".archived"
	sandboxDeadlineOverrideFile = ".deadline"
	sandboxRedactSecretsFile    = ".redact"
)

var sandboxVolumeNameRE = regexp.MustCompile(`^berth-sbx-[a-z0-9_.-]{1,118}$`)

// sandboxClearHomeScript is a fixed constant in-container script (zero user input) that empties
// /home/user before a snapshot revert while preserving /home/user itself.
const sandboxClearHomeScript = `set -e
find /home/user -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +`

// CPUSignature returns a normalized "<os>/<arch>:<sorted-isa-flags>" string used to gate
// cross-node memory checkpoint restores (same architecture and baseline ISA only).
func CPUSignature() string {
	base := runtime.GOOS + "/" + runtime.GOARCH
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return base
	}
	defer f.Close()
	keep := map[string]bool{
		"sse4_2": true, "avx": true, "avx2": true, "avx512f": true,
		"aes": true, "fma": true, "asimd": true, "sve": true,
	}
	found := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.ToLower(sc.Text())
		if !strings.HasPrefix(line, "flags") && !strings.HasPrefix(line, "features") {
			continue
		}
		_, rhs, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		for _, tok := range strings.Fields(rhs) {
			if keep[tok] {
				found[tok] = true
			}
		}
		break
	}
	if len(found) == 0 {
		return base
	}
	flags := make([]string, 0, len(found))
	for fl := range found {
		flags = append(flags, fl)
	}
	sort.Strings(flags)
	return base + ":" + strings.Join(flags, ",")
}

func (r *Runtime) checkpointBaseDir() string {
	if r.sbxCheckpointDir != "" {
		return r.sbxCheckpointDir
	}
	return defaultCheckpointBaseDir
}

// SetSandboxCheckpointDir overrides the host directory where sandbox checkpoints are saved.
func (r *Runtime) SetSandboxCheckpointDir(dir string) {
	r.sbxCheckpointDir = dir
}

func (r *Runtime) volumeBaseDir() string {
	if r.sbxVolumeDir != "" {
		return r.sbxVolumeDir
	}
	return defaultVolumeBaseDir
}

// SetSandboxVolumeDir overrides the host directory where sparse ext4 quota images for sandbox
// persistent volumes are stored.
func (r *Runtime) SetSandboxVolumeDir(dir string) {
	r.sbxVolumeDir = dir
}

// ProbeSandboxCheckpoint verifies whether this node can execute memory-level checkpoint/restore
// for gVisor (runsc) sandboxes. Fails closed on any missing prerequisite (experimental daemon,
// runsc unavailable, or missing checkpoint subcommand).
func (r *Runtime) ProbeSandboxCheckpoint(ctx context.Context) bool {
	if r == nil || r.cli == nil {
		return false
	}
	if r.sbxCheckpointProbe != nil {
		return r.sbxCheckpointProbe(ctx)
	}
	hasRunsc, err := r.hasRunsc(ctx)
	if err != nil || !hasRunsc {
		return false
	}
	if r.engine.EngineKind() == engine.Podman {
		// Podman's libpod checkpoint/restore API rejects non-CRIU OCI runtimes such as runsc
		// ("configured runtime does not support checkpoint/restore"); fail closed honestly so
		// callers use fallback=stop until Podman supports runsc checkpoints.
		return false
	}
	info, err := r.cli.Info(ctx, client.InfoOptions{})
	if err != nil || !info.Info.ExperimentalBuild {
		return false
	}
	runscPath := ""
	if rt, ok := info.Info.Runtimes["runsc"]; ok && strings.TrimSpace(rt.Path) != "" {
		runscPath = strings.TrimSpace(rt.Path)
	}
	if runscPath == "" {
		runscPath, err = exec.LookPath("runsc")
		if err != nil {
			return false
		}
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, runscPath, "checkpoint", "--help").CombinedOutput()
	if err != nil && !strings.Contains(strings.ToLower(string(out)), "checkpoint") {
		return false
	}
	return true
}

func validCheckpointID(id string) bool {
	if id == "" || len(id) > maxCheckpointArchiveName {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// StopSandbox stops and removes a sandbox container while preserving its named workspace volume
// (when keep_volume is true) and allowing a subsequent StartSandbox on the same sandbox_id.
func (r *Runtime) StopSandbox(ctx context.Context, req *agentpb.StopSandbox) error {
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()
	if !sandboxIDRE.MatchString(sbxID) || !sandboxIDRE.MatchString(orgID) {
		return invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	unlock := r.locks.lock("sbx:" + sbxID)
	defer unlock()
	return r.stopSandboxLocked(ctx, req)
}

func (r *Runtime) stopSandboxLocked(ctx context.Context, req *agentpb.StopSandbox) error {
	sbxID, orgID := req.GetSandboxId(), req.GetOrgId()
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandbox+"="+sbxID),
	})
	if err != nil {
		return fmt.Errorf("list sandbox containers: %w", err)
	}
	var ownedIDs []string
	var volumeName, runningID string
	for _, c := range res.Items {
		if c.Labels[LabelSandbox] != sbxID || c.Labels[LabelInstance] != "" || c.Labels[LabelSystem] != "" {
			continue
		}
		if c.Labels[LabelOrg] != orgID {
			return ErrSandboxNotFound
		}
		ownedIDs = append(ownedIDs, c.ID)
		if c.State == container.StateRunning {
			runningID = c.ID
		}
		if v := c.Labels[LabelSandboxVolume]; v != "" {
			volumeName = v
		}
	}
	if runningID != "" {
		r.stopSandboxStartup(ctx, sbxID, runningID)
	}
	for _, id := range ownedIDs {
		if _, err := r.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: false}); err != nil && !cerrdefs.IsNotFound(err) {
			// The panel still counts the sandbox as running, so its startup process must run too.
			r.relaunchSandboxStartupLocked(sbxID, orgID)
			return fmt.Errorf("stop sandbox container: %w", err)
		}
	}
	r.removeSandboxNetwork(ctx, sbxID)
	r.clearSandboxPaused(sbxID)
	r.clearSandboxDeadlineOverride(sbxID)
	r.clearPersistedSandboxSecrets(sbxID)
	r.pruneSandboxCheckpoints(sbxID, "")
	r.forgetSandboxState(sbxID, ownedIDs...)
	r.clearStartupState(sbxID)
	if !req.GetKeepVolume() && volumeName != "" {
		r.removeSandboxVolume(ctx, volumeName)
	} else if req.GetKeepVolume() && volumeName != "" {
		// Detach the loop mount while keeping both the named volume and its sparse ext4 image
		// on disk so stopped persistent sandboxes hold zero active loop devices.
		r.unmountSandboxVolume(ctx, volumeName, false)
	}
	return nil
}

// StartSandbox re-creates and starts a previously stopped persistent sandbox, mounting its
// existing named workspace volume.
func (r *Runtime) StartSandbox(ctx context.Context, req *agentpb.StartSandbox, proxyOpts *SandboxProxyConfig, hooks *SandboxCreateHooks) (*agentpb.StartSandboxResult, error) {
	spec := req.GetSpec()
	if spec == nil {
		return nil, invalid("start_sandbox spec is required")
	}
	// A container left by an earlier start or a stop that never arrived may run another image:
	// replace it, keeping the volume.
	if err := r.stopLeftoverSandbox(ctx, spec.GetSandboxId(), spec.GetOrgId()); err != nil {
		return nil, err
	}
	r.clearSandboxPaused(spec.GetSandboxId())
	r.clearSandboxDeadlineOverride(spec.GetSandboxId())
	r.clearPersistedSandboxSecrets(spec.GetSandboxId())
	r.pruneSandboxCheckpoints(spec.GetSandboxId(), "")
	cr, err := r.CreateSandbox(ctx, spec, proxyOpts, hooks)
	if err != nil {
		return nil, err
	}
	return &agentpb.StartSandboxResult{ContainerId: cr.GetContainerId()}, nil
}

func (r *Runtime) stopLeftoverSandbox(ctx context.Context, sandboxID, orgID string) error {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	unlock := r.locks.lock("sbx:" + sandboxID)
	defer unlock()
	// Under the lock: a destroy that comes after this must still stop the create that follows.
	r.clearRemovedFence(sandboxID)
	if _, found, err := r.findSandboxContainer(ctx, sandboxID, orgID); err != nil || !found {
		return err
	}
	return r.stopSandboxLocked(ctx, &agentpb.StopSandbox{SandboxId: sandboxID, OrgId: orgID, KeepVolume: true})
}

// PauseSandbox takes a memory-level checkpoint of a running sandbox container, stops the
// container (freeing RAM/CPU), and optionally encrypts and archives the checkpoint to S3.
func (r *Runtime) PauseSandbox(ctx context.Context, req *agentpb.PauseSandbox) (*agentpb.PauseSandboxResult, error) {
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()
	ckptID := req.GetCheckpointId()
	if !sandboxIDRE.MatchString(sbxID) || !sandboxIDRE.MatchString(orgID) {
		return nil, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	if !validCheckpointID(ckptID) {
		return nil, invalid("invalid checkpoint_id %q", ckptID)
	}

	unlock := r.locks.lock("sbx:" + sbxID)
	defer unlock()

	ins, found, err := r.findSandboxContainer(ctx, sbxID, orgID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrSandboxNotFound
	}
	sbxDir := filepath.Join(r.checkpointBaseDir(), sbxID)
	ckptPath := filepath.Join(sbxDir, ckptID)

	rollbackPause := func() error {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if r.engine.EngineKind() == engine.Podman {
			if r.libpod == nil {
				return errors.New("podman libpod API is unavailable for rollback restore")
			}
			archiveFile := filepath.Join(ckptPath, "checkpoint.tar")
			if _, rerr := r.libpod.Restore(rctx, archiveFile, SandboxContainerName(sbxID)); rerr != nil {
				return rerr
			}
			_ = os.RemoveAll(ckptPath)
			r.clearSandboxPaused(sbxID)
			return nil
		}
		if _, rerr := r.cli.ContainerStart(rctx, ins.ID, client.ContainerStartOptions{
			CheckpointID:  ckptID,
			CheckpointDir: sbxDir,
		}); rerr != nil {
			return rerr
		}
		_ = os.RemoveAll(ckptPath)
		r.clearSandboxPaused(sbxID)
		return nil
	}

	if ins.State == nil || !ins.State.Running {
		// Idempotent replay across agent restarts: if this exact checkpoint_id already paused the
		// container on disk, recover the persisted archival outcome (or complete the requested S3
		// upload) and return its measured metadata instead of failing with not found.
		if r.sandboxPausedCheckpoint(sbxID) == ckptID {
			if st, statErr := os.Stat(ckptPath); statErr == nil && st.IsDir() {
				if sizeBytes, sumHex, merr := dirSizeAndHash(ckptPath); merr == nil && sizeBytes <= core.MaxSandboxCheckpointBytes {
					archived := req.GetArchiveKey() != "" && r.sandboxArchivedCheckpoint(sbxID, ckptID, req.GetArchiveKey())
					if !archived && req.GetArchiveS3() != nil && req.GetArchiveKey() != "" {
						if uerr := r.uploadCheckpointArchive(ctx, ckptPath, req.GetArchiveS3(), req.GetArchiveKey(), req.GetArchiveEncryption()); uerr != nil {
							if rerr := rollbackPause(); rerr != nil {
								if r.log != nil {
									r.log.Warn("sandbox pause replay S3 archive failed and rollback restore failed; preserving local checkpoint",
										"sandbox", sbxID, "checkpoint", ckptID, "archive_err", uerr, "rollback_err", rerr)
								}
								r.pruneSandboxCheckpoints(sbxID, ckptID)
								return &agentpb.PauseSandboxResult{
									CheckpointId: ckptID,
									SizeBytes:    sizeBytes,
									Sha256:       sumHex,
									CpuSignature: CPUSignature(),
									Archived:     false,
								}, nil
							}
							return nil, fmt.Errorf("archive checkpoint to S3: %w", uerr)
						}
						r.markSandboxArchived(sbxID, ckptID, req.GetArchiveKey())
						archived = true
					}
					r.pruneSandboxCheckpoints(sbxID, ckptID)
					return &agentpb.PauseSandboxResult{
						CheckpointId: ckptID,
						SizeBytes:    sizeBytes,
						Sha256:       sumHex,
						CpuSignature: CPUSignature(),
						Archived:     archived,
					}, nil
				}
			}
		}
		return nil, ErrSandboxNotFound
	}
	if ins.Config != nil && ins.Config.Labels[LabelSandboxNetwork] == string(core.SandboxNetworkAllowlist) {
		return nil, invalid("memory pause is not supported for network_mode=allowlist; use stop/start instead")
	}

	if err := os.MkdirAll(sbxDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare checkpoint dir: %w", err)
	}
	_ = os.RemoveAll(ckptPath)

	// The checkpoint ends the container; a supervisor that saw that would try to restart into it.
	r.detachSandboxStartup(sbxID)
	defer func() {
		// Nothing to do unless the pause failed or was rolled back and the container still runs.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		r.restoreSandboxStartupLocked(rctx, sbxID, orgID)
	}()

	if r.engine.EngineKind() == engine.Podman {
		if r.libpod == nil {
			return nil, errors.New("podman libpod API is unavailable for checkpointing")
		}
		if err := os.MkdirAll(ckptPath, 0o700); err != nil {
			return nil, fmt.Errorf("create podman checkpoint dir: %w", err)
		}
		archiveFile := filepath.Join(ckptPath, "checkpoint.tar")
		if err := r.libpod.Checkpoint(ctx, ins.ID, archiveFile, false); err != nil {
			_ = os.RemoveAll(ckptPath)
			return nil, fmt.Errorf("podman checkpoint sandbox: %w", err)
		}
	} else {
		_, err := r.cli.CheckpointCreate(ctx, ins.ID, client.CheckpointCreateOptions{
			CheckpointID:  ckptID,
			CheckpointDir: sbxDir,
			Exit:          true,
		})
		if err != nil {
			_ = os.RemoveAll(ckptPath)
			return nil, fmt.Errorf("checkpoint sandbox: %w", err)
		}
	}

	r.forgetSandboxCache(sbxID)
	r.invalidateCgroupMeta(ins.ID)
	if err := r.markSandboxPaused(sbxID, ckptID); err != nil && r.log != nil {
		r.log.Warn("write sandbox paused marker failed", "sandbox", sbxID, "err", err)
	}

	sizeBytes, sumHex, err := dirSizeAndHash(ckptPath)
	if err != nil {
		if rerr := rollbackPause(); rerr != nil {
			_ = os.RemoveAll(ckptPath)
			r.clearSandboxPaused(sbxID)
		}
		return nil, fmt.Errorf("measure checkpoint: %w", err)
	}
	if sizeBytes > core.MaxSandboxCheckpointBytes {
		if rerr := rollbackPause(); rerr != nil {
			_ = os.RemoveAll(ckptPath)
			r.clearSandboxPaused(sbxID)
		}
		return nil, fmt.Errorf("checkpoint size %d exceeds limit %d", sizeBytes, core.MaxSandboxCheckpointBytes)
	}

	archived := false
	if req.GetArchiveS3() != nil && req.GetArchiveKey() != "" {
		if err := r.uploadCheckpointArchive(ctx, ckptPath, req.GetArchiveS3(), req.GetArchiveKey(), req.GetArchiveEncryption()); err != nil {
			// CheckpointCreate already exited the container. Try to restore it so panel's rollback
			// to SandboxRunning matches live container state; if rollback restore fails, keep the
			// local checkpoint intact and report Archived=false so the sandbox stays recoverable.
			if rerr := rollbackPause(); rerr != nil {
				if r.log != nil {
					r.log.Warn("sandbox pause S3 archive failed and rollback restore failed; preserving local checkpoint",
						"sandbox", sbxID, "checkpoint", ckptID, "archive_err", err, "rollback_err", rerr)
				}
				r.pruneSandboxCheckpoints(sbxID, ckptID)
				return &agentpb.PauseSandboxResult{
					CheckpointId: ckptID,
					SizeBytes:    sizeBytes,
					Sha256:       sumHex,
					CpuSignature: CPUSignature(),
					Archived:     false,
				}, nil
			}
			return nil, fmt.Errorf("archive checkpoint to S3: %w", err)
		}
		r.markSandboxArchived(sbxID, ckptID, req.GetArchiveKey())
		archived = true
	}

	r.pruneSandboxCheckpoints(sbxID, ckptID)
	return &agentpb.PauseSandboxResult{
		CheckpointId: ckptID,
		SizeBytes:    sizeBytes,
		Sha256:       sumHex,
		CpuSignature: CPUSignature(),
		Archived:     archived,
	}, nil
}

// ResumeSandbox restores a paused sandbox from its local (or S3-archived) memory checkpoint.
// If checkpoint restoration fails and AllowColdFallback is set with a FallbackSpec, it cleanly
// removes the exited container (preserving any named volume) and cold-starts a replacement.
func (r *Runtime) ResumeSandbox(ctx context.Context, req *agentpb.ResumeSandbox, proxyOpts *SandboxProxyConfig, hooks *SandboxCreateHooks) (*agentpb.ResumeSandboxResult, error) {
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()
	ckptID := req.GetCheckpointId()
	if !sandboxIDRE.MatchString(sbxID) || !sandboxIDRE.MatchString(orgID) {
		return nil, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}

	restoreMem := func() (*agentpb.ResumeSandboxResult, error) {
		if !validCheckpointID(ckptID) {
			return nil, invalid("invalid checkpoint_id %q", ckptID)
		}
		unlock := r.locks.lock("sbx:" + sbxID)
		defer unlock()

		if spec := req.GetFallbackSpec(); spec != nil {
			if spec.GetSandboxId() != sbxID || spec.GetOrgId() != orgID {
				return nil, invalid("resume fallback_spec sandbox_id and org_id must match request")
			}
			// Memory restore starts user processes before per-IP egress firewall rules can be
			// re-established for the restored container IP; refuse memory restore for allowlist
			// sandboxes so callers fail closed or fall back to cold_start (which blocks before exec).
			if spec.GetNetworkMode() == string(core.SandboxNetworkAllowlist) {
				return nil, invalid("memory resume is not supported for network_mode=allowlist; use cold_start fallback")
			}
		}

		if ins, found, ferr := r.findSandboxContainer(ctx, sbxID, orgID); ferr == nil && found && ins.State != nil && ins.State.Running {
			if ins.Config != nil && ins.Config.Labels[LabelSandboxNetwork] == string(core.SandboxNetworkAllowlist) {
				return nil, invalid("memory resume is not supported for network_mode=allowlist; use cold_start fallback")
			}
			// Idempotent replay across agent restarts: container is already running after a
			// completed restore whose reply was lost before the panel committed it.
			if hooks != nil && hooks.BeforeSnapshot != nil {
				if err := hooks.BeforeSnapshot(ctx, ins.ID, sandboxEndpointsIPs(ins)); err != nil {
					return nil, err
				}
			}
			r.clearSandboxPaused(sbxID)
			r.pruneSandboxCheckpoints(sbxID, "")
			r.restoreSandboxStartupLocked(ctx, sbxID, orgID)
			return &agentpb.ResumeSandboxResult{
				ContainerId:  ins.ID,
				RestoredMode: "memory",
			}, nil
		}

		sbxDir := filepath.Join(r.checkpointBaseDir(), sbxID)
		ckptPath := filepath.Join(sbxDir, ckptID)
		if _, statErr := os.Stat(ckptPath); errors.Is(statErr, os.ErrNotExist) {
			if req.GetArchiveS3() != nil && req.GetArchiveKey() != "" {
				if err := os.MkdirAll(sbxDir, 0o700); err != nil {
					return nil, fmt.Errorf("prepare checkpoint dir: %w", err)
				}
				if err := r.downloadCheckpointArchive(ctx, ckptPath, req.GetArchiveS3(), req.GetArchiveKey(), req.GetArchiveDecryptionKeys()); err != nil {
					return nil, fmt.Errorf("download checkpoint archive: %w", err)
				}
			} else {
				return nil, fmt.Errorf("checkpoint %s not found on node", ckptID)
			}
		}

		if spec := req.GetFallbackSpec(); spec != nil && spec.GetStorageMode() == string(core.SandboxStorageVolume) && spec.GetVolumeName() != "" {
			if err := r.ensureSandboxVolume(ctx, spec.GetVolumeName(), orgID, sbxID, int(spec.GetDiskMb())); err != nil {
				return nil, fmt.Errorf("ensure sandbox volume before restore: %w", err)
			}
		}

		var containerID string
		if r.engine.EngineKind() == engine.Podman {
			if r.libpod == nil {
				return nil, errors.New("podman libpod API is unavailable for restore")
			}
			archiveFile := filepath.Join(ckptPath, "checkpoint.tar")
			id, err := r.libpod.Restore(ctx, archiveFile, SandboxContainerName(sbxID))
			if err != nil {
				return nil, fmt.Errorf("podman restore sandbox: %w", err)
			}
			containerID = id
		} else {
			ins, found, err := r.findSandboxContainer(ctx, sbxID, orgID)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, ErrSandboxNotFound
			}
			if ins.Config != nil && ins.Config.Labels[LabelSandboxNetwork] == string(core.SandboxNetworkAllowlist) {
				return nil, invalid("memory resume is not supported for network_mode=allowlist; use cold_start fallback")
			}
			if req.GetFallbackSpec() == nil && ins.Config != nil && ins.Config.Labels[LabelSandboxVolume] != "" {
				if err := r.ensureSandboxVolume(ctx, ins.Config.Labels[LabelSandboxVolume], orgID, sbxID, 0); err != nil {
					return nil, fmt.Errorf("ensure sandbox volume before restore: %w", err)
				}
			}
			containerID = ins.ID
			if _, err := r.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{
				CheckpointID:  ckptID,
				CheckpointDir: sbxDir,
			}); err != nil {
				return nil, fmt.Errorf("restore sandbox checkpoint: %w", err)
			}
		}

		ins, err := r.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect restored sandbox: %w", err)
		}
		if !sandboxOwned(ins.Container, sbxID, orgID) {
			_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), containerID, client.ContainerRemoveOptions{Force: true})
			return nil, ErrSandboxNotFound
		}
		if hooks != nil && hooks.BeforeSnapshot != nil {
			if err := hooks.BeforeSnapshot(ctx, containerID, sandboxEndpointsIPs(ins.Container)); err != nil {
				_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), containerID, client.ContainerRemoveOptions{Force: true})
				if hooks.OnRollback != nil {
					hooks.OnRollback(context.WithoutCancel(ctx))
				}
				return nil, err
			}
		}
		if spec := req.GetFallbackSpec(); spec != nil {
			r.ensureSandboxRedact(sbxID, ins.Container, spec.GetRedact(), proxyOpts)
			if dl := spec.GetHardDeadlineUnix(); dl > 0 {
				r.setSandboxDeadlineOverride(sbxID, dl)
			}
		}
		r.clearSandboxPaused(sbxID)
		r.pruneSandboxCheckpoints(sbxID, "")
		wsRO := ins.Container.Config != nil && ins.Container.Config.Labels[LabelSandboxWorkspace] == string(core.SandboxWorkspaceReadOnly)
		r.cacheSandboxInfo(sbxID, containerID, orgID, wsRO)
		r.restoreSandboxStartupLocked(ctx, sbxID, orgID)
		return &agentpb.ResumeSandboxResult{
			ContainerId:  containerID,
			RestoredMode: "memory",
		}, nil
	}

	res, err := restoreMem()
	if err == nil {
		return res, nil
	}
	if !req.GetAllowColdFallback() || req.GetFallbackSpec() == nil {
		return nil, err
	}
	_ = r.StopSandbox(ctx, &agentpb.StopSandbox{SandboxId: sbxID, OrgId: orgID, KeepVolume: true})
	r.clearRemovedFence(sbxID)
	cr, cerr := r.CreateSandbox(ctx, req.GetFallbackSpec(), proxyOpts, hooks)
	if cerr != nil {
		return nil, fmt.Errorf("checkpoint restore failed (%v); cold fallback also failed: %w", err, cerr)
	}
	return &agentpb.ResumeSandboxResult{
		ContainerId:  cr.GetContainerId(),
		RestoredMode: "cold_start",
	}, nil
}

// RevertSandbox clears /home/user in a running sandbox and restores a workspace snapshot in place.
func (r *Runtime) RevertSandbox(ctx context.Context, req *agentpb.RevertSandbox) error {
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()
	if !sandboxIDRE.MatchString(sbxID) || !sandboxIDRE.MatchString(orgID) {
		return invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	if req.GetSnapshotS3() == nil || req.GetSnapshotKey() == "" {
		return invalid("snapshot_s3 and snapshot_key are required")
	}
	if err := validateSnapshotKey(req.GetSnapshotKey()); err != nil {
		return err
	}
	if err := checkSnapshotEndpoint(ctx, req.GetSnapshotS3(), r.snapshotDial); err != nil {
		return err
	}

	unlock := r.locks.lock("sbx:" + sbxID)
	defer unlock()

	ins, err := r.runningSandboxContainer(ctx, sbxID, orgID)
	if err != nil {
		return err
	}
	if ins.Config != nil && ins.Config.Labels[LabelSandboxWorkspace] == string(core.SandboxWorkspaceReadOnly) {
		return invalid("cannot revert a sandbox whose workspace is read-only")
	}

	// Download, decrypt, authenticate, and sanitize the replacement snapshot BEFORE clearing
	// /home/user so any S3, credential, decryption, or archive error leaves the live workspace intact.
	s3cli, err := newSnapshotS3(req.GetSnapshotS3(), r.snapshotDial)
	if err != nil {
		return scrubSnapshotErr(err, req.GetSnapshotS3().GetSecretKey())
	}
	obj, err := s3cli.GetObject(ctx, req.GetSnapshotS3().GetBucket(), req.GetSnapshotKey(), minio.GetObjectOptions{})
	if err != nil {
		return scrubSnapshotErr(fmt.Errorf("download snapshot: %w", err), req.GetSnapshotS3().GetSecretKey())
	}
	defer obj.Close()
	if _, err := obj.Stat(); err != nil {
		return scrubSnapshotErr(fmt.Errorf("download snapshot: %w", err), req.GetSnapshotS3().GetSecretKey())
	}

	diskMB := int(req.GetDiskMb())
	if diskMB <= 0 {
		diskMB = core.DefaultSandboxDiskMB
	}
	shim := &agentpb.CreateSandbox{
		SnapshotKey:            req.GetSnapshotKey(),
		SnapshotEncryption:     req.GetSnapshotEncryption(),
		SnapshotDecryptionKeys: req.GetSnapshotDecryptionKeys(),
	}
	stagedFile, err := os.CreateTemp("", "berth-sbx-revert-*.tar")
	if err != nil {
		return fmt.Errorf("create revert staging file: %w", err)
	}
	stagedPath := stagedFile.Name()
	defer func() {
		_ = stagedFile.Close()
		_ = os.Remove(stagedPath)
	}()
	if err := os.Chmod(stagedPath, 0o600); err != nil {
		return fmt.Errorf("chmod revert staging file: %w", err)
	}
	if err := stageValidatedSnapshotTar(obj, shim, diskMB, core.MaxSandboxSnapshotBytes, stagedFile); err != nil {
		return scrubSnapshotErr(err, req.GetSnapshotS3().GetSecretKey())
	}
	if _, err := stagedFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind revert staging file: %w", err)
	}

	if _, code, err := execIO(ctx, r.cli, ins.ID, SandboxUser, []string{"/bin/sh", "-c", sandboxClearHomeScript}, nil, 4<<10); err != nil || code != 0 {
		if err != nil {
			return fmt.Errorf("clear workspace before revert: %w", err)
		}
		return fmt.Errorf("clear workspace before revert: exit %d", code)
	}
	var entriesDone atomic.Bool
	entriesDone.Store(true)
	code, execErr := execTarExtract(ctx, r.cli, ins.ID, SandboxUser, SandboxHomeDir, stagedFile, &entriesDone)
	if execErr != nil {
		return execErr
	}
	if code == 126 || code == 127 {
		return ErrSandboxUtilityMissing
	}
	if code != 0 {
		return fmt.Errorf("extract snapshot failed (exit %d)", code)
	}
	return nil
}

// ForkSandbox creates a new target sandbox and streams /home/user directly from source_sandbox_id
// into the target sandbox as UID 1000:1000 without temporary host files or shell interpolation.
func (r *Runtime) ForkSandbox(ctx context.Context, req *agentpb.ForkSandbox, proxyOpts *SandboxProxyConfig, hooks *SandboxCreateHooks) (*agentpb.CreateSandboxResult, error) {
	srcID := req.GetSourceSandboxId()
	orgID := req.GetSourceOrgId()
	target := req.GetTarget()
	if !sandboxIDRE.MatchString(srcID) || !sandboxIDRE.MatchString(orgID) || target == nil {
		return nil, invalid("source_sandbox_id, org_id, and target spec are required")
	}
	if target.GetOrgId() != orgID {
		return nil, invalid("fork target org_id must match source org_id")
	}
	wantRO := target.GetWorkspaceMode() == string(core.SandboxWorkspaceReadOnly)
	if wantRO && target.GetStorageMode() != string(core.SandboxStorageVolume) {
		return nil, invalid("fork with workspace_mode=read-only requires storage_mode=volume")
	}
	srcIns, err := r.runningSandboxContainer(ctx, srcID, orgID)
	if err != nil {
		return nil, err
	}
	createSpec := target
	if wantRO {
		// Stage with a writable named volume first so tar extraction can populate /home/user,
		// then recreate the container read-only on the populated volume (matches snapshot restore).
		createSpec = proto.Clone(target).(*agentpb.CreateSandbox)
		createSpec.WorkspaceMode = string(core.SandboxWorkspaceWrite)
	}
	cr, err := r.CreateSandbox(ctx, createSpec, proxyOpts, hooks)
	if err != nil {
		return nil, err
	}

	diskMB := int(target.GetDiskMb())
	if diskMB <= 0 {
		diskMB = core.DefaultSandboxDiskMB
	}
	maxBytes := int64(diskMB) << 20
	if maxBytes > core.MaxSandboxSnapshotBytes {
		maxBytes = core.MaxSandboxSnapshotBytes
	}

	// Stream tar directly from source container -> sanitizeTarStream -> target container.
	rawR, rawW := io.Pipe()
	sanR, sanW := io.Pipe()
	var entriesDone, benignPipe atomic.Bool

	srcErrCh := make(chan error, 1)
	go func() {
		err := execTarStreamOut(ctx, r.cli, srcIns.ID, SandboxUser, []string{"tar", "-cf", "-", "-C", SandboxHomeDir, "."}, rawW)
		_ = rawW.CloseWithError(err)
		srcErrCh <- err
	}()
	sanErrCh := make(chan error, 1)
	go func() {
		err := sanitizeTarStream(rawR, sanW, maxBytes, &entriesDone, &benignPipe)
		_ = rawR.Close()
		_ = sanW.CloseWithError(err)
		sanErrCh <- err
	}()
	code, extErr := execTarExtract(ctx, r.cli, cr.GetContainerId(), SandboxUser, SandboxHomeDir, sanR, &entriesDone)
	_ = sanR.Close()
	srcErr := <-srcErrCh
	sanErr := <-sanErrCh

	var copyErr error
	switch {
	case sanErr != nil:
		copyErr = sanErr
	case extErr != nil:
		copyErr = extErr
	case code != 0:
		copyErr = fmt.Errorf("fork workspace extract failed (exit %d)", code)
	case srcErr != nil:
		copyErr = srcErr
	}
	if copyErr != nil {
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		_ = r.DestroySandbox(rctx, target.GetSandboxId(), orgID)
		if hooks != nil && hooks.OnRollback != nil {
			hooks.OnRollback(rctx)
		}
		rcancel()
		return nil, fmt.Errorf("fork sandbox workspace: %w", copyErr)
	}
	if wantRO {
		// Replace the staging container with a kernel-enforced read-only mount over the populated volume.
		if _, rmErr := r.cli.ContainerRemove(ctx, cr.GetContainerId(), client.ContainerRemoveOptions{Force: true, RemoveVolumes: false}); rmErr != nil && !cerrdefs.IsNotFound(rmErr) {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = r.DestroySandbox(rctx, target.GetSandboxId(), orgID)
			if hooks != nil && hooks.OnRollback != nil {
				hooks.OnRollback(rctx)
			}
			rcancel()
			return nil, fmt.Errorf("recreate read-only forked sandbox: %w", rmErr)
		}
		roCR, roErr := r.CreateSandbox(ctx, target, proxyOpts, hooks)
		if roErr != nil {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = r.DestroySandbox(rctx, target.GetSandboxId(), orgID)
			if hooks != nil && hooks.OnRollback != nil {
				hooks.OnRollback(rctx)
			}
			rcancel()
			return nil, fmt.Errorf("start read-only forked sandbox: %w", roErr)
		}
		return roCR, nil
	}
	return cr, nil
}

// RemoveSandboxCheckpoints deletes all local checkpoint files and paused/deadline/redact markers for sandboxID.
func (r *Runtime) RemoveSandboxCheckpoints(sandboxID string) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	_ = os.RemoveAll(filepath.Join(r.checkpointBaseDir(), sandboxID))
}

// pruneSandboxCheckpoints deletes local checkpoint directories for sandboxID other than
// keepCheckpointID while preserving hidden state files (.paused, .deadline, .redact).
func (r *Runtime) pruneSandboxCheckpoints(sandboxID, keepCheckpointID string) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	sbxDir := filepath.Join(r.checkpointBaseDir(), sandboxID)
	entries, err := os.ReadDir(sbxDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || (keepCheckpointID != "" && name == keepCheckpointID) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(sbxDir, name))
	}
}

func (r *Runtime) rememberSandboxSecrets(sandboxID string, extra []string) error {
	if !sandboxIDRE.MatchString(sandboxID) || len(extra) == 0 {
		return nil
	}
	clean := dedupeStrings(extra)
	if len(clean) == 0 {
		return nil
	}
	key := "sbx:" + sandboxID
	r.redactMu.Lock()
	defer r.redactMu.Unlock()

	// Persist runtime secrets (e.g. stateful code-context env) in a root-only 0600 file so
	// redaction survives agent restarts/reconnects while the container kernel stays alive.
	// Fail closed rather than silently evicting older active context secrets (Hard Rule 5).
	persisted := r.loadPersistedSandboxSecretsLocked(sandboxID)
	merged := dedupeStrings(append(persisted, clean...))
	if len(merged) > maxPersistedSandboxSecrets {
		return invalid("sandbox exceeded maximum distinct runtime secret values (%d)", maxPersistedSandboxSecrets)
	}
	dir := filepath.Join(r.checkpointBaseDir(), sandboxID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare sandbox redaction dir: %w", err)
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("encode sandbox redaction secrets: %w", err)
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	target := filepath.Join(dir, sandboxRedactSecretsFile)
	tmp := target + ".tmp." + hex.EncodeToString(rnd[:])
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("write sandbox redaction secrets: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("persist sandbox redaction secrets: %w", err)
	}
	if r.redact == nil {
		r.redact = map[string][]string{}
	}
	r.redact[key] = dedupeStrings(append(append([]string(nil), r.redact[key]...), clean...))
	delete(r.sbxRedactorCache, key)
	return nil
}

func (r *Runtime) loadPersistedSandboxSecretsLocked(sandboxID string) []string {
	if !sandboxIDRE.MatchString(sandboxID) {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxRedactSecretsFile))
	if err != nil {
		return nil
	}
	var vals []string
	if err := json.Unmarshal(b, &vals); err != nil {
		return nil
	}
	return dedupeStrings(vals)
}

func (r *Runtime) clearPersistedSandboxSecrets(sandboxID string) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	r.redactMu.Lock()
	delete(r.redact, "sbx:"+sandboxID)
	delete(r.redactHydrated, "sbx:"+sandboxID)
	delete(r.sbxRedactorCache, "sbx:"+sandboxID)
	r.redactMu.Unlock()
	_ = os.Remove(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxRedactSecretsFile))
}

func (r *Runtime) markSandboxPaused(sandboxID, checkpointID string) error {
	if !sandboxIDRE.MatchString(sandboxID) {
		return nil
	}
	r.sbxCodeMu.Lock()
	delete(r.sbxKernelReady, sandboxID)
	r.sbxCodeMu.Unlock()
	dir := filepath.Join(r.checkpointBaseDir(), sandboxID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, sandboxPausedMarkerFile), []byte(checkpointID+"\n"), 0o600)
}

func (r *Runtime) clearSandboxPaused(sandboxID string) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	dir := filepath.Join(r.checkpointBaseDir(), sandboxID)
	_ = os.Remove(filepath.Join(dir, sandboxPausedMarkerFile))
	_ = os.Remove(filepath.Join(dir, sandboxArchivedMarkerFile))
}

func (r *Runtime) markSandboxArchived(sandboxID, checkpointID, archiveKey string) {
	if !sandboxIDRE.MatchString(sandboxID) || checkpointID == "" || archiveKey == "" {
		return
	}
	dir := filepath.Join(r.checkpointBaseDir(), sandboxID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, sandboxArchivedMarkerFile), []byte(checkpointID+"\n"+archiveKey+"\n"), 0o600)
}

func (r *Runtime) sandboxArchivedCheckpoint(sandboxID, checkpointID, archiveKey string) bool {
	if !sandboxIDRE.MatchString(sandboxID) || checkpointID == "" || archiveKey == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxArchivedMarkerFile))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(b)) == checkpointID+"\n"+archiveKey
}

func (r *Runtime) isSandboxPaused(sandboxID string) bool {
	if !sandboxIDRE.MatchString(sandboxID) {
		return false
	}
	st, err := os.Stat(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxPausedMarkerFile))
	return err == nil && !st.IsDir()
}

func (r *Runtime) sandboxPausedCheckpoint(sandboxID string) string {
	if !sandboxIDRE.MatchString(sandboxID) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxPausedMarkerFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (r *Runtime) setSandboxDeadlineOverride(sandboxID string, deadlineUnix int64) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	if deadlineUnix <= 0 {
		r.clearSandboxDeadlineOverride(sandboxID)
		return
	}
	dir := filepath.Join(r.checkpointBaseDir(), sandboxID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, sandboxDeadlineOverrideFile), []byte(strconv.FormatInt(deadlineUnix, 10)+"\n"), 0o600)
}

func (r *Runtime) clearSandboxDeadlineOverride(sandboxID string) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	_ = os.Remove(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxDeadlineOverrideFile))
}

func (r *Runtime) sandboxDeadlineOverride(sandboxID string) int64 {
	if !sandboxIDRE.MatchString(sandboxID) {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxDeadlineOverrideFile))
	if err != nil {
		return 0
	}
	dl, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || dl <= 0 {
		return 0
	}
	return dl
}

func dirSizeAndHash(dir string) (int64, string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return 0, "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	var total int64
	for _, p := range paths {
		rel, _ := filepath.Rel(dir, p)
		_, _ = io.WriteString(h, rel+"\x00")
		f, err := os.Open(p)
		if err != nil {
			return 0, "", err
		}
		n, err := io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return 0, "", err
		}
		total += n
	}
	return total, hex.EncodeToString(h.Sum(nil)), nil
}

func (r *Runtime) uploadCheckpointArchive(ctx context.Context, ckptDir string, target *agentpb.S3Target, key string, enc *agentpb.BackupEncryption) error {
	if err := validateSnapshotKey(key); err != nil {
		return err
	}
	if err := checkSnapshotEndpoint(ctx, target, r.snapshotDial); err != nil {
		return err
	}
	s3cli, err := newSnapshotS3(target, r.snapshotDial)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		var dst io.WriteCloser = pw
		if enc != nil && len(enc.GetKey()) > 0 {
			if err := validateSnapshotEncryption(enc); err != nil {
				_ = pw.CloseWithError(err)
				errCh <- err
				return
			}
			ew, err := backupcrypto.NewEncryptWriter(pw, enc.GetKey(), backupcrypto.HeaderMeta{
				KeyVersion: uint16(enc.GetKeyVersion()),
				OrgSalt:    enc.GetOrgSalt(),
				KDF: backupcrypto.KDFParams{
					MemMiB:  uint16(enc.GetKdfMemMib()),
					Time:    uint8(enc.GetKdfTime()),
					Threads: uint8(enc.GetKdfThreads()),
				},
			}, backupcrypto.Scope{
				OrgID:     enc.GetOrgId(),
				ServiceID: enc.GetServiceId(),
				ObjectKey: key,
			})
			if err != nil {
				_ = pw.CloseWithError(err)
				errCh <- err
				return
			}
			dst = ew
		}
		gz, _ := gzip.NewWriterLevel(dst, gzip.BestSpeed)
		tw := tar.NewWriter(gz)
		walkErr := filepath.WalkDir(ckptDir, func(p string, d os.DirEntry, werr error) error {
			if werr != nil || p == ckptDir {
				return werr
			}
			rel, err := filepath.Rel(ckptDir, p)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if !d.IsDir() {
				f, err := os.Open(p)
				if err != nil {
					return err
				}
				_, cErr := io.Copy(tw, f)
				_ = f.Close()
				if cErr != nil {
					return cErr
				}
			}
			return nil
		})
		if err := tw.Close(); err != nil && walkErr == nil {
			walkErr = err
		}
		if err := gz.Close(); err != nil && walkErr == nil {
			walkErr = err
		}
		if dst != pw {
			if err := dst.Close(); err != nil && walkErr == nil {
				walkErr = err
			}
		}
		_ = pw.CloseWithError(walkErr)
		errCh <- walkErr
	}()
	_, putErr := s3cli.PutObject(ctx, target.GetBucket(), key, pr, -1, minio.PutObjectOptions{
		ContentType: "application/octet-stream",
	})
	_ = pr.Close()
	packErr := <-errCh
	if putErr != nil {
		return scrubSnapshotErr(putErr, target.GetSecretKey())
	}
	return scrubSnapshotErr(packErr, target.GetSecretKey())
}

func (r *Runtime) downloadCheckpointArchive(ctx context.Context, ckptDir string, target *agentpb.S3Target, key string, decKeys []*agentpb.BackupEncryption) error {
	if err := validateSnapshotKey(key); err != nil {
		return err
	}
	if err := checkSnapshotEndpoint(ctx, target, r.snapshotDial); err != nil {
		return err
	}
	s3cli, err := newSnapshotS3(target, r.snapshotDial)
	if err != nil {
		return err
	}
	obj, err := s3cli.GetObject(ctx, target.GetBucket(), key, minio.GetObjectOptions{})
	if err != nil {
		return scrubSnapshotErr(err, target.GetSecretKey())
	}
	defer obj.Close()

	keys := map[uint16][]byte{}
	var scopeOrg, scopeSvc string
	for _, dk := range decKeys {
		if dk == nil || len(dk.GetKey()) == 0 || dk.GetKeyVersion() == 0 || dk.GetKeyVersion() > 0xffff {
			continue
		}
		keys[uint16(dk.GetKeyVersion())] = slices.Clone(dk.GetKey())
		if scopeOrg == "" {
			scopeOrg = dk.GetOrgId()
		}
		if scopeSvc == "" {
			scopeSvc = dk.GetServiceId()
		}
	}
	defer func() {
		for _, k := range keys {
			clear(k)
		}
	}()

	isEnc, replay, err := backupcrypto.PeekEncrypted(obj)
	if err != nil {
		return fmt.Errorf("read checkpoint header: %w", err)
	}
	if len(decKeys) > 0 && !isEnc {
		return errors.New("checkpoint encryption is required but archive is not encrypted")
	}
	var reader io.Reader = replay
	if isEnc {
		if len(keys) == 0 || scopeOrg == "" || scopeSvc == "" {
			return errors.New("checkpoint is encrypted but no decryption key was provided")
		}
		dr, err := backupcrypto.NewDecryptReaderByVersion(replay, func(ver uint16) ([]byte, error) {
			k, ok := keys[ver]
			if !ok {
				return nil, fmt.Errorf("missing checkpoint decryption key version %d", ver)
			}
			return k, nil
		}, backupcrypto.Scope{
			OrgID:     scopeOrg,
			ServiceID: scopeSvc,
			ObjectKey: key,
		})
		if err != nil {
			return fmt.Errorf("decrypt checkpoint: %w", err)
		}
		reader = dr
	}
	limComp := &io.LimitedReader{R: reader, N: core.MaxSandboxCheckpointBytes + 1}
	br := bufio.NewReader(limComp)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return fmt.Errorf("open checkpoint gzip: %w", err)
	}
	gz.Multistream(false)
	defer gz.Close()

	// Extract into a sibling staging directory and atomically rename into ckptDir ONLY after
	// gzip trailer + AEAD final auth frame verification pass (B8).
	var stageRand [8]byte
	_, _ = rand.Read(stageRand[:])
	stageDir := ckptDir + ".tmp-" + hex.EncodeToString(stageRand[:])
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	cleanupStage := func() { _ = os.RemoveAll(stageDir) }

	cleanRoot := filepath.Clean(stageDir) + string(os.PathSeparator)
	uncomp := &boundReader{r: gz, rem: core.MaxSandboxCheckpointBytes}
	tr := tar.NewReader(uncomp)
	var written int64
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanupStage()
			return err
		}
		entries++
		if entries > maxCheckpointArchiveEntries {
			cleanupStage()
			return fmt.Errorf("checkpoint archive exceeds maximum entry count (%d)", maxCheckpointArchiveEntries)
		}
		dst := filepath.Join(stageDir, filepath.FromSlash(hdr.Name))
		if !strings.HasPrefix(filepath.Clean(dst)+string(os.PathSeparator), cleanRoot) && filepath.Clean(dst) != filepath.Clean(stageDir) {
			cleanupStage()
			return fmt.Errorf("checkpoint archive path escape: %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o700); err != nil {
				cleanupStage()
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				cleanupStage()
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				cleanupStage()
				return err
			}
			n, cErr := io.Copy(f, io.LimitReader(tr, core.MaxSandboxCheckpointBytes-written+1))
			_ = f.Close()
			if cErr != nil {
				cleanupStage()
				return cErr
			}
			written += n
			if written > core.MaxSandboxCheckpointBytes {
				cleanupStage()
				return errors.New("checkpoint archive exceeds maximum allowed size")
			}
		default:
			cleanupStage()
			return fmt.Errorf("disallowed entry type in checkpoint archive: %q", hdr.Name)
		}
	}
	if err := gz.Close(); err != nil {
		cleanupStage()
		return fmt.Errorf("verify checkpoint gzip: %w", err)
	}
	// Drain br -> limComp -> reader to authenticate the AEAD final frame and catch trailing data / overflow (B8).
	trailing, err := io.Copy(io.Discard, br)
	if err != nil {
		cleanupStage()
		return fmt.Errorf("verify checkpoint authentication: %w", err)
	}
	if limComp.N == 0 {
		cleanupStage()
		return errors.New("compressed checkpoint archive exceeds maximum allowed size")
	}
	if trailing != 0 {
		cleanupStage()
		return errors.New("unexpected trailing data after checkpoint archive")
	}
	_ = os.RemoveAll(ckptDir)
	if err := os.Rename(stageDir, ckptDir); err != nil {
		cleanupStage()
		return fmt.Errorf("finalize checkpoint dir: %w", err)
	}
	return nil
}

// clearRemovedFence removes sandboxID from the removed fence map so a stopped persistent
// sandbox can be cleanly started again on the same node.
func (r *Runtime) clearRemovedFence(sandboxID string) {
	r.removed.delete("sbx:" + sandboxID)
}

// removeSandboxVolume unmounts any loopback quota filesystem, removes the named Docker/Podman
// volume, and deletes its backing sparse ext4 image when a persistent sandbox is destroyed.
func (r *Runtime) removeSandboxVolume(ctx context.Context, volumeName string) error {
	if volumeName == "" || !sandboxVolumeNameRE.MatchString(volumeName) {
		return nil
	}
	r.unmountSandboxVolume(ctx, volumeName, true)
	// The image goes first: a retry finds it only through the engine's volume.
	imgPath := filepath.Join(r.volumeBaseDir(), volumeName+".img")
	err := os.Remove(imgPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		err = fmt.Errorf("remove sandbox volume image: %w", err)
	} else if _, err = r.cli.VolumeRemove(ctx, volumeName, client.VolumeRemoveOptions{Force: true}); cerrdefs.IsNotFound(err) {
		err = nil
	} else if err != nil {
		err = fmt.Errorf("remove sandbox volume: %w", err)
	}
	if err != nil && r.log != nil {
		r.log.Warn("remove sandbox volume failed", "volume", volumeName, "err", err)
	}
	return err
}

// ensureSandboxVolume ensures the named Docker/Podman volume for a persistent sandbox exists
// and, on Linux hosts with a real volume mountpoint, backs it with a sparse ext4 loopback
// filesystem sized strictly to diskMB so a tenant can never exceed its requested volume capacity.
func (r *Runtime) ensureSandboxVolume(ctx context.Context, volumeName, orgID, sandboxID string, diskMB int) error {
	if volumeName == "" {
		return invalid("volume_name is required for storage_mode=volume")
	}
	if !sandboxVolumeNameRE.MatchString(volumeName) {
		return invalid("invalid sandbox volume_name %q", volumeName)
	}
	if diskMB <= 0 {
		diskMB = 2048
	}
	if diskMB < core.MinSandboxDiskMB {
		diskMB = core.MinSandboxDiskMB
	}
	if diskMB > core.MaxSandboxVolumeDiskMBLimit {
		diskMB = core.MaxSandboxVolumeDiskMBLimit
	}

	var mp string
	existing, err := r.cli.VolumeInspect(ctx, volumeName, client.VolumeInspectOptions{})
	if err == nil {
		// Fail closed if an existing volume does not belong to this exact (orgID, sandboxID) (B10).
		if existing.Volume.Labels[LabelOrg] != orgID || existing.Volume.Labels[LabelSandbox] != sandboxID {
			return invalid("sandbox volume %q does not belong to this sandbox", volumeName)
		}
		mp = strings.TrimSpace(existing.Volume.Mountpoint)
	} else if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect sandbox volume %s: %w", volumeName, err)
	} else {
		labels := map[string]string{
			LabelSandbox: sandboxID,
			LabelOrg:     orgID,
		}
		for k, v := range r.extra {
			labels[k] = v
		}
		volRes, cErr := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name:   volumeName,
			Labels: labels,
		})
		if cErr != nil && !cerrdefs.IsAlreadyExists(cErr) {
			return fmt.Errorf("create sandbox volume %s: %w", volumeName, cErr)
		}
		mp = strings.TrimSpace(volRes.Volume.Mountpoint)
		if mp == "" {
			if ins, iErr := r.cli.VolumeInspect(ctx, volumeName, client.VolumeInspectOptions{}); iErr == nil {
				mp = strings.TrimSpace(ins.Volume.Mountpoint)
			}
		}
	}

	if mp == "" {
		return nil
	}
	st, sErr := os.Stat(mp)
	if sErr != nil || !st.IsDir() {
		return nil
	}
	if runtime.GOOS == "linux" {
		if err := r.ensureLoopQuotaMount(ctx, volumeName, mp, diskMB); err != nil {
			return err
		}
	} else {
		if cErr := os.Chown(mp, 1000, 1000); cErr != nil && r.log != nil {
			r.log.Warn("chown sandbox volume failed", "volume", volumeName, "mountpoint", mp, "err", cErr)
		}
		_ = os.Chmod(mp, 0o755)
	}
	return nil
}

func findHostTool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", fmt.Errorf("required host tool %q not found", name)
}

func unescapeMountInfoPath(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] >= '0' && s[i+1] <= '7' && s[i+2] >= '0' && s[i+2] <= '7' && s[i+3] >= '0' && s[i+3] <= '7' {
			v := (s[i+1]-'0')*64 + (s[i+2]-'0')*8 + (s[i+3] - '0')
			b.WriteByte(v)
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// inPrivateMountNS reports whether this process runs in a different Linux mount namespace than
// PID 1 (for example under systemd PrivateTmp=yes). Mounts created inside a private mount
// namespace do not propagate back to PID 1 / dockerd / podman.
func inPrivateMountNS() bool {
	selfNS, err1 := os.Readlink("/proc/self/ns/mnt")
	initNS, err2 := os.Readlink("/proc/1/ns/mnt")
	return err1 == nil && err2 == nil && selfNS != "" && initNS != "" && selfNS != initNS
}

func isMountPointIn(mountInfoPath, mp string) bool {
	target := filepath.Clean(mp)
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 5 && filepath.Clean(unescapeMountInfoPath(fields[4])) == target {
			return true
		}
	}
	return false
}

func isHostMountPoint(mp string) bool {
	if inPrivateMountNS() {
		return isMountPointIn("/proc/1/mountinfo", mp)
	}
	return isMountPointIn("/proc/self/mountinfo", mp)
}

func buildHostMountArgs(privateNS bool, nsenterPath, toolPath string, args ...string) (string, []string) {
	if privateNS {
		argv := make([]string, 0, len(args)+3)
		argv = append(argv, "--mount=/proc/1/ns/mnt", "--", toolPath)
		argv = append(argv, args...)
		return nsenterPath, argv
	}
	return toolPath, args
}

func hostMountCmd(ctx context.Context, tool string, args ...string) (*exec.Cmd, error) {
	toolPath, err := findHostTool(tool)
	if err != nil {
		return nil, err
	}
	if inPrivateMountNS() {
		nsenterPath, err := findHostTool("nsenter")
		if err != nil {
			return nil, fmt.Errorf("agent runs in a private mount namespace and %w", err)
		}
		bin, argv := buildHostMountArgs(true, nsenterPath, toolPath, args...)
		return exec.CommandContext(ctx, bin, argv...), nil
	}
	bin, argv := buildHostMountArgs(false, "", toolPath, args...)
	return exec.CommandContext(ctx, bin, argv...), nil
}

func (r *Runtime) ensureLoopQuotaMount(ctx context.Context, volumeName, mp string, diskMB int) error {
	if isHostMountPoint(mp) {
		return nil
	}
	baseDir := r.volumeBaseDir()
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return fmt.Errorf("prepare sandbox volume dir: %w", err)
	}
	imgPath := filepath.Join(baseDir, volumeName+".img")
	createdImage := false
	if _, err := os.Stat(imgPath); errors.Is(err, os.ErrNotExist) {
		mkfsPath, err := findHostTool("mkfs.ext4")
		if err != nil {
			return fmt.Errorf("enforce volume quota for %s: %w", volumeName, err)
		}
		var randBuf [6]byte
		_, _ = rand.Read(randBuf[:])
		tmpImg := imgPath + ".tmp." + hex.EncodeToString(randBuf[:])
		f, err := os.OpenFile(tmpImg, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return fmt.Errorf("create sandbox volume image %s: %w", volumeName, err)
		}
		if err := f.Truncate(int64(diskMB) << 20); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpImg)
			return fmt.Errorf("size sandbox volume image %s (%d MiB): %w", volumeName, diskMB, err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmpImg)
			return fmt.Errorf("close sandbox volume image %s: %w", volumeName, err)
		}
		cmd := exec.CommandContext(ctx, mkfsPath, "-q", "-F", "-m", "0", "-E", "lazy_itable_init=1,lazy_journal_init=1,root_owner=1000:1000", "--", tmpImg)
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.Remove(tmpImg)
			return fmt.Errorf("format sandbox volume image %s: %w (%s)", volumeName, err, strings.TrimSpace(string(out)))
		}
		if err := os.Rename(tmpImg, imgPath); err != nil {
			_ = os.Remove(tmpImg)
			return fmt.Errorf("finalize sandbox volume image %s: %w", volumeName, err)
		}
		createdImage = true
	} else if err != nil {
		return fmt.Errorf("stat sandbox volume image %s: %w", volumeName, err)
	}

	cmd, err := hostMountCmd(ctx, "mount", "-t", "ext4", "-o", "loop,nodev,nosuid", "--", imgPath, mp)
	if err != nil {
		if createdImage {
			_ = os.Remove(imgPath)
		}
		return fmt.Errorf("mount sandbox volume %s: %w", volumeName, err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		if createdImage {
			_ = os.Remove(imgPath)
		}
		return fmt.Errorf("mount sandbox quota volume %s: %w (%s)", volumeName, err, strings.TrimSpace(string(out)))
	}
	// mkfs.ext4 already sets root_owner=1000:1000 (0755); also normalize permissions and clear
	// lost+found when the host mount is visible in our own mount namespace (standard shared /).
	if isMountPointIn("/proc/self/mountinfo", mp) {
		if err := os.Chown(mp, 1000, 1000); err != nil && r.log != nil {
			r.log.Warn("chown mounted sandbox volume failed", "volume", volumeName, "mountpoint", mp, "err", err)
		}
		_ = os.Chmod(mp, 0o755)
		if createdImage {
			// Remove empty root-owned lost+found so /home/user starts clean for the user.
			_ = os.Remove(filepath.Join(mp, "lost+found"))
		}
	}
	return nil
}

func (r *Runtime) unmountSandboxVolume(ctx context.Context, volumeName string, allowLazy bool) {
	if runtime.GOOS != "linux" || volumeName == "" || !sandboxVolumeNameRE.MatchString(volumeName) {
		return
	}
	ins, err := r.cli.VolumeInspect(ctx, volumeName, client.VolumeInspectOptions{})
	if err != nil {
		return
	}
	mp := strings.TrimSpace(ins.Volume.Mountpoint)
	if mp == "" || !isHostMountPoint(mp) {
		return
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	cmd, err := hostMountCmd(uctx, "umount", "--", mp)
	if err != nil {
		return
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		if allowLazy {
			lcmd, lerr := hostMountCmd(uctx, "umount", "-l", "--", mp)
			if lerr != nil {
				return
			}
			if lout, lerr := lcmd.CombinedOutput(); lerr != nil && r.log != nil {
				r.log.Warn("lazy unmount sandbox volume failed", "volume", volumeName, "mountpoint", mp, "err", lerr, "out", strings.TrimSpace(string(lout)))
			}
			return
		}
		if r.log != nil {
			r.log.Warn("unmount sandbox volume failed", "volume", volumeName, "mountpoint", mp, "err", err, "out", strings.TrimSpace(string(out)))
		}
	}
}
