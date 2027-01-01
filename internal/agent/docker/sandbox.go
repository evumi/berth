package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Sandbox container labels, names, user, and keepalive command.
// Sandbox containers carry berth.sandbox (never berth.instance, berth.job, or berth.system)
// so instance/job/system operations never see them.
const (
	LabelSandbox           = "berth.sandbox"
	LabelSandboxDeadline   = "berth.sandbox.deadline"
	LabelSandboxWarm       = "berth.sandbox.warm"
	LabelSandboxNetwork    = "berth.sandbox.network"
	LabelSandboxEgress     = "berth.sandbox.egress"
	LabelSandboxRuntime    = "berth.sandbox.runtime"
	LabelSandboxStorage    = "berth.sandbox.storage"
	LabelSandboxWorkspace  = "berth.sandbox.workspace"
	LabelSandboxVolume     = "berth.sandbox.volume"
	LabelSandboxPersistent = "berth.sandbox.persistent"
	LabelSandboxCPU        = "berth.sandbox.cpu"
	LabelSandboxMem        = "berth.sandbox.mem"
	LabelSandboxDisk       = "berth.sandbox.disk"
	LabelSandboxPids       = "berth.sandbox.pids"

	SandboxNamePrefix        = "berth-sbx-"
	SandboxWarmNamePrefix    = "berth-sbx-warm-"
	sandboxClaimedNamePrefix = "berth-sbx-c-"

	SandboxUser    = "1000:1000"
	SandboxHomeDir = "/home/user"

	sandboxExecChunkBytes  = 32 << 10
	sandboxMaxListEntries  = 1000
	sandboxMaxWarmPerImage = 16
	sandboxStopWait        = 5
	sandboxMaxArgv         = 128
	sandboxMaxArgLen       = 64 << 10
	sandboxMaxCmdLen       = 256 << 10
	sandboxExecIDEnv       = "_BERTH_EXEC_ID"
)

// sandboxMaxListBytes caps output captured from find/ls during SandboxFileOp("list").
// Package var so unit tests can exercise truncation cleanly.
var sandboxMaxListBytes int64 = 2 << 20

// SandboxKeepaliveCmd is the fixed constant entrypoint/command for sandbox containers
// (zero user input). It traps SIGTERM/SIGINT so container teardown is instant.
var SandboxKeepaliveCmd = []string{"/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 60 & wait $!; done"}

// sandboxKillTaggedScript is a fixed constant in-container POSIX script (never run on the host,
// zero string interpolation; exec tag passed strictly as positional $1 after --) that terminates
// processes carrying _BERTH_EXEC_ID=$1 and their direct/group descendants inside gVisor (runsc)
// where host-side PID killing cannot see sentry-internal PIDs.
const sandboxKillTaggedScript = `tag="_BERTH_EXEC_ID=$1"
self="$$"
pids=""
for f in /proc/[0-9]*/environ; do
  p="${f#/proc/}"
  p="${p%/environ}"
  [ "$p" = "1" ] || [ "$p" = "$self" ] && continue
  if grep -aFq "$tag" "$f" 2>/dev/null; then
    pids="$pids $p"
  fi
done
if [ -n "$pids" ]; then
  extra=""
  for f in /proc/[0-9]*/stat; do
    p="${f#/proc/}"
    p="${p%/stat}"
    [ "$p" = "1" ] || [ "$p" = "$self" ] && continue
    rest=$(sed 's/.*) //' "$f" 2>/dev/null) || continue
    set -- $rest
    ppid="$2"
    pgrp="$3"
    for m in $pids; do
      if [ "$ppid" = "$m" ] || [ "$pgrp" = "$m" ]; then
        extra="$extra $p"
        break
      fi
    done
  done
  kill -9 $pids $extra 2>/dev/null
fi
exit 0`

// Sandbox errors mapped to structured codes by the agent dispatcher.
var (
	ErrSandboxNotFound = errors.New("sandbox container not found or not running")
	// ErrSandboxVolumeLeft is returned once the container is gone, so its network state must be released.
	ErrSandboxVolumeLeft     = errors.New("the sandbox was removed but its volume was not")
	ErrSandboxIsolated       = errors.New("isolated sandbox has no network interface")
	ErrSandboxUtilityMissing = errors.New("image lacks required shell/file utilities")
)

// SandboxProxyConfig injects allowlist egress proxy settings and secret-less upstream base URLs
// into a sandbox container. Real upstream secrets stay on the host agent and never enter the container.
type SandboxProxyConfig struct {
	URL         string
	Username    string
	Password    string
	GatewayHost string
	UpstreamEnv map[string]string
}

// SandboxCreateHooks lets the agent coordinate firewall enforcement and rollback around container
// startup and snapshot restore while CreateSandbox holds its per-sandbox lock.
type SandboxCreateHooks struct {
	// BeforeSnapshot runs after the container is started (with its bridge IPs) and strictly
	// BEFORE any workspace snapshot is downloaded or extracted.
	BeforeSnapshot func(ctx context.Context, containerID string, ips []netip.Addr) error
	// OnRollback runs ONLY AFTER a newly created container has been confirmed removed during
	// rollback, preserving fail-closed firewall and proxy teardown order.
	OnRollback func(ctx context.Context)
}

type warmClaim struct {
	containerID  string
	orgID        string
	deadlineUnix int64
}

type cachedSandboxInfo struct {
	containerID string
	orgID       string
	workspaceRO bool
}

func (r *Runtime) cacheSandboxInfo(sandboxID, containerID, orgID string, wsRO bool) {
	if sandboxID == "" || containerID == "" || orgID == "" {
		return
	}
	r.sbxCacheMu.Lock()
	if r.sbxCache == nil {
		r.sbxCache = map[string]cachedSandboxInfo{}
	}
	r.sbxCache[sandboxID] = cachedSandboxInfo{
		containerID: containerID,
		orgID:       orgID,
		workspaceRO: wsRO,
	}
	r.sbxCacheMu.Unlock()
}

func (r *Runtime) forgetSandboxCache(sandboxID string) {
	if sandboxID == "" {
		return
	}
	r.sbxCacheMu.Lock()
	delete(r.sbxCache, sandboxID)
	r.sbxCacheMu.Unlock()
}

var warmReplenishDebounce = 250 * time.Millisecond

var sandboxIDRE = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// sandboxOverwrittenEnv reports whether sandboxCreateOptionsForAt overwrites key k with a fixed
// agent-owned non-secret value (HOME/TMPDIR in all modes; NO_PROXY/no_proxy only in allowlist mode).
func sandboxOverwrittenEnv(k, netMode string) bool {
	switch k {
	case "HOME", "TMPDIR":
		return true
	case "NO_PROXY", "no_proxy":
		return netMode == string(core.SandboxNetworkAllowlist)
	}
	return false
}

// SandboxContainerName is the container name of a dedicated sandbox.
func SandboxContainerName(sandboxID string) string { return SandboxNamePrefix + sandboxID }

// claimedWarmName durably encodes (orgID, sandboxID, deadlineUnix) in a claimed warm
// container's name so restarts preserve ownership and hard deadlines despite immutable labels.
func claimedWarmName(orgID, sandboxID string, deadlineUnix int64) string {
	return fmt.Sprintf("%s%s-%s-%d", sandboxClaimedNamePrefix, orgID, sandboxID, deadlineUnix)
}

func parseClaimedWarmName(name string) (orgID, sandboxID string, deadlineUnix int64, ok bool) {
	name = strings.TrimPrefix(name, "/")
	if !strings.HasPrefix(name, sandboxClaimedNamePrefix) {
		return "", "", 0, false
	}
	parts := strings.Split(strings.TrimPrefix(name, sandboxClaimedNamePrefix), "-")
	if len(parts) != 3 {
		return "", "", 0, false
	}
	if !sandboxIDRE.MatchString(parts[0]) || !sandboxIDRE.MatchString(parts[1]) {
		return "", "", 0, false
	}
	dl, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || dl <= 0 {
		return "", "", 0, false
	}
	return parts[0], parts[1], dl, true
}

func (r *Runtime) nowTime() time.Time {
	if r.sbxNow != nil {
		return r.sbxNow()
	}
	return time.Now()
}

// SetSnapshotDial updates the netguard policy used for sandbox snapshot S3 transfers.
func (r *Runtime) SetSnapshotDial(pol netguard.Policy) {
	r.snapshotDial = pol
}

func sandboxDefaultsAndValidate(req *agentpb.CreateSandbox, now time.Time, proxyOpts *SandboxProxyConfig) (cpuMilli, memMB, diskMB, pids int, netMode string, err error) {
	if !sandboxIDRE.MatchString(req.GetSandboxId()) {
		return 0, 0, 0, 0, "", invalid("sandbox_id must match [a-z0-9_]{1,64}")
	}
	if !sandboxIDRE.MatchString(req.GetOrgId()) {
		return 0, 0, 0, 0, "", invalid("org_id must match [a-z0-9_]{1,64}")
	}
	if err := checkImageRef(req.GetImage()); err != nil {
		return 0, 0, 0, 0, "", err
	}
	if err := validateStartup(req.GetStartup()); err != nil {
		return 0, 0, 0, 0, "", err
	}
	cpuMilli = int(req.GetCpuMilli())
	if cpuMilli == 0 {
		cpuMilli = core.DefaultSandboxCPUMilli
	}
	if cpuMilli < core.MinSandboxCPUMilli || cpuMilli > core.MaxSandboxCPUMilliLimit {
		return 0, 0, 0, 0, "", invalid("cpu_milli %d out of range [%d,%d]", cpuMilli, core.MinSandboxCPUMilli, core.MaxSandboxCPUMilliLimit)
	}
	memMB = int(req.GetMemoryMb())
	if memMB == 0 {
		memMB = core.DefaultSandboxMemoryMB
	}
	if memMB < core.MinSandboxMemoryMB || memMB > core.MaxSandboxMemoryMBLimit {
		return 0, 0, 0, 0, "", invalid("memory_mb %d out of range [%d,%d]", memMB, core.MinSandboxMemoryMB, core.MaxSandboxMemoryMBLimit)
	}
	storageMode := req.GetStorageMode()
	if storageMode == "" {
		storageMode = string(core.SandboxStorageTmpfs)
	}
	if !core.ValidSandboxStorageMode(core.SandboxStorageMode(storageMode)) {
		return 0, 0, 0, 0, "", invalid("unsupported storage_mode %q", storageMode)
	}
	wsMode := req.GetWorkspaceMode()
	if wsMode == "" {
		wsMode = string(core.SandboxWorkspaceWrite)
	}
	if !core.ValidSandboxWorkspaceMode(core.SandboxWorkspaceMode(wsMode)) {
		return 0, 0, 0, 0, "", invalid("unsupported workspace_mode %q", wsMode)
	}
	diskMB = int(req.GetDiskMb())
	if storageMode == string(core.SandboxStorageVolume) {
		if diskMB == 0 {
			diskMB = 2048
		}
		if diskMB < core.MinSandboxVolumeDiskMB || diskMB > core.MaxSandboxVolumeDiskMBLimit {
			return 0, 0, 0, 0, "", invalid("volume disk_mb %d out of range [%d,%d]", diskMB, core.MinSandboxVolumeDiskMB, core.MaxSandboxVolumeDiskMBLimit)
		}
		if req.GetVolumeName() == "" || !strings.HasPrefix(req.GetVolumeName(), "berth-sbx-") {
			return 0, 0, 0, 0, "", invalid("volume_name with prefix berth-sbx- is required for storage_mode=volume")
		}
	} else {
		if diskMB == 0 {
			diskMB = min(core.DefaultSandboxDiskMB, core.MaxSandboxTmpfsDiskMB(memMB))
		}
		if diskMB < core.MinSandboxDiskMB || diskMB > core.MaxSandboxDiskMBLimit {
			return 0, 0, 0, 0, "", invalid("disk_mb %d out of range [%d,%d]", diskMB, core.MinSandboxDiskMB, core.MaxSandboxDiskMBLimit)
		}
		if diskMB > memMB {
			return 0, 0, 0, 0, "", invalid("tmpfs disk_mb %d exceeds memory_mb %d", diskMB, memMB)
		}
	}
	pids = int(req.GetPidsLimit())
	if pids == 0 {
		pids = core.DefaultSandboxPids
	}
	if pids < core.MinSandboxPids || pids > core.MaxSandboxPids {
		return 0, 0, 0, 0, "", invalid("pids_limit %d out of range [%d,%d]", pids, core.MinSandboxPids, core.MaxSandboxPids)
	}
	netMode = req.GetNetworkMode()
	if netMode == "" {
		netMode = string(core.SandboxNetworkIsolated)
	}
	if !core.ValidSandboxNetworkMode(core.SandboxNetworkMode(netMode)) {
		return 0, 0, 0, 0, "", invalid("unsupported network_mode %q", netMode)
	}
	if netMode == string(core.SandboxNetworkAllowlist) && (proxyOpts == nil || proxyOpts.URL == "") {
		return 0, 0, 0, 0, "", invalid("allowlist network_mode requires egress proxy configuration")
	}
	for k := range req.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return 0, 0, 0, 0, "", invalid("env key %q", k)
		}
	}
	dl := req.GetHardDeadlineUnix()
	if !req.GetPersistent() {
		if dl <= 0 {
			return 0, 0, 0, 0, "", invalid("hard_deadline_unix is required")
		}
		if dl <= now.Unix() {
			return 0, 0, 0, 0, "", invalid("hard_deadline_unix is already in the past")
		}
		maxDL := now.Add(core.MaxSandboxHardLifetime + 5*time.Minute).Unix()
		if dl > maxDL {
			return 0, 0, 0, 0, "", invalid("hard_deadline_unix exceeds 24h hard lifetime")
		}
	} else if dl > 0 && dl <= now.Unix() {
		return 0, 0, 0, 0, "", invalid("hard_deadline_unix is already in the past")
	}
	return cpuMilli, memMB, diskMB, pids, netMode, nil
}

func sandboxRedactEnvKeys(env map[string]string, netMode string, forceKeys []string) []string {
	keys := make([]string, 0, len(env)+len(forceKeys))
	seen := map[string]bool{}
	for _, k := range forceKeys {
		if k != "" && !strings.Contains(k, ",") && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k, v := range env {
		if seen[k] || sandboxOverwrittenEnv(k, netMode) || core.PublicLogVariable(k, v) || strings.Contains(k, ",") {
			continue
		}
		seen[k] = true
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateSandboxImageLabels rejects OCI images carrying reserved berth.* labels before
// ContainerCreate (Docker and Podman merge image labels onto containers). Only exact berth.org
// is permitted on fresh org-scoped sandboxes after imageOrgAllowed confirms org ownership.
func validateSandboxImageLabels(image string, imgLabels map[string]string, allowOrg bool) error {
	for k := range imgLabels {
		if !strings.HasPrefix(strings.ToLower(k), "berth.") {
			continue
		}
		if allowOrg && k == LabelOrg {
			continue
		}
		return invalid("sandbox image %s carries reserved label %q", image, k)
	}
	return nil
}

// verifySandboxContainerLabels checks post-create container labels as defense-in-depth so no
// unauthorized berth.* label from an OCI image can leak onto a sandbox container.
func verifySandboxContainerLabels(ins container.InspectResponse, expected map[string]string) error {
	if ins.Config == nil {
		return invalid("sandbox container inspect missing config")
	}
	for k, v := range ins.Config.Labels {
		if !strings.HasPrefix(strings.ToLower(k), "berth.") {
			continue
		}
		if want, ok := expected[k]; !ok || want != v {
			return invalid("sandbox container inherited unauthorized reserved label %q", k)
		}
	}
	return nil
}

// SandboxAllowlistContainer describes a surviving allowlist sandbox discovered at agent startup.
type SandboxAllowlistContainer struct {
	SandboxID string
	IPs       []netip.Addr // all IPv4 and IPv6 addresses on sandbox bridges
	Network   string
	Bridge    string
	Domains   []string
}

// sandboxCreateOptions translates CreateSandbox into hardened Docker create options.
// Pure function so all security invariants are unit-tested without a container engine.
func sandboxCreateOptions(req *agentpb.CreateSandbox, runtime string, proxyOpts *SandboxProxyConfig) (client.ContainerCreateOptions, error) {
	return sandboxCreateOptionsAt(req, runtime, proxyOpts, time.Now())
}

func sandboxCreateOptionsAt(req *agentpb.CreateSandbox, runtime string, proxyOpts *SandboxProxyConfig, now time.Time) (client.ContainerCreateOptions, error) {
	return sandboxCreateOptionsForAt(req, runtime, SandboxNetworkName, proxyOpts, now)
}

func sandboxCreateOptionsForAt(req *agentpb.CreateSandbox, runtime, networkName string, proxyOpts *SandboxProxyConfig, now time.Time) (client.ContainerCreateOptions, error) {
	cpuMilli, memMB, diskMB, pids, netMode, err := sandboxDefaultsAndValidate(req, now, proxyOpts)
	if err != nil {
		return client.ContainerCreateOptions{}, err
	}

	envMap := map[string]string{
		"HOME":   SandboxHomeDir,
		"TMPDIR": "/tmp",
	}
	for k, v := range req.GetEnv() {
		envMap[k] = v
	}
	// Always force HOME and TMPDIR to the bounded tmpfs sandbox directories (H6).
	envMap["HOME"] = SandboxHomeDir
	envMap["TMPDIR"] = "/tmp"
	var forceRedact []string
	if netMode == string(core.SandboxNetworkAllowlist) && proxyOpts != nil {
		envMap["HTTP_PROXY"] = proxyOpts.URL
		envMap["HTTPS_PROXY"] = proxyOpts.URL
		envMap["http_proxy"] = proxyOpts.URL
		envMap["https_proxy"] = proxyOpts.URL
		noProxy := "localhost,127.0.0.1,::1"
		if proxyOpts.GatewayHost != "" {
			noProxy += "," + proxyOpts.GatewayHost
		}
		envMap["NO_PROXY"] = noProxy
		envMap["no_proxy"] = noProxy
		forceRedact = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"}
		for k, v := range proxyOpts.UpstreamEnv {
			if envKeyRE.MatchString(k) && !sandboxOverwrittenEnv(k, netMode) {
				envMap[k] = v
				if strings.HasPrefix(v, "berth-proxy-") {
					forceRedact = append(forceRedact, k)
				}
			}
		}
	}

	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)

	storageMode := req.GetStorageMode()
	if storageMode == "" {
		storageMode = string(core.SandboxStorageTmpfs)
	}
	wsMode := req.GetWorkspaceMode()
	if wsMode == "" {
		wsMode = string(core.SandboxWorkspaceWrite)
	}
	labels := map[string]string{
		LabelManaged:          "1",
		LabelSandbox:          req.GetSandboxId(),
		LabelOrg:              req.GetOrgId(),
		LabelSandboxDeadline:  strconv.FormatInt(req.GetHardDeadlineUnix(), 10),
		LabelImageRef:         req.GetImage(),
		LabelSandboxNetwork:   netMode,
		LabelSandboxStorage:   storageMode,
		LabelSandboxWorkspace: wsMode,
	}
	if req.GetVolumeName() != "" {
		labels[LabelSandboxVolume] = req.GetVolumeName()
	}
	if req.GetPersistent() {
		labels[LabelSandboxPersistent] = "1"
	}
	if netMode == string(core.SandboxNetworkAllowlist) {
		if domains := core.NormalizeEgressAllowlist(req.GetEgressAllowlist()); len(domains) > 0 {
			labels[LabelSandboxEgress] = strings.Join(domains, ",")
		}
	}
	if keys := sandboxRedactEnvKeys(req.GetEnv(), netMode, forceRedact); len(keys) > 0 {
		labels[LabelRedactEnv] = strings.Join(keys, ",")
	}

	stopTimeout := sandboxStopWait
	cfg := &container.Config{
		Image:       req.GetImage(),
		User:        SandboxUser,
		WorkingDir:  SandboxHomeDir,
		Entrypoint:  append([]string(nil), SandboxKeepaliveCmd...),
		Env:         env,
		Labels:      labels,
		StopTimeout: &stopTimeout,
		// Explicitly disable any HEALTHCHECK baked into custom OCI images so attacker code
		// cannot execute inside the container outside SandboxExec or before firewall setup.
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}

	pids64 := int64(pids)
	memBytes := int64(memMB) << 20
	tmpMB := min(256, max(32, diskMB/2))
	wsReadOnly := wsMode == string(core.SandboxWorkspaceReadOnly) && req.GetSnapshotKey() == ""
	tmpfsMap := map[string]string{
		"/tmp": fmt.Sprintf("rw,size=%dm,mode=1777,nodev,nosuid,exec", tmpMB),
	}
	var mounts []mount.Mount
	if storageMode == string(core.SandboxStorageVolume) {
		// Named Docker/Podman volume (never a host bind mount: AGENTS.md Rule 6).
		// NoCopy prevents Docker from copying up a root:root /home/user directory over our
		// freshly chowned UID 1000:1000 volume root on first start.
		mounts = append(mounts, mount.Mount{
			Type:          mount.TypeVolume,
			Source:        req.GetVolumeName(),
			Target:        SandboxHomeDir,
			ReadOnly:      wsReadOnly,
			VolumeOptions: &mount.VolumeOptions{NoCopy: true},
		})
	} else {
		// Bounded tmpfs owned by UID 1000:1000.
		tmpfsMap[SandboxHomeDir] = sandboxHomeTmpfsOptsRO(diskMB, false, wsReadOnly)
	}
	host := &container.HostConfig{
		LogConfig:      logConfig(1 << 20),
		RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyDisabled},
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		Privileged:     false,
		ReadonlyRootfs: req.GetReadonlyRootfs(),
		Runtime:        runtime,
		Tmpfs:          tmpfsMap,
		Mounts:         mounts,
		OomScoreAdj:    core.OOMScoreDisposable,
		Resources: container.Resources{
			NanoCPUs:   int64(cpuMilli) * 1_000_000,
			Memory:     memBytes,
			MemorySwap: memBytes, // disable swap
			PidsLimit:  &pids64,
		},
	}

	if networkName == "" {
		networkName = SandboxNetworkName
	}
	switch core.SandboxNetworkMode(netMode) {
	case core.SandboxNetworkIsolated:
		host.NetworkMode = container.NetworkMode("none")
	case core.SandboxNetworkInternet:
		host.NetworkMode = container.NetworkMode(networkName)
	case core.SandboxNetworkAllowlist:
		host.NetworkMode = container.NetworkMode(networkName)
		// Point container DNS to loopback so Docker's embedded 127.0.0.11 cannot bypass
		// BERTH-SBX-FWD for DNS tunneling; the host allowlist proxy resolves domains on the host (H1).
		host.DNS = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	}

	return client.ContainerCreateOptions{
		Name:       SandboxContainerName(req.GetSandboxId()),
		Config:     cfg,
		HostConfig: host,
	}, nil
}

func sandboxHomeTmpfsOpts(diskMB int, podman bool) string {
	return sandboxHomeTmpfsOptsRO(diskMB, podman, false)
}

func sandboxHomeTmpfsOptsRO(diskMB int, podman, readOnly bool) string {
	rw := "rw"
	if readOnly {
		rw = "ro"
	}
	if podman {
		// Podman's Docker-compat API rejects Linux tmpfs uid=/gid= mount options; its native "U"
		// option chowns the mounted tmpfs root to the container's User (1000:1000) while keeping 0755.
		// Explicit "exec" overrides Docker/Podman's default noexec on tmpfs so user scripts & builds run.
		return fmt.Sprintf("%s,size=%dm,mode=0755,U,nodev,nosuid,exec", rw, diskMB)
	}
	return fmt.Sprintf("%s,size=%dm,uid=1000,gid=1000,mode=0755,nodev,nosuid,exec", rw, diskMB)
}

func (r *Runtime) engineSandboxTmpfs(hc *container.HostConfig, diskMB int) {
	r.engineSandboxTmpfsRO(hc, diskMB, false)
}

func (r *Runtime) engineSandboxTmpfsRO(hc *container.HostConfig, diskMB int, readOnly bool) {
	if hc == nil || hc.Tmpfs == nil {
		return
	}
	if _, hasHome := hc.Tmpfs[SandboxHomeDir]; !hasHome {
		return
	}
	hc.Tmpfs[SandboxHomeDir] = sandboxHomeTmpfsOptsRO(diskMB, r.engine.EngineKind() == engine.Podman, readOnly)
}

// EnsureSandboxNetworkFor ensures the sandbox bridge network for sandboxID exists and returns
// (networkName, bridgeName, IPv4Gateway). On Docker, sandboxes share berth-sandbox (bsx-egress)
// with enable_icc=false; on Podman, netavark ignores enable_icc=false so every networked sandbox
// gets its own dedicated isolated bridge network berth-sbx-<id> (bsx-<8hex>) with IPv6 disabled (C2).
func (r *Runtime) EnsureSandboxNetworkFor(ctx context.Context, sandboxID string) (netName, bridgeName string, gw netip.Addr, err error) {
	if r.engine.EngineKind() != engine.Podman {
		gw, err := r.EnsureSandboxNetwork(ctx)
		if err != nil {
			return "", "", netip.Addr{}, err
		}
		return SandboxNetworkName, SandboxBridgeName, gw, nil
	}
	if !sandboxIDRE.MatchString(sandboxID) {
		return "", "", netip.Addr{}, invalid("sandbox_id must match [a-z0-9_]{1,64}")
	}
	netName = SandboxPerNetName(sandboxID)
	bridgeName = SandboxPerBridgeName(netName)
	unlock := r.locks.lock("net:" + netName)
	defer unlock()
	if gw, found, err := r.sandboxNetworkGatewayByName(ctx, netName); err != nil {
		return "", "", netip.Addr{}, err
	} else if found {
		if !gw.IsValid() {
			return "", "", netip.Addr{}, fmt.Errorf("podman sandbox network %s has no IPv4 gateway", netName)
		}
		return netName, bridgeName, gw, nil
	}
	labels := map[string]string{}
	maps.Copy(labels, r.extra)
	labels[LabelSandbox] = sandboxID
	disableIPv6 := false
	opts := map[string]string{
		BridgeNameOption: bridgeName,
		"isolate":        "true",
	}
	_, err = r.cli.NetworkCreate(ctx, netName, client.NetworkCreateOptions{
		Driver:     "bridge",
		Internal:   false,
		EnableIPv6: &disableIPv6,
		Labels:     labels,
		Options:    opts,
	})
	if err != nil && !cerrdefs.IsConflict(err) && !cerrdefs.IsAlreadyExists(err) {
		return "", "", netip.Addr{}, fmt.Errorf("create podman sandbox network %s: %w", netName, err)
	}
	gw, found, err := r.sandboxNetworkGatewayByName(ctx, netName)
	if err != nil {
		return "", "", netip.Addr{}, err
	}
	if !found || !gw.IsValid() {
		_, _ = r.cli.NetworkRemove(context.WithoutCancel(ctx), netName, client.NetworkRemoveOptions{})
		return "", "", netip.Addr{}, fmt.Errorf("podman sandbox network %s missing gateway after create", netName)
	}
	return netName, bridgeName, gw, nil
}

// removeSandboxNetwork removes a Podman per-sandbox bridge network after its container is gone.
func (r *Runtime) removeSandboxNetwork(ctx context.Context, sandboxID string) {
	if r.engine.EngineKind() != engine.Podman || !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	netName := SandboxPerNetName(sandboxID)
	unlock := r.locks.lock("net:" + netName)
	defer unlock()
	_, err := r.cli.NetworkRemove(ctx, netName, client.NetworkRemoveOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) && r.log != nil {
		r.log.Warn("remove podman sandbox network failed", "network", netName, "err", err)
	}
}

// ReapOrphanSandboxNetworks removes Podman per-sandbox berth-sbx-* networks left behind by
// crashed or externally deleted containers.
func (r *Runtime) ReapOrphanSandboxNetworks(ctx context.Context) int {
	if r.engine.EngineKind() != engine.Podman {
		return 0
	}
	nets, err := r.cli.NetworkList(ctx, client.NetworkListOptions{
		Filters: client.Filters{}.Add("driver", "bridge").Add("label", LabelSandbox),
	})
	if err != nil || len(nets.Items) == 0 {
		return 0
	}
	ctrs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandbox),
	})
	if err != nil {
		return 0
	}
	live := map[string]bool{}
	for _, c := range ctrs.Items {
		if id := c.Labels[LabelSandbox]; id != "" {
			live[id] = true
		}
	}
	removed := 0
	for _, n := range nets.Items {
		if n.Name == SandboxNetworkName || !strings.HasPrefix(n.Name, SandboxNamePrefix) {
			continue
		}
		sbxID := strings.TrimPrefix(n.Name, SandboxNamePrefix)
		if !sandboxIDRE.MatchString(sbxID) || live[sbxID] {
			continue
		}
		unlockSbx := r.locks.lock("sbx:" + sbxID)
		ins, ierr := r.cli.NetworkInspect(ctx, n.Name, client.NetworkInspectOptions{})
		if ierr == nil && len(ins.Network.Containers) == 0 {
			if _, rerr := r.cli.NetworkRemove(ctx, n.Name, client.NetworkRemoveOptions{}); rerr == nil {
				removed++
			}
		}
		unlockSbx()
	}
	return removed
}

// EnsureSandboxNetwork lazily creates the shared berth-sandbox bridge network (bsx-egress)
// with ICC disabled and IPv6 disabled and returns its IPv4 gateway address.
func (r *Runtime) EnsureSandboxNetwork(ctx context.Context) (netip.Addr, error) {
	unlock := r.locks.lock("net:" + SandboxNetworkName)
	defer unlock()
	if gw, found, err := r.sandboxNetworkGatewayByName(ctx, SandboxNetworkName); err != nil {
		return netip.Addr{}, err
	} else if found {
		return gw, nil
	}
	labels := map[string]string{}
	maps.Copy(labels, r.extra)
	// Intentionally carry berth.sandbox (not berth.managed) so configsrv and tenant eastwest
	// discovery never attach project listeners or BERTH-ISO-* rules to bsx-egress.
	labels[LabelSandbox] = "1"
	disableIPv6 := false
	opts := map[string]string{
		BridgeNameOption:                       SandboxBridgeName,
		"com.docker.network.bridge.enable_icc": "false",
	}
	if r.engine.EngineKind() == engine.Podman {
		opts["isolate"] = "true"
	}
	_, err := r.cli.NetworkCreate(ctx, SandboxNetworkName, client.NetworkCreateOptions{
		Driver:     "bridge",
		Internal:   false,
		EnableIPv6: &disableIPv6,
		Labels:     labels,
		Options:    opts,
	})
	if err != nil && !cerrdefs.IsConflict(err) && !cerrdefs.IsAlreadyExists(err) {
		return netip.Addr{}, fmt.Errorf("create sandbox network %s: %w", SandboxNetworkName, err)
	}
	gw, found, err := r.sandboxNetworkGatewayByName(ctx, SandboxNetworkName)
	if err != nil {
		return netip.Addr{}, err
	}
	if !found {
		return netip.Addr{}, fmt.Errorf("sandbox network %s missing after create", SandboxNetworkName)
	}
	return gw, nil
}

// SandboxNetworkGateway returns the IPv4 gateway of berth-sandbox if it exists.
func (r *Runtime) SandboxNetworkGateway(ctx context.Context) (netip.Addr, error) {
	gw, found, err := r.sandboxNetworkGatewayByName(ctx, SandboxNetworkName)
	if err != nil {
		return netip.Addr{}, err
	}
	if !found {
		return netip.Addr{}, fmt.Errorf("sandbox network %s does not exist", SandboxNetworkName)
	}
	return gw, nil
}

func (r *Runtime) sandboxNetworkGatewayByName(ctx context.Context, name string) (netip.Addr, bool, error) {
	n, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return netip.Addr{}, false, nil
	}
	if err != nil {
		return netip.Addr{}, false, fmt.Errorf("inspect sandbox network %s: %w", name, err)
	}
	if n.Network.Driver != "bridge" {
		return netip.Addr{}, false, fmt.Errorf("sandbox network %s exists with driver %s", name, n.Network.Driver)
	}
	for _, c := range n.Network.IPAM.Config {
		if c.Gateway.IsValid() && c.Gateway.Unmap().Is4() {
			return c.Gateway.Unmap(), true, nil
		}
		if c.Subnet.IsValid() && c.Subnet.Addr().Unmap().Is4() {
			return c.Subnet.Masked().Addr().Unmap().Next(), true, nil
		}
	}
	return netip.Addr{}, true, nil
}

// CreateSandbox creates and starts an isolated sandbox container, optionally claiming an
// uncontaminated warm pool container, invoking hooks.BeforeSnapshot (e.g. allowlist firewall),
// and restoring a workspace snapshot into /home/user.
func (r *Runtime) CreateSandbox(ctx context.Context, req *agentpb.CreateSandbox, proxyOpts *SandboxProxyConfig, hooks *SandboxCreateHooks) (*agentpb.CreateSandboxResult, error) {
	now := r.nowTime()
	cpuMilli, memMB, diskMB, pids, netMode, err := sandboxDefaultsAndValidate(req, now, proxyOpts)
	if err != nil {
		return nil, err
	}
	sandboxID := req.GetSandboxId()
	orgID := req.GetOrgId()

	unlock := r.locks.lock("sbx:" + sandboxID)
	defer unlock()
	if r.wasRemoved("sbx:" + sandboxID) {
		return nil, errors.New("this sandbox was destroyed; it cannot be created again")
	}

	if req.GetWorkspaceMode() == string(core.SandboxWorkspaceReadOnly) && req.GetSnapshotKey() != "" && req.GetStorageMode() != string(core.SandboxStorageVolume) {
		return nil, invalid("workspace_mode=read-only with snapshot restore requires storage_mode=volume")
	}

	if existing, found, err := r.findSandboxContainer(ctx, sandboxID, orgID); err != nil {
		return nil, err
	} else if found {
		if existing.State != nil && existing.State.Running {
			// M1: ensure redaction set is hydrated on idempotent CreateSandbox too (e.g. after restart).
			r.ensureSandboxRedact(sandboxID, existing, req.GetRedact(), proxyOpts)
			if hooks != nil && hooks.BeforeSnapshot != nil {
				if err := hooks.BeforeSnapshot(ctx, existing.ID, sandboxEndpointsIPs(existing)); err != nil {
					return nil, err
				}
			}
			if err := r.ensureSandboxStartup(sandboxID, orgID, existing.ID, req.GetStartup()); err != nil {
				return nil, err
			}
			return &agentpb.CreateSandboxResult{ContainerId: existing.ID}, nil
		}
		return nil, errors.New("sandbox container already exists and is not running")
	}

	runtime := ""
	if req.GetUseRunsc() {
		ok, err := r.hasRunsc(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("runsc requested but the gVisor runtime is not registered with the container engine")
		}
		runtime = RuntimeGVisor
	}

	var containerID string
	var ips []netip.Addr
	claimedWarm := false
	createdNet := false
	networkName := SandboxNetworkName
	if canClaimWarm(req, cpuMilli, memMB, diskMB, pids, netMode) {
		if id, ok := r.claimWarmContainer(ctx, req, runtime); ok {
			containerID, claimedWarm = id, true
		}
	}

	if !claimedWarm {
		if netMode == string(core.SandboxNetworkInternet) || netMode == string(core.SandboxNetworkAllowlist) {
			netName, _, _, err := r.EnsureSandboxNetworkFor(ctx, sandboxID)
			if err != nil {
				return nil, err
			}
			networkName = netName
			createdNet = r.engine.EngineKind() == engine.Podman
		}
		ins, err := r.createFreshSandbox(ctx, req, runtime, networkName, proxyOpts, now)
		if err != nil {
			if createdNet {
				r.removeSandboxNetwork(context.WithoutCancel(ctx), sandboxID)
			}
			return nil, err
		}
		containerID = ins.ID
		ips = sandboxEndpointsIPs(ins)
	}

	cleanup := func() {
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer rcancel()
		_, rmErr := r.cli.ContainerRemove(rctx, containerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		removed := rmErr == nil || cerrdefs.IsNotFound(rmErr)
		if createdNet && removed {
			r.removeSandboxNetwork(rctx, sandboxID)
		}
		if removed {
			r.forgetSandboxState(sandboxID, containerID)
			if hooks != nil && hooks.OnRollback != nil {
				hooks.OnRollback(rctx)
			}
		}
	}

	// Keep extra redaction values (explicit redact list + allowlist proxy URL/credentials/Basic-auth
	// + all user-supplied non-overwritten, non-public env vars) in memory (M1, Hard Rule 5).
	var redactVals []string
	redactVals = append(redactVals, req.GetRedact()...)
	redactVals = append(redactVals, sandboxProxySecrets(proxyOpts)...)
	for k, v := range req.GetEnv() {
		if sandboxOverwrittenEnv(k, netMode) || core.PublicLogVariable(k, v) || v == "" {
			continue
		}
		if netMode == string(core.SandboxNetworkAllowlist) && isProxyEnvKey(k) {
			continue
		}
		if isProxyEnvKey(k) {
			redactVals = append(redactVals, proxyURLSecrets(v)...)
		} else {
			redactVals = append(redactVals, v)
		}
	}
	r.clearPersistedSandboxSecrets(sandboxID)
	r.redactMu.Lock()
	if r.redact == nil {
		r.redact = map[string][]string{}
	}
	if r.redactHydrated == nil {
		r.redactHydrated = map[string]bool{}
	}
	if deduped := dedupeStrings(redactVals); len(deduped) > 0 {
		r.redact["sbx:"+sandboxID] = deduped
	}
	r.redactHydrated["sbx:"+sandboxID] = true
	delete(r.sbxRedactorCache, "sbx:"+sandboxID)
	r.redactMu.Unlock()

	// Enforce egress firewall rules BEFORE any snapshot download/extraction runs so snapshot I/O
	// never opens a pre-firewall window.
	if hooks != nil && hooks.BeforeSnapshot != nil {
		if err := hooks.BeforeSnapshot(ctx, containerID, ips); err != nil {
			cleanup()
			return nil, err
		}
	}

	if req.GetSnapshotS3() != nil && req.GetSnapshotKey() != "" {
		if err := r.restoreSandboxSnapshot(ctx, containerID, req, diskMB); err != nil {
			cleanup()
			return nil, fmt.Errorf("restore sandbox snapshot: %w", err)
		}
		// When workspace_mode=read-only with storage_mode=volume + snapshot restore, recreate the
		// container with ReadOnly=true on the populated named volume so the kernel enforces RO (B6).
		if req.GetWorkspaceMode() == string(core.SandboxWorkspaceReadOnly) && req.GetStorageMode() == string(core.SandboxStorageVolume) {
			if _, rmErr := r.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: false}); rmErr != nil && !cerrdefs.IsNotFound(rmErr) {
				cleanup()
				return nil, fmt.Errorf("recreate read-only sandbox after snapshot restore: %w", rmErr)
			}
			roReq := proto.Clone(req).(*agentpb.CreateSandbox)
			roReq.SnapshotKey = ""
			roReq.SnapshotS3 = nil
			roIns, roErr := r.createFreshSandbox(ctx, roReq, runtime, networkName, proxyOpts, now)
			if roErr != nil {
				cleanup()
				return nil, fmt.Errorf("start read-only sandbox after snapshot restore: %w", roErr)
			}
			containerID = roIns.ID
			ips = sandboxEndpointsIPs(roIns)
			if hooks != nil && hooks.BeforeSnapshot != nil {
				if err := hooks.BeforeSnapshot(ctx, containerID, ips); err != nil {
					cleanup()
					return nil, err
				}
			}
		}
	}

	r.clearSandboxPaused(sandboxID)
	r.clearSandboxDeadlineOverride(sandboxID)
	r.pruneSandboxCheckpoints(sandboxID, "")
	r.cacheSandboxInfo(sandboxID, containerID, orgID, req.GetWorkspaceMode() == string(core.SandboxWorkspaceReadOnly))
	r.clearStartupState(sandboxID)
	if err := r.ensureSandboxStartup(sandboxID, orgID, containerID, req.GetStartup()); err != nil {
		cleanup()
		return nil, err
	}
	return &agentpb.CreateSandboxResult{ContainerId: containerID}, nil
}

func (r *Runtime) createFreshSandbox(ctx context.Context, req *agentpb.CreateSandbox, runtime, networkName string, proxyOpts *SandboxProxyConfig, now time.Time) (container.InspectResponse, error) {
	unlockImg := r.pulls.lockImage(req.GetImage())
	imgRef, imgLabels, err := admit(ctx, cliImages{r}, r.pulls, req.GetImage(), imageOwner{org: req.GetOrgId()}, req.GetRegistryAuth())
	if err != nil {
		unlockImg()
		return container.InspectResponse{}, err
	}
	if err := imageOrgAllowed(req.GetImage(), imgLabels, req.GetOrgId()); err != nil {
		unlockImg()
		return container.InspectResponse{}, err
	}
	if err := validateSandboxImageLabels(req.GetImage(), imgLabels, true); err != nil {
		unlockImg()
		return container.InspectResponse{}, err
	}
	memMB := int(req.GetMemoryMb())
	if memMB <= 0 {
		memMB = core.DefaultSandboxMemoryMB
	}
	diskMB := int(req.GetDiskMb())
	if req.GetStorageMode() == string(core.SandboxStorageVolume) {
		if diskMB <= 0 {
			diskMB = 2048
		}
		if diskMB < core.MinSandboxDiskMB {
			diskMB = core.MinSandboxDiskMB
		}
		if diskMB > core.MaxSandboxVolumeDiskMBLimit {
			diskMB = core.MaxSandboxVolumeDiskMBLimit
		}
		if err := r.ensureSandboxVolume(ctx, req.GetVolumeName(), req.GetOrgId(), req.GetSandboxId(), diskMB); err != nil {
			unlockImg()
			return container.InspectResponse{}, err
		}
	} else {
		maxTmpfs := core.MaxSandboxTmpfsDiskMB(memMB)
		if diskMB <= 0 {
			diskMB = min(core.DefaultSandboxDiskMB, maxTmpfs)
		}
		if diskMB > maxTmpfs {
			diskMB = maxTmpfs
		}
	}
	opts, err := sandboxCreateOptionsForAt(req, runtime, networkName, proxyOpts, now)
	if err != nil {
		unlockImg()
		return container.InspectResponse{}, err
	}
	opts.Config.Image = imgRef
	// Podman's API takes a profile path instead of the profile, so it keeps its default there.
	if req.GetNestedSandbox() && runtime == RuntimeGVisor && r.engine.EngineKind() == engine.Docker {
		opt, err := nestedSandboxSecurityOpt()
		if err != nil {
			unlockImg()
			return container.InspectResponse{}, err
		}
		opts.HostConfig.SecurityOpt = append(opts.HostConfig.SecurityOpt, opt)
	}
	r.engineLogConfig(opts.HostConfig)
	wsReadOnly := req.GetWorkspaceMode() == string(core.SandboxWorkspaceReadOnly) && req.GetSnapshotKey() == ""
	r.engineSandboxTmpfsRO(opts.HostConfig, diskMB, wsReadOnly)
	maps.Copy(opts.Config.Labels, r.extra)
	res, err := r.create(ctx, opts)
	unlockImg()
	if err != nil {
		return container.InspectResponse{}, fmt.Errorf("create sandbox container: %w", err)
	}
	if err := r.checkRuntime(ctx, res.ID, runtime); err != nil {
		return container.InspectResponse{}, err
	}
	// Defense-in-depth: inspect created container labels BEFORE starting it so no unexpected
	// reserved berth.* label from an OCI image can ever run.
	preIns, err := r.cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{})
	if err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return container.InspectResponse{}, fmt.Errorf("inspect sandbox container: %w", err)
	}
	if err := verifySandboxContainerLabels(preIns.Container, opts.Config.Labels); err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return container.InspectResponse{}, err
	}
	if err := r.startContainer(ctx, res.ID); err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return container.InspectResponse{}, fmt.Errorf("start sandbox container: %w", err)
	}
	ins, err := r.cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{})
	if err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return container.InspectResponse{}, fmt.Errorf("inspect sandbox container: %w", err)
	}
	if err := verifySandboxContainerLabels(ins.Container, opts.Config.Labels); err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return container.InspectResponse{}, err
	}
	if ins.Container.State == nil || !ins.Container.State.Running {
		code := 0
		if ins.Container.State != nil {
			code = ins.Container.State.ExitCode
		}
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return container.InspectResponse{}, fmt.Errorf("sandbox container exited during start (exit code %d)", code)
	}
	return ins.Container, nil
}

// DestroySandbox verifies org ownership FIRST (returning ErrSandboxNotFound on mismatch without
// touching anything), force-removes the sandbox container, removes any Podman per-sandbox bridge
// network, and fences late creates (H4, C2).
func (r *Runtime) DestroySandbox(ctx context.Context, sandboxID, orgID string) error {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	unlock := r.locks.lock("sbx:" + sandboxID)
	defer unlock()

	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandbox+"="+sandboxID),
	})
	if err != nil {
		return fmt.Errorf("list sandbox containers: %w", err)
	}
	var ownedIDs []string
	var volumeNames []string
	var runningID string
	for _, c := range res.Items {
		if c.Labels[LabelSandbox] != sandboxID {
			continue
		}
		if c.Labels[LabelInstance] != "" || c.Labels[LabelSystem] != "" {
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
			volumeNames = append(volumeNames, v)
		}
	}

	// Check claimed warm container ownership BEFORE mutating anything.
	r.warmMu.Lock()
	claim, hasClaim := r.warmClaims[sandboxID]
	r.warmMu.Unlock()
	if hasClaim && claim.orgID != orgID {
		return ErrSandboxNotFound
	}
	var warmOwnedIDs []string
	if hasClaim {
		warmOwnedIDs = append(warmOwnedIDs, claim.containerID)
	} else {
		if warmList, werr := r.cli.ContainerList(ctx, client.ContainerListOptions{
			All:     true,
			Filters: client.Filters{}.Add("label", LabelSandboxWarm+"=1"),
		}); werr == nil {
			for _, c := range warmList.Items {
				if c.Labels[LabelInstance] != "" || c.Labels[LabelSystem] != "" {
					continue
				}
				o, s, _, ok := parseClaimedWarmName(firstName(c.Names))
				if !ok || s != sandboxID {
					continue
				}
				if o != orgID {
					return ErrSandboxNotFound
				}
				warmOwnedIDs = append(warmOwnedIDs, c.ID)
			}
		}
	}

	r.markRemoved("sbx:" + sandboxID)

	if runningID != "" {
		r.stopSandboxStartup(ctx, sandboxID, runningID)
	}
	// A supervisor still attached could save its state file again after it is removed below.
	r.detachSandboxStartup(sandboxID)
	for _, id := range ownedIDs {
		if _, err := r.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove sandbox container: %w", err)
		}
	}
	for _, id := range warmOwnedIDs {
		if _, err := r.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove claimed warm sandbox: %w", err)
		}
	}

	r.removeSandboxNetwork(ctx, sandboxID)
	var volErrs []error
	for _, vol := range volumeNames {
		volErrs = append(volErrs, r.removeSandboxVolume(ctx, vol))
	}
	// Also remove any orphaned named volume tagged for this (org, sandbox) when container was already stopped.
	if vols, verr := r.cli.VolumeList(ctx, client.VolumeListOptions{
		Filters: client.Filters{}.Add("label", LabelSandbox+"="+sandboxID),
	}); verr == nil {
		for _, v := range vols.Items {
			if v.Labels[LabelOrg] == orgID {
				volErrs = append(volErrs, r.removeSandboxVolume(ctx, v.Name))
			}
		}
	} else {
		volErrs = append(volErrs, fmt.Errorf("list sandbox volumes: %w", verr))
	}
	r.RemoveSandboxCheckpoints(sandboxID)
	var removedIDs []string
	removedIDs = append(removedIDs, ownedIDs...)
	removedIDs = append(removedIDs, warmOwnedIDs...)
	r.forgetSandboxState(sandboxID, removedIDs...)
	// The panel repeats the removal until no volume is left behind.
	if err := errors.Join(volErrs...); err != nil {
		return fmt.Errorf("%w: %w", ErrSandboxVolumeLeft, err)
	}
	return nil
}

// DestroyExpiredSandbox removes a sandbox container whose hard deadline has elapsed.
// Used by the agent's local hard-deadline watchdog when the panel is unreachable.
func (r *Runtime) DestroyExpiredSandbox(ctx context.Context, sandboxID, containerID string) error {
	if !sandboxIDRE.MatchString(sandboxID) || containerID == "" {
		return nil
	}
	unlock := r.locks.lock("sbx:" + sandboxID)
	defer unlock()
	ins, err := r.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		r.removeSandboxNetwork(ctx, sandboxID)
		r.forgetSandboxState(sandboxID, containerID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect expired sandbox: %w", err)
	}
	if ins.Container.Config == nil {
		return nil
	}
	labels := ins.Container.Config.Labels
	if labels[LabelInstance] != "" || labels[LabelSystem] != "" {
		return nil
	}
	var dl int64
	switch {
	case labels[LabelSandbox] == sandboxID:
		dl, _ = strconv.ParseInt(labels[LabelSandboxDeadline], 10, 64)
	case labels[LabelSandboxWarm] == "1":
		_, s, parsedDL, ok := parseClaimedWarmName(ins.Container.Name)
		if !ok || s != sandboxID {
			return nil
		}
		dl = parsedDL
	default:
		return nil
	}
	if ins.Container.State != nil && !ins.Container.State.Running && r.isSandboxPaused(sandboxID) {
		// Never reap a checkpoint-paused container via the local hard-deadline watchdog.
		return nil
	}
	if override := r.sandboxDeadlineOverride(sandboxID); override > dl {
		dl = override
	}
	if dl <= 0 || dl > r.nowTime().Unix() {
		return nil
	}
	r.markRemoved("sbx:" + sandboxID)
	if _, err := r.cli.ContainerRemove(ctx, ins.Container.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove expired sandbox: %w", err)
	}
	r.removeSandboxNetwork(ctx, sandboxID)
	r.RemoveSandboxCheckpoints(sandboxID)
	r.forgetSandboxState(sandboxID, containerID, ins.Container.ID)
	return nil
}

func (r *Runtime) forgetSandboxState(sandboxID string, containerIDs ...string) {
	r.CleanupSandboxProcesses(context.Background(), sandboxID)
	r.forgetSandboxCache(sandboxID)
	r.warmMu.Lock()
	if claim, ok := r.warmClaims[sandboxID]; ok {
		if claim.containerID != "" {
			containerIDs = append(containerIDs, claim.containerID)
		}
		delete(r.warmClaims, sandboxID)
	}
	r.warmMu.Unlock()
	r.redactMu.Lock()
	delete(r.redact, "sbx:"+sandboxID)
	delete(r.redactHydrated, "sbx:"+sandboxID)
	delete(r.sbxRedactorCache, "sbx:"+sandboxID)
	r.redactMu.Unlock()
	r.sbxCodeMu.Lock()
	delete(r.sbxKernelReady, sandboxID)
	r.sbxCodeMu.Unlock()
	if len(containerIDs) > 0 {
		r.statsMu.Lock()
		for _, cid := range containerIDs {
			if cid != "" {
				delete(r.sbxPrev, cid)
			}
		}
		r.statsMu.Unlock()
		for _, cid := range containerIDs {
			r.invalidateCgroupMeta(cid)
		}
	}
}

// ListSandboxes returns all active/exited sandbox containers (excluding unclaimed warm pool)
// for Hello reconciliation and the local hard-deadline watchdog.
func (r *Runtime) ListSandboxes(ctx context.Context) ([]*agentpb.RunningSandbox, error) {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandbox),
	})
	if err != nil {
		return nil, fmt.Errorf("list sandbox containers: %w", err)
	}
	out := make([]*agentpb.RunningSandbox, 0, len(res.Items))
	seen := map[string]bool{}
	for _, c := range res.Items {
		sbxID := c.Labels[LabelSandbox]
		if sbxID == "" || c.Labels[LabelManaged] != "1" || c.Labels[LabelInstance] != "" || c.Labels[LabelSystem] != "" || c.Labels[LabelSandboxWarm] != "" {
			continue
		}
		dl, _ := strconv.ParseInt(c.Labels[LabelSandboxDeadline], 10, 64)
		state := string(c.State)
		if state != "running" && r.isSandboxPaused(sbxID) {
			// Checkpointed containers intentionally stay exited while paused; keep them exempt
			// from the local hard-deadline watchdog across agent reconnects and restarts.
			state = "paused"
			dl = 0
		} else if override := r.sandboxDeadlineOverride(sbxID); override > dl {
			dl = override
		}
		seen[sbxID] = true
		out = append(out, &agentpb.RunningSandbox{
			SandboxId:    sbxID,
			OrgId:        c.Labels[LabelOrg],
			ContainerId:  c.ID,
			State:        state,
			DeadlineUnix: dl,
		})
	}
	// Include claimed warm containers (never unclaimed warm pool entries).
	warmRes, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandboxWarm+"=1"),
	})
	if err == nil {
		for _, c := range warmRes.Items {
			if c.Labels[LabelInstance] != "" || c.Labels[LabelSystem] != "" {
				continue
			}
			orgID, sbxID, dl, ok := parseClaimedWarmName(firstName(c.Names))
			if !ok || seen[sbxID] {
				continue
			}
			seen[sbxID] = true
			state := string(c.State)
			if state != "running" && r.isSandboxPaused(sbxID) {
				state = "paused"
				dl = 0
			} else if override := r.sandboxDeadlineOverride(sbxID); override > dl {
				dl = override
			}
			out = append(out, &agentpb.RunningSandbox{
				SandboxId:    sbxID,
				OrgId:        orgID,
				ContainerId:  c.ID,
				State:        state,
				DeadlineUnix: dl,
			})
		}
	}
	if len(out) == 0 {
		r.statsMu.Lock()
		clear(r.sbxPrev)
		r.statsMu.Unlock()
	}
	return out, nil
}

// findSandboxContainer locates the sandbox container owned by (sandboxID, orgID) and verifies
// it carries none of LabelInstance, LabelSystem, or LabelNoExec.
func (r *Runtime) findSandboxContainer(ctx context.Context, sandboxID, orgID string) (container.InspectResponse, bool, error) {
	// Fast path: look up cached sandboxID -> containerID and perform a single ContainerInspect
	// instead of scanning ContainerList across all containers on the node.
	r.sbxCacheMu.RLock()
	cached, hasCached := r.sbxCache[sandboxID]
	r.sbxCacheMu.RUnlock()
	if hasCached && cached.orgID == orgID && cached.containerID != "" {
		ins, err := r.cli.ContainerInspect(ctx, cached.containerID, client.ContainerInspectOptions{})
		if err == nil && sandboxOwned(ins.Container, sandboxID, orgID) {
			return ins.Container, true, nil
		}
		if err != nil && !cerrdefs.IsNotFound(err) {
			return container.InspectResponse{}, false, fmt.Errorf("inspect sandbox container: %w", err)
		}
		// Evict stale mapping before falling through to full discovery.
		r.sbxCacheMu.Lock()
		if cur, ok := r.sbxCache[sandboxID]; ok && cur.containerID == cached.containerID {
			delete(r.sbxCache, sandboxID)
		}
		r.sbxCacheMu.Unlock()
	}

	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandbox+"="+sandboxID),
	})
	if err != nil {
		return container.InspectResponse{}, false, fmt.Errorf("list sandbox containers: %w", err)
	}
	for _, c := range res.Items {
		if c.Labels[LabelSandbox] != sandboxID || c.Labels[LabelOrg] != orgID {
			continue
		}
		if c.Labels[LabelInstance] != "" || c.Labels[LabelSystem] != "" || c.Labels[LabelNoExec] != "" {
			continue
		}
		ins, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return container.InspectResponse{}, false, fmt.Errorf("inspect sandbox container: %w", err)
		}
		if !sandboxOwned(ins.Container, sandboxID, orgID) {
			continue
		}
		wsRO := ins.Container.Config != nil && ins.Container.Config.Labels[LabelSandboxWorkspace] == string(core.SandboxWorkspaceReadOnly)
		r.cacheSandboxInfo(sandboxID, ins.Container.ID, orgID, wsRO)
		return ins.Container, true, nil
	}

	// Check claimed warm container (in-memory cache first, then restart fallback by name).
	r.warmMu.Lock()
	claim, ok := r.warmClaims[sandboxID]
	r.warmMu.Unlock()
	if ok && claim.orgID == orgID {
		ins, err := r.cli.ContainerInspect(ctx, claim.containerID, client.ContainerInspectOptions{})
		if err == nil && sandboxOwned(ins.Container, sandboxID, orgID) {
			r.cacheSandboxInfo(sandboxID, ins.Container.ID, orgID, false)
			return ins.Container, true, nil
		}
	}
	warmRes, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandboxWarm+"=1"),
	})
	if err == nil {
		for _, c := range warmRes.Items {
			o, s, dl, ok := parseClaimedWarmName(firstName(c.Names))
			if !ok || o != orgID || s != sandboxID {
				continue
			}
			ins, ierr := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
			if ierr == nil && sandboxOwned(ins.Container, sandboxID, orgID) {
				r.warmMu.Lock()
				if r.warmClaims == nil {
					r.warmClaims = map[string]warmClaim{}
				}
				r.warmClaims[sandboxID] = warmClaim{containerID: ins.Container.ID, orgID: orgID, deadlineUnix: dl}
				r.warmMu.Unlock()
				r.cacheSandboxInfo(sandboxID, ins.Container.ID, orgID, false)
				return ins.Container, true, nil
			}
		}
	}
	return container.InspectResponse{}, false, nil
}

func sandboxOwned(ins container.InspectResponse, sandboxID, orgID string) bool {
	if ins.Config == nil {
		return false
	}
	l := ins.Config.Labels
	if l[LabelInstance] != "" || l[LabelSystem] != "" || l[LabelNoExec] != "" {
		return false
	}
	if l[LabelSandbox] == sandboxID && l[LabelOrg] == orgID {
		return true
	}
	if l[LabelSandboxWarm] == "1" {
		o, s, _, ok := parseClaimedWarmName(ins.Name)
		return ok && o == orgID && s == sandboxID
	}
	return false
}

func (r *Runtime) runningSandboxContainer(ctx context.Context, sandboxID, orgID string) (container.InspectResponse, error) {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return container.InspectResponse{}, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	ins, found, err := r.findSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return container.InspectResponse{}, err
	}
	if !found || ins.State == nil || !ins.State.Running || ins.State.Paused || ins.State.Restarting {
		return container.InspectResponse{}, ErrSandboxNotFound
	}
	return ins, nil
}

// ListAllowlistSandboxes inspects all surviving allowlist-mode sandbox containers on the node
// so agent startup can seed BERTH-SBX-FWD/IN fail-closed BEFORE eastwest.Manager.Init() runs (C3).
func ListAllowlistSandboxes(ctx context.Context, cli *client.Client, podman bool) ([]SandboxAllowlistContainer, error) {
	if cli == nil {
		return nil, nil
	}
	res, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandbox),
	})
	if err != nil {
		return nil, fmt.Errorf("list allowlist sandboxes: %w", err)
	}
	var out []SandboxAllowlistContainer
	for _, c := range res.Items {
		sbxID := c.Labels[LabelSandbox]
		if sbxID == "" || c.Labels[LabelManaged] != "1" || c.Labels[LabelInstance] != "" ||
			c.Labels[LabelSystem] != "" || c.Labels[LabelSandboxWarm] != "" {
			continue
		}
		if c.State == container.StateRemoving || c.State == container.StateDead {
			continue
		}
		if c.Labels[LabelSandboxNetwork] != string(core.SandboxNetworkAllowlist) {
			continue
		}
		var ips []netip.Addr
		var netName, brName string
		if c.NetworkSettings != nil {
			for name, ep := range c.NetworkSettings.Networks {
				if ep == nil || (name != SandboxNetworkName && !strings.HasPrefix(name, SandboxNamePrefix)) {
					continue
				}
				if netName == "" {
					netName = name
					brName = NetworkBridge(podman, name, ep.NetworkID, nil)
				}
				if ep.IPAddress.IsValid() {
					ips = append(ips, ep.IPAddress.Unmap())
				}
				if ep.GlobalIPv6Address.IsValid() {
					ips = append(ips, ep.GlobalIPv6Address.Unmap())
				}
			}
		}
		if len(ips) == 0 {
			// Fallback to ContainerInspect when ContainerList omitted IPv6/network settings.
			if ins, ierr := cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{}); ierr == nil && ins.Container.NetworkSettings != nil {
				for name, ep := range ins.Container.NetworkSettings.Networks {
					if ep == nil || (name != SandboxNetworkName && !strings.HasPrefix(name, SandboxNamePrefix)) {
						continue
					}
					if netName == "" {
						netName = name
						brName = NetworkBridge(podman, name, ep.NetworkID, nil)
					}
					if ep.IPAddress.IsValid() {
						ips = append(ips, ep.IPAddress.Unmap())
					}
					if ep.GlobalIPv6Address.IsValid() {
						ips = append(ips, ep.GlobalIPv6Address.Unmap())
					}
				}
			}
		}
		var domains []string
		if raw := strings.TrimSpace(c.Labels[LabelSandboxEgress]); raw != "" {
			domains = core.NormalizeEgressAllowlist(strings.Split(raw, ","))
		}
		out = append(out, SandboxAllowlistContainer{
			SandboxID: sbxID,
			IPs:       dedupeAddrs(ips),
			Network:   netName,
			Bridge:    brName,
			Domains:   domains,
		})
	}
	return out, nil
}

// ListAllowlistSandboxes lists surviving allowlist sandboxes using this runtime's engine.
func (r *Runtime) ListAllowlistSandboxes(ctx context.Context) ([]SandboxAllowlistContainer, error) {
	return ListAllowlistSandboxes(ctx, r.cli, r.engine.EngineKind() == engine.Podman)
}

func dedupeAddrs(in []netip.Addr) []netip.Addr {
	seen := map[netip.Addr]bool{}
	var out []netip.Addr
	for _, a := range in {
		a = a.Unmap().WithZone("")
		if !a.IsValid() || a.IsLoopback() || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Less(out[j]) })
	return out
}

func sandboxEndpointsIPs(ins container.InspectResponse) []netip.Addr {
	if ins.NetworkSettings == nil {
		return nil
	}
	var ips []netip.Addr
	for name, ep := range ins.NetworkSettings.Networks {
		if ep == nil || (name != SandboxNetworkName && !strings.HasPrefix(name, SandboxNamePrefix)) {
			continue
		}
		if ep.IPAddress.IsValid() {
			ips = append(ips, ep.IPAddress.Unmap())
		}
		if ep.GlobalIPv6Address.IsValid() {
			ips = append(ips, ep.GlobalIPv6Address.Unmap())
		}
	}
	return dedupeAddrs(ips)
}

// SandboxContainerIPs returns ALL IPv4 and IPv6 addresses of a running sandbox on its sandbox
// bridge network (berth-sandbox on Docker, berth-sbx-<id> on Podman). Isolated sandboxes return
// ErrSandboxIsolated (H2, C2).
func (r *Runtime) SandboxContainerIPs(ctx context.Context, sandboxID, orgID string) ([]netip.Addr, error) {
	ins, err := r.runningSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return nil, err
	}
	if ins.HostConfig != nil && ins.HostConfig.NetworkMode == container.NetworkMode("none") {
		return nil, ErrSandboxIsolated
	}
	ips := sandboxEndpointsIPs(ins)
	if len(ips) == 0 {
		return nil, ErrSandboxIsolated
	}
	return ips, nil
}

// SandboxContainerIP returns the running sandbox's IPv4 address on its sandbox bridge (for P1a
// preview port forwarding). Isolated sandboxes return ErrSandboxIsolated.
func (r *Runtime) SandboxContainerIP(ctx context.Context, sandboxID, orgID string) (netip.Addr, error) {
	ips, err := r.SandboxContainerIPs(ctx, sandboxID, orgID)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, ip := range ips {
		if ip.Is4() {
			return ip, nil
		}
	}
	return ips[0], nil
}

// ---------- Sandbox Secret Redaction Helpers (M1, M3) ----------

func sandboxProxySecrets(proxyOpts *SandboxProxyConfig) []string {
	if proxyOpts == nil {
		return nil
	}
	var out []string
	if proxyOpts.URL != "" {
		out = append(out, proxyOpts.URL)
	}
	if proxyOpts.Password != "" {
		out = append(out, proxyOpts.Password)
	}
	if proxyOpts.Username != "" && proxyOpts.Password != "" {
		cred := proxyOpts.Username + ":" + proxyOpts.Password
		out = append(out, cred, base64.StdEncoding.EncodeToString([]byte(cred)))
	}
	return out
}

func isProxyEnvKey(k string) bool {
	switch k {
	case "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy":
		return true
	}
	return false
}

func proxyURLSecrets(raw string) []string {
	if raw == "" {
		return nil
	}
	out := []string{raw}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if pass, hasPass := u.User.Password(); hasPass && pass != "" {
			out = append(out, pass)
			if user := u.User.Username(); user != "" {
				cred := user + ":" + pass
				out = append(out, cred, base64.StdEncoding.EncodeToString([]byte(cred)))
			}
		}
	}
	return out
}

// sandboxSecretsFromEnv extracts values to redact from an inspected container's environment.
// Only user-supplied private keys recorded in LabelRedactEnv and allowlist proxy credentials are
// included; ContainerInspect merges OCI image Dockerfile ENV entries (such as PYTHON_VERSION,
// NODE_VERSION, GOLANG_VERSION, GOPATH, RUST_VERSION) into ins.Config.Env, which are public image
// metadata and must not be redacted.
func sandboxSecretsFromEnv(env []string, redactLabel string) []string {
	var out []string
	out = append(out, envSecrets(env, redactLabel)...)
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" || k == sandboxExecIDEnv {
			continue
		}
		if isProxyEnvKey(k) {
			out = append(out, proxyURLSecrets(v)...)
		}
	}
	return dedupeStrings(out)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// ensureSandboxRedact populates r.redact["sbx:"+sandboxID] from container env/labels,
// persisted runtime secrets (.redact), and optional explicit values when not yet hydrated
// (e.g. after agent restart or idempotent CreateSandbox).
func (r *Runtime) ensureSandboxRedact(sandboxID string, ins container.InspectResponse, extra []string, proxyOpts *SandboxProxyConfig) []string {
	key := "sbx:" + sandboxID
	r.redactMu.Lock()
	cur := append([]string(nil), r.redact[key]...)
	hydrated := r.redactHydrated[key]
	if hydrated && len(extra) == 0 && proxyOpts == nil {
		r.redactMu.Unlock()
		return cur
	}
	var persisted []string
	if !hydrated {
		persisted = r.loadPersistedSandboxSecretsLocked(sandboxID)
	}
	r.redactMu.Unlock()

	var env []string
	var label string
	if ins.Config != nil {
		env = ins.Config.Env
		label = ins.Config.Labels[LabelRedactEnv]
	}
	merged := append([]string(nil), cur...)
	merged = append(merged, persisted...)
	merged = append(merged, sandboxSecretsFromEnv(env, label)...)
	merged = append(merged, extra...)
	merged = append(merged, sandboxProxySecrets(proxyOpts)...)
	merged = dedupeStrings(merged)

	r.redactMu.Lock()
	if r.redact == nil {
		r.redact = map[string][]string{}
	}
	if r.redactHydrated == nil {
		r.redactHydrated = map[string]bool{}
	}
	if len(merged) > 0 {
		r.redact[key] = dedupeStrings(append(append([]string(nil), r.redact[key]...), merged...))
		merged = append([]string(nil), r.redact[key]...)
	} else {
		merged = append([]string(nil), r.redact[key]...)
	}
	r.redactHydrated[key] = true
	delete(r.sbxRedactorCache, key)
	r.redactMu.Unlock()
	return merged
}

func sandboxSecretsFromEnvMap(extraEnv map[string]string) []string {
	var secrets []string
	for k, v := range extraEnv {
		if k == sandboxExecIDEnv || core.PublicLogVariable(k, v) || v == "" {
			continue
		}
		if isProxyEnvKey(k) {
			secrets = append(secrets, proxyURLSecrets(v)...)
		} else {
			secrets = append(secrets, v)
		}
	}
	return dedupeStrings(secrets)
}

type cachedSandboxRedactor struct {
	containerID string
	sig         [32]byte
	red         *redact.Redactor
}

func secretsSignature(vals []string) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	for _, v := range vals {
		n := len(v)
		lenBuf[0] = byte(n >> 56)
		lenBuf[1] = byte(n >> 48)
		lenBuf[2] = byte(n >> 40)
		lenBuf[3] = byte(n >> 32)
		lenBuf[4] = byte(n >> 24)
		lenBuf[5] = byte(n >> 16)
		lenBuf[6] = byte(n >> 8)
		lenBuf[7] = byte(n)
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(v))
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func secretsSubset(extra, base []string) bool {
	if len(extra) == 0 {
		return true
	}
	if len(extra) > len(base) {
		return false
	}
	for _, e := range extra {
		found := false
		for _, b := range base {
			if e == b {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (r *Runtime) sandboxRedactor(sandboxID string, ins container.InspectResponse, extraEnv map[string]string) *redact.Redactor {
	extra := sandboxSecretsFromEnvMap(extraEnv)
	key := "sbx:" + sandboxID
	if len(extra) == 0 {
		r.redactMu.Lock()
		if r.redactHydrated[key] {
			if c, ok := r.sbxRedactorCache[key]; ok && c.containerID == ins.ID {
				r.redactMu.Unlock()
				return c.red
			}
		}
		r.redactMu.Unlock()
	}
	base := r.ensureSandboxRedact(sandboxID, ins, nil, nil)
	if len(extra) == 0 || secretsSubset(extra, base) {
		sig := secretsSignature(base)
		r.redactMu.Lock()
		if c, ok := r.sbxRedactorCache[key]; ok && c.containerID == ins.ID && c.sig == sig {
			r.redactMu.Unlock()
			return c.red
		}
		r.redactMu.Unlock()

		red := redact.New(base)
		r.redactMu.Lock()
		if r.redactHydrated[key] && secretsSignature(r.redact[key]) == sig {
			if r.sbxRedactorCache == nil {
				r.sbxRedactorCache = map[string]cachedSandboxRedactor{}
			}
			r.sbxRedactorCache[key] = cachedSandboxRedactor{
				containerID: ins.ID,
				sig:         sig,
				red:         red,
			}
		}
		r.redactMu.Unlock()
		return red
	}
	secrets := make([]string, 0, len(base)+len(extra))
	secrets = append(secrets, base...)
	secrets = append(secrets, extra...)
	return redact.New(dedupeStrings(secrets))
}

// ---------- Non-TTY Streaming Exec ----------

func validateSandboxExec(req *agentpb.SandboxExecStart) (argv []string, cwd string, timeout time.Duration, maxOut int, err error) {
	if !sandboxIDRE.MatchString(req.GetSandboxId()) || !sandboxIDRE.MatchString(req.GetOrgId()) {
		return nil, "", 0, 0, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	hasArgv := len(req.GetArgv()) > 0
	hasCmd := req.GetCmd() != ""
	if hasArgv == hasCmd {
		return nil, "", 0, 0, invalid("exactly one of argv or cmd must be set")
	}
	if hasArgv {
		if len(req.GetArgv()) > sandboxMaxArgv {
			return nil, "", 0, 0, invalid("argv has too many elements")
		}
		if req.GetArgv()[0] == "" {
			return nil, "", 0, 0, invalid("argv[0] is empty")
		}
		for _, a := range req.GetArgv() {
			if len(a) > sandboxMaxArgLen || strings.ContainsRune(a, 0) {
				return nil, "", 0, 0, invalid("argv element is not allowed")
			}
		}
		argv = append([]string(nil), req.GetArgv()...)
	} else {
		cmd := req.GetCmd()
		if len(cmd) > sandboxMaxCmdLen || strings.ContainsRune(cmd, 0) {
			return nil, "", 0, 0, invalid("cmd is invalid or too large")
		}
		// Never run on the host: passed as one argv element to the container's /bin/sh.
		argv = []string{"/bin/sh", "-c", "--", cmd}
	}
	cwd = req.GetCwd()
	if cwd == "" {
		cwd = SandboxHomeDir
	}
	if !path.IsAbs(cwd) || path.Clean(cwd) != cwd || strings.ContainsRune(cwd, 0) {
		return nil, "", 0, 0, invalid("cwd must be a clean absolute path")
	}
	for k := range req.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return nil, "", 0, 0, invalid("env key %q", k)
		}
	}
	if len(req.GetStdin()) > core.MaxSandboxStdinBytes {
		return nil, "", 0, 0, invalid("stdin exceeds %d bytes", core.MaxSandboxStdinBytes)
	}
	tms := int(req.GetTimeoutMs())
	if tms < 0 || tms > core.MaxSandboxExecTimeoutMS {
		return nil, "", 0, 0, invalid("timeout_ms must be between 0 and %d", core.MaxSandboxExecTimeoutMS)
	}
	if tms == 0 {
		tms = core.DefaultSandboxExecTimeoutMS
	}
	timeout = time.Duration(tms) * time.Millisecond

	maxOut = int(req.GetMaxOutputBytes())
	if maxOut <= 0 {
		maxOut = core.MaxSandboxSyncOutputBytes
	}
	if maxOut > core.MaxSandboxStreamOutputBytes {
		maxOut = core.MaxSandboxStreamOutputBytes
	}
	return argv, cwd, timeout, maxOut, nil
}

// SandboxExec runs one non-TTY command inside a running sandbox as UID 1000:1000, streaming
// redacted stdout/stderr in 32 KiB chunks and enforcing output bounds and timeouts.
// Pre-stream validation/lookup errors are returned; once streaming starts, a terminal
// SandboxExecOutput{Eof: true} is always emitted.
func (r *Runtime) SandboxExec(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error {
	argv, cwd, timeout, maxOut, err := validateSandboxExec(req)
	if err != nil {
		return err
	}
	ins, err := r.runningSandboxContainer(ctx, req.GetSandboxId(), req.GetOrgId())
	if err != nil {
		return err
	}

	red := r.sandboxRedactor(req.GetSandboxId(), ins, req.GetEnv())

	execEnv := make([]string, 0, len(req.GetEnv()))
	for k, v := range req.GetEnv() {
		execEnv = append(execEnv, k+"="+v)
	}
	sort.Strings(execEnv)

	return runSandboxExec(ctx, r.cli, ins.ID, argv, cwd, execEnv, req.GetStdin(), timeout, maxOut, red, emit)
}

type sandboxExecClient interface {
	ExecClient
}

func runSandboxExec(
	ctx context.Context,
	cli sandboxExecClient,
	containerID string,
	argv []string,
	cwd string,
	env []string,
	stdin []byte,
	timeout time.Duration,
	maxOut int,
	red *redact.Redactor,
	emit func(*agentpb.SandboxExecOutput) bool,
) error {
	// Tag every sandbox exec with a unique random marker env var so timeout/cancel can terminate
	// the process tree inside gVisor (runsc) where host-side PID killing cannot see sentry PIDs (H8).
	var rawTag [16]byte
	_, _ = rand.Read(rawTag[:])
	execTag := hex.EncodeToString(rawTag[:])
	taggedEnv := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, sandboxExecIDEnv+"=") {
			taggedEnv = append(taggedEnv, kv)
		}
	}
	taggedEnv = append(taggedEnv, sandboxExecIDEnv+"="+execTag)

	ex, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         SandboxUser,
		WorkingDir:   cwd,
		TTY:          false,
		AttachStdin:  len(stdin) > 0,
		AttachStdout: true,
		AttachStderr: true,
		Env:          taggedEnv,
		Cmd:          argv,
	})
	if err != nil {
		return fmt.Errorf("sandbox exec create: %w", err)
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{TTY: false})
	if err != nil {
		return fmt.Errorf("sandbox exec attach: %w", err)
	}
	defer att.Close()

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Kill/close on timeout or explicit cancel so stdcopy unblocks immediately.
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-execCtx.Done():
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			// Always sweep _BERTH_EXEC_ID inside the container first: under gVisor (especially on
			// Podman where ExecInspect.PID can point to host conmon), host-side KillExecTree may
			// kill conmon (n >= 1) while leaving in-container Sentry grandchildren running.
			if execTag != "" {
				killSandboxExecInContainer(kctx, cli, containerID, execTag)
			}
			_, _ = KillExecTree(kctx, cli, ex.ID, containerID)
			kcancel()
			att.Close()
		case <-done:
		}
	}()

	if len(stdin) > 0 {
		go func() {
			_, _ = io.Copy(att.Conn, bytes.NewReader(stdin))
			_ = att.CloseWrite()
		}()
	}

	budget := &sandboxOutputBudget{maxBytes: maxOut, emit: emit}
	stdoutW := &sandboxStreamWriter{stream: "stdout", rs: redact.NewStream(red), budget: budget}
	stderrW := &sandboxStreamWriter{stream: "stderr", rs: redact.NewStream(red), budget: budget}

	_, copyErr := stdcopy.StdCopy(stdoutW, stderrW, att.Reader)
	close(done)
	<-watchDone

	stdoutW.flush()
	stderrW.flush()

	timedOut := errors.Is(execCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	canceled := ctx.Err() != nil
	truncated := budget.isTruncated()

	if timedOut {
		emit(&agentpb.SandboxExecOutput{
			Eof:          true,
			TimedOut:     true,
			Truncated:    truncated,
			ExitCode:     124,
			ErrorCode:    "timeout",
			ErrorMessage: "command timed out",
		})
		return nil
	}
	if canceled {
		emit(&agentpb.SandboxExecOutput{
			Eof:          true,
			Truncated:    truncated,
			ExitCode:     -1,
			ErrorCode:    "cancelled",
			ErrorMessage: "command cancelled",
		})
		return nil
	}

	code := -1
	ictx, icancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	pollWait := 5 * time.Millisecond
	for {
		in, ierr := cli.ExecInspect(ictx, ex.ID, client.ExecInspectOptions{})
		if ierr != nil {
			break
		}
		if !in.Running {
			code = in.ExitCode
			break
		}
		t := time.NewTimer(pollWait)
		select {
		case <-ictx.Done():
			t.Stop()
			goto doneInspect
		case <-t.C:
		}
		pollWait = min(pollWait*2, 50*time.Millisecond)
	}
doneInspect:
	icancel()

	end := &agentpb.SandboxExecOutput{
		Eof:       true,
		Truncated: truncated,
		ExitCode:  int32(code),
	}
	if copyErr != nil && !errors.Is(copyErr, io.EOF) && code < 0 {
		end.ErrorCode = "internal"
		end.ErrorMessage = red.String(copyErr.Error())
	}
	emit(end)
	return nil
}

type sandboxOutputBudget struct {
	mu        sync.Mutex
	maxBytes  int
	emitted   int
	truncated bool
	closed    bool
	emit      func(*agentpb.SandboxExecOutput) bool
}

func (b *sandboxOutputBudget) send(stream string, data []byte) {
	if len(data) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated || b.closed {
		return
	}
	rem := b.maxBytes - b.emitted
	if rem <= 0 {
		b.truncated = true
		return
	}
	if len(data) > rem {
		data = data[:rem]
		b.truncated = true
	}
	for len(data) > 0 {
		n := min(len(data), sandboxExecChunkBytes)
		chunk := append([]byte(nil), data[:n]...)
		b.emitted += n
		data = data[n:]
		if !b.emit(&agentpb.SandboxExecOutput{Stream: stream, Data: chunk}) {
			b.closed = true
			return
		}
	}
}

func (b *sandboxOutputBudget) isTruncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

type sandboxStreamWriter struct {
	stream string
	rs     *redact.Stream
	budget *sandboxOutputBudget
}

func (w *sandboxStreamWriter) Write(p []byte) (int, error) {
	if w.budget.isTruncated() {
		return len(p), nil
	}
	for off := 0; off < len(p); off += sandboxExecChunkBytes {
		end := min(len(p), off+sandboxExecChunkBytes)
		if out := w.rs.Write(p[off:end]); len(out) > 0 {
			w.budget.send(w.stream, out)
		}
	}
	return len(p), nil
}

func (w *sandboxStreamWriter) flush() {
	if out := w.rs.Flush(); len(out) > 0 {
		w.budget.send(w.stream, out)
	}
}

// killSandboxExecInContainer sends SIGKILL inside the container's PID namespace to every process
// carrying _BERTH_EXEC_ID=<execTag> and its descendants (excluding PID 1 and the killer itself).
func killSandboxExecInContainer(ctx context.Context, cli ExecClient, containerID, execTag string) {
	if execTag == "" {
		return
	}
	_, _, _ = execIO(ctx, cli, containerID, SandboxUser,
		[]string{"/bin/sh", "-c", sandboxKillTaggedScript, "--", execTag}, nil, 4<<10)
}

// ---------- Container-Side File Operations (argv-only execIO as 1000:1000) ----------

func isConfinedSandboxPath(p string) bool {
	return p == SandboxHomeDir || strings.HasPrefix(p, SandboxHomeDir+"/") ||
		p == "/tmp" || strings.HasPrefix(p, "/tmp/")
}

func isStrictChildSandboxPath(p string) bool {
	return strings.HasPrefix(p, SandboxHomeDir+"/") || strings.HasPrefix(p, "/tmp/")
}

func validateSandboxFilePath(op, p string) (string, error) {
	if op == "list" && p == "" {
		p = SandboxHomeDir
	}
	if p == "" || len(p) > 4096 || strings.ContainsRune(p, 0) || !path.IsAbs(p) || path.Clean(p) != p {
		return "", invalid("path must be a clean absolute path")
	}
	switch op {
	case "write", "delete":
		if !isStrictChildSandboxPath(p) {
			return "", invalid("%s path must be inside %s/ or /tmp/", op, SandboxHomeDir)
		}
	case "read", "list":
		if !isConfinedSandboxPath(p) {
			return "", invalid("%s path must be inside %s or /tmp", op, SandboxHomeDir)
		}
	default:
		return "", invalid("unsupported file op %q", op)
	}
	return p, nil
}

// SandboxFileOp executes read/write/list/delete inside the running sandbox container via
// argv-only execIO as UID 1000:1000 (never CopyToContainer/CopyFromContainer).
func (r *Runtime) SandboxFileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	if !sandboxIDRE.MatchString(req.GetSandboxId()) || !sandboxIDRE.MatchString(req.GetOrgId()) {
		return nil, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	p, err := validateSandboxFilePath(req.GetOp(), req.GetPath())
	if err != nil {
		return nil, err
	}
	if req.GetOp() == "write" && len(req.GetData()) > core.MaxSandboxFileBytes {
		return nil, invalid("file exceeds maximum write size of %d bytes", core.MaxSandboxFileBytes)
	}
	depth := int(req.GetDepth())
	if req.GetOp() == "list" {
		if depth == 0 {
			depth = 1
		}
		if depth < 1 || depth > 4 {
			return nil, invalid("list depth must be between 1 and 4")
		}
	}
	ins, err := r.runningSandboxContainer(ctx, req.GetSandboxId(), req.GetOrgId())
	if err != nil {
		return nil, err
	}
	wsRO := ins.Config != nil && ins.Config.Labels[LabelSandboxWorkspace] == string(core.SandboxWorkspaceReadOnly)
	if (req.GetOp() == "write" || req.GetOp() == "delete") && wsRO &&
		(p == SandboxHomeDir || strings.HasPrefix(p, SandboxHomeDir+"/")) {
		return nil, invalid("workspace /home/user is read-only")
	}
	var red *redact.Redactor
	if req.GetOp() == "read" {
		red = r.sandboxRedactor(req.GetSandboxId(), ins, nil)
	}
	return execSandboxFileOpWithRedactorRO(ctx, r.cli, ins.ID, req.GetOp(), p, req.GetData(), req.GetMode(), depth, red, wsRO)
}

// resolveSandboxCanonicalPath resolves symlinks in p via readlink -f (which accepts "--" in both
// GNU coreutils and BusyBox), falling back to realpath without "--" (safe since p is validated as
// an absolute path starting with '/') if readlink is absent. Because both readlink -f and realpath
// exit 0 for a non-existent leaf under an existing parent, it confirms existence via lstat
// (stat -c %F --) for confined paths while immediately returning out-of-bounds canonical targets so
// callers still reject symlink escapes to non-existent external paths.
func resolveSandboxCanonicalPath(ctx context.Context, cli ExecClient, containerID, p string) (canon, ftype string, exists bool, err error) {
	out, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"readlink", "-f", "--", p}, nil, 8<<10)
	if err != nil {
		return "", "", false, err
	}
	if code == 126 || code == 127 {
		out, code, err = execIO(ctx, cli, containerID, SandboxUser, []string{"realpath", p}, nil, 8<<10)
		if err != nil {
			return "", "", false, err
		}
		if code == 126 || code == 127 {
			return "", "", false, ErrSandboxUtilityMissing
		}
	}
	if code != 0 {
		return "", "", false, nil
	}
	s := strings.TrimSuffix(string(out), "\n")
	if s == "" || strings.ContainsAny(s, "\x00\r\n") || !path.IsAbs(s) || path.Clean(s) != s {
		return "", "", false, invalid("canonical path %q is invalid", s)
	}
	if !isConfinedSandboxPath(s) {
		return s, "", true, nil
	}
	ft, ok, err := statSandboxFileType(ctx, cli, containerID, s)
	if err != nil {
		return "", "", false, err
	}
	if !ok {
		return "", "", false, nil
	}
	return s, ft, true, nil
}

func statSandboxFileType(ctx context.Context, cli ExecClient, containerID, p string) (ftype string, exists bool, err error) {
	// stat without -L uses lstat: never follows symlinks and never opens FIFOs.
	out, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"stat", "-c", "%F", "--", p}, nil, 4<<10)
	if err != nil {
		return "", false, err
	}
	if code == 126 || code == 127 {
		return "", false, ErrSandboxUtilityMissing
	}
	if code != 0 {
		return "", false, nil
	}
	return strings.ToLower(strings.TrimSpace(string(out))), true, nil
}

func isRegularFileType(ftype string) bool {
	return ftype == "regular file" || ftype == "regular empty file"
}

// resolveNearestConfinedAncestor walks upward from dir (within /home/user or /tmp) until an
// existing directory is found, verifies its canonical path stays confined, and returns
// (canonAncestor, remainingRelativeSuffix, nil).
func resolveNearestConfinedAncestor(ctx context.Context, cli ExecClient, containerID, dir string) (string, string, error) {
	cur := dir
	var missing []string
	for steps := 0; steps < 64 && isConfinedSandboxPath(cur); steps++ {
		canon, ftype, exists, err := resolveSandboxCanonicalPath(ctx, cli, containerID, cur)
		if err != nil {
			return "", "", err
		}
		if exists {
			if !isConfinedSandboxPath(canon) {
				return "", "", invalid("path %q resolves outside allowed sandbox directories", dir)
			}
			if ftype != "directory" {
				return "", "", invalid("parent path %q is not a directory (%s)", cur, ftype)
			}
			for i, j := 0, len(missing)-1; i < j; i, j = i+1, j-1 {
				missing[i], missing[j] = missing[j], missing[i]
			}
			return canon, strings.Join(missing, "/"), nil
		}
		if cur == SandboxHomeDir || cur == "/tmp" {
			return "", "", invalid("sandbox base directory %q does not exist", cur)
		}
		missing = append(missing, path.Base(cur))
		cur = path.Dir(cur)
	}
	return "", "", invalid("path %q resolves outside allowed sandbox directories", dir)
}

func execSandboxFileOp(ctx context.Context, cli ExecClient, containerID, op, p string, data []byte, mode int32, depth int) (*agentpb.SandboxFileResult, error) {
	return execSandboxFileOpWithRedactor(ctx, cli, containerID, op, p, data, mode, depth, nil)
}

func execSandboxFileOpWithRedactor(ctx context.Context, cli ExecClient, containerID, op, p string, data []byte, mode int32, depth int, red *redact.Redactor) (*agentpb.SandboxFileResult, error) {
	return execSandboxFileOpWithRedactorRO(ctx, cli, containerID, op, p, data, mode, depth, red, false)
}

func execSandboxFileOpWithRedactorRO(ctx context.Context, cli ExecClient, containerID, op, p string, data []byte, mode int32, depth int, red *redact.Redactor, wsReadOnly bool) (*agentpb.SandboxFileResult, error) {
	switch op {
	case "read":
		canon, ftype, exists, err := resolveSandboxCanonicalPath(ctx, cli, containerID, p)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("read %s failed (not found)", p)
		}
		if !isStrictChildSandboxPath(canon) {
			return nil, invalid("path %q resolves outside allowed sandbox directories", p)
		}
		if !isRegularFileType(ftype) {
			return nil, invalid("refusing to read non-regular file %q (%s)", p, ftype)
		}
		// Prefer dd with O_NOFOLLOW|O_NONBLOCK (GNU coreutils); fall back to cat only after
		// re-verifying regular-file status (BusyBox dd does not support iflag=).
		out, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"dd", "if=" + canon, "iflag=nofollow,nonblock", "status=none"}, nil, core.MaxSandboxFileBytes)
		if errors.Is(err, errExecOutput) {
			return nil, fmt.Errorf("file exceeds maximum read size of %d bytes", core.MaxSandboxFileBytes)
		}
		if err != nil {
			return nil, err
		}
		if code != 0 {
			ftype2, exists2, serr := statSandboxFileType(ctx, cli, containerID, canon)
			if serr != nil {
				return nil, serr
			}
			if !exists2 {
				return nil, fmt.Errorf("read %s failed (not found)", p)
			}
			if !isRegularFileType(ftype2) {
				return nil, invalid("refusing to read non-regular file %q (%s)", p, ftype2)
			}
			out, code, err = execIO(ctx, cli, containerID, SandboxUser, []string{"cat", "--", canon}, nil, core.MaxSandboxFileBytes)
			if errors.Is(err, errExecOutput) {
				return nil, fmt.Errorf("file exceeds maximum read size of %d bytes", core.MaxSandboxFileBytes)
			}
			if err != nil {
				return nil, err
			}
			if code == 126 || code == 127 {
				return nil, ErrSandboxUtilityMissing
			}
			if code != 0 {
				return nil, fmt.Errorf("read %s failed (exit %d)", p, code)
			}
		}
		if red != nil && !red.Empty() {
			out = red.Redact(out)
		}
		return &agentpb.SandboxFileResult{Data: out, Size: int64(len(out))}, nil

	case "write":
		perm := int64(mode) & 0o777
		if perm == 0 {
			perm = 0o644
		}
		dir := path.Dir(p)
		canonAnc, rel, err := resolveNearestConfinedAncestor(ctx, cli, containerID, dir)
		if err != nil {
			return nil, err
		}
		canonDir := canonAnc
		if rel != "" {
			wantDir := path.Join(canonAnc, rel)
			if !isConfinedSandboxPath(wantDir) {
				return nil, invalid("parent path %q resolves outside allowed sandbox directories", dir)
			}
			if wsReadOnly && sandboxPathUnderHome(wantDir) {
				return nil, invalid("workspace /home/user is read-only")
			}
			_, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"mkdir", "-p", "--", wantDir}, nil, 64<<10)
			if err != nil {
				return nil, err
			}
			if code == 126 || code == 127 {
				return nil, ErrSandboxUtilityMissing
			}
			if code != 0 {
				return nil, fmt.Errorf("mkdir %s failed (exit %d)", dir, code)
			}
			resolvedDir, ftype, exists, err := resolveSandboxCanonicalPath(ctx, cli, containerID, wantDir)
			if err != nil {
				return nil, err
			}
			if !exists || !isConfinedSandboxPath(resolvedDir) {
				return nil, invalid("parent path %q resolves outside allowed sandbox directories", dir)
			}
			if ftype != "directory" {
				return nil, invalid("parent path %q is not a directory (%s)", dir, ftype)
			}
			canonDir = resolvedDir
		}

		target := path.Join(canonDir, path.Base(p))
		if !isStrictChildSandboxPath(target) {
			return nil, invalid("write path %q resolves outside allowed sandbox directories", p)
		}
		if wsReadOnly && sandboxPathUnderHome(target) {
			return nil, invalid("workspace /home/user is read-only")
		}
		// Reject existing leaf symlinks, FIFOs, sockets, directories, and device nodes BEFORE writing.
		if ftype, exists, err := statSandboxFileType(ctx, cli, containerID, target); err != nil {
			return nil, err
		} else if exists && !isRegularFileType(ftype) {
			return nil, invalid("refusing to write to non-regular file target %q (%s)", p, ftype)
		}

		var tmpRand [8]byte
		_, _ = rand.Read(tmpRand[:])
		tmpName := ".berth-tmp-" + hex.EncodeToString(tmpRand[:])
		tmpPath := path.Join(canonDir, tmpName)

		var arch bytes.Buffer
		tw := tar.NewWriter(&arch)
		if err := tw.WriteHeader(&tar.Header{
			Name:     tmpName,
			Mode:     perm,
			Uid:      1000,
			Gid:      1000,
			Size:     int64(len(data)),
			ModTime:  time.Now(),
			Typeflag: tar.TypeReg,
		}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
		if err := tw.Close(); err != nil {
			return nil, err
		}
		_, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"tar", "-x", "-f", "-", "-C", canonDir}, &arch, 64<<10)
		if err != nil {
			return nil, err
		}
		if code == 127 {
			// Fallback when the image lacks tar: write to fresh temp file via dd + chmod.
			_, code, err = execIO(ctx, cli, containerID, SandboxUser, []string{"dd", "of=" + tmpPath, "status=none"}, bytes.NewReader(data), 64<<10)
			if err != nil {
				_, _, _ = execIO(context.WithoutCancel(ctx), cli, containerID, SandboxUser, []string{"rm", "-f", "--", tmpPath}, nil, 4<<10)
				return nil, err
			}
			if code == 126 || code == 127 {
				return nil, ErrSandboxUtilityMissing
			}
			if code != 0 {
				_, _, _ = execIO(context.WithoutCancel(ctx), cli, containerID, SandboxUser, []string{"rm", "-f", "--", tmpPath}, nil, 4<<10)
				return nil, fmt.Errorf("write %s failed (exit %d)", p, code)
			}
			_, _, _ = execIO(ctx, cli, containerID, SandboxUser, []string{"chmod", fmt.Sprintf("%04o", perm), "--", tmpPath}, nil, 4<<10)
		} else if code != 0 {
			_, _, _ = execIO(context.WithoutCancel(ctx), cli, containerID, SandboxUser, []string{"rm", "-f", "--", tmpPath}, nil, 4<<10)
			return nil, fmt.Errorf("write %s failed (exit %d)", p, code)
		}
		// Atomically rename temp file onto target via mv -f -T (never follows a leaf symlink
		// and refuses moving into a directory).
		_, code, err = execIO(ctx, cli, containerID, SandboxUser, []string{"mv", "-f", "-T", "--", tmpPath, target}, nil, 64<<10)
		if err == nil && code != 0 && code != 126 && code != 127 {
			// Fallback for minimal mv without -T only after re-verifying target is not a directory/symlink.
			if ftype, exists, serr := statSandboxFileType(ctx, cli, containerID, target); serr == nil && (!exists || isRegularFileType(ftype)) {
				_, code, err = execIO(ctx, cli, containerID, SandboxUser, []string{"mv", "-f", "--", tmpPath, target}, nil, 64<<10)
			}
		}
		if err != nil || code != 0 {
			_, _, _ = execIO(context.WithoutCancel(ctx), cli, containerID, SandboxUser, []string{"rm", "-f", "--", tmpPath}, nil, 4<<10)
			if err != nil {
				return nil, err
			}
			if code == 126 || code == 127 {
				return nil, ErrSandboxUtilityMissing
			}
			return nil, fmt.Errorf("write %s failed (exit %d)", p, code)
		}
		return &agentpb.SandboxFileResult{Size: int64(len(data))}, nil

	case "list":
		canon, ftype, exists, err := resolveSandboxCanonicalPath(ctx, cli, containerID, p)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("list %s failed (not found)", p)
		}
		if !isConfinedSandboxPath(canon) {
			return nil, invalid("path %q resolves outside allowed sandbox directories", p)
		}
		if ftype != "directory" {
			return nil, invalid("list path %q is not a directory (%s)", p, ftype)
		}
		return execSandboxListFiles(ctx, cli, containerID, canon, depth)

	case "delete":
		dir := path.Dir(p)
		canonDir, _, exists, err := resolveSandboxCanonicalPath(ctx, cli, containerID, dir)
		if err != nil {
			return nil, err
		}
		if !exists {
			// Still verify nearest existing ancestor is confined (rejects /home/user/link_to_etc/nonexistent/x).
			if _, _, ancErr := resolveNearestConfinedAncestor(ctx, cli, containerID, dir); ancErr != nil {
				return nil, ancErr
			}
			return &agentpb.SandboxFileResult{}, nil
		}
		if !isConfinedSandboxPath(canonDir) {
			return nil, invalid("parent path %q resolves outside allowed sandbox directories", dir)
		}
		target := path.Join(canonDir, path.Base(p))
		if !isStrictChildSandboxPath(target) {
			return nil, invalid("delete path %q resolves outside allowed sandbox directories", p)
		}
		if wsReadOnly && sandboxPathUnderHome(target) {
			return nil, invalid("workspace /home/user is read-only")
		}
		// Reject deleting symlinks pointing outside /home/user or /tmp (C5).
		if canonTarget, _, targetExists, err := resolveSandboxCanonicalPath(ctx, cli, containerID, target); err != nil {
			return nil, err
		} else if targetExists && !isStrictChildSandboxPath(canonTarget) {
			return nil, invalid("path %q resolves outside allowed sandbox directories", p)
		} else if targetExists && wsReadOnly && sandboxPathUnderHome(canonTarget) {
			return nil, invalid("workspace /home/user is read-only")
		}
		_, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"rm", "-rf", "--", target}, nil, 64<<10)
		if err != nil {
			return nil, err
		}
		if code == 126 || code == 127 {
			return nil, ErrSandboxUtilityMissing
		}
		if code != 0 {
			return nil, fmt.Errorf("delete %s failed (exit %d)", p, code)
		}
		return &agentpb.SandboxFileResult{}, nil
	}
	return nil, invalid("unsupported file op %q", op)
}

func execSandboxListFiles(ctx context.Context, cli ExecClient, containerID, p string, depth int) (*agentpb.SandboxFileResult, error) {
	// Tier 1: GNU find -printf (Ubuntu, Debian, Python-slim, Node-slim, Rust-slim, Bun-slim).
	// Escape sequences \t and \0 are interpreted by GNU find itself (no shell, no NUL in argv).
	maxListBytes := sandboxMaxListBytes
	out, code, err := execIO(ctx, cli, containerID, SandboxUser,
		[]string{"find", p, "-maxdepth", strconv.Itoa(depth), "-mindepth", "1", "-printf", `%y\t%s\t%m\t%T@\t%p\0`},
		nil, maxListBytes)
	if (err == nil && code == 0) || errors.Is(err, errExecOutput) {
		over := errors.Is(err, errExecOutput)
		if over {
			// L1: drop any partial trailing record after the last NUL delimiter and mark Truncated.
			if idx := bytes.LastIndexByte(out, 0); idx >= 0 {
				out = out[:idx+1]
			} else {
				out = nil
			}
		}
		entries, truncated := parseFindPrintf(out, sandboxMaxListEntries)
		return &agentpb.SandboxFileResult{Entries: entries, Size: int64(len(entries)), Truncated: truncated || over}, nil
	}
	if code == 126 || code == 127 {
		// Fall through to ls if find itself is missing.
		if depth == 1 {
			return execSandboxListLS(ctx, cli, containerID, p)
		}
		return nil, ErrSandboxUtilityMissing
	}

	// Tier 2: BusyBox/Alpine find + stat -c (both argv-only, zero shell).
	out, code, err = execIO(ctx, cli, containerID, SandboxUser,
		[]string{"find", p, "-maxdepth", strconv.Itoa(depth), "-mindepth", "1"},
		nil, maxListBytes)
	if err != nil && !errors.Is(err, errExecOutput) {
		return nil, err
	}
	if code != 0 && !errors.Is(err, errExecOutput) {
		// Older BusyBox without -mindepth: filter out root path ourselves.
		out, code, err = execIO(ctx, cli, containerID, SandboxUser,
			[]string{"find", p, "-maxdepth", strconv.Itoa(depth)},
			nil, maxListBytes)
		if err != nil && !errors.Is(err, errExecOutput) {
			return nil, err
		}
		if code == 126 || code == 127 {
			return nil, ErrSandboxUtilityMissing
		}
		if code != 0 && !errors.Is(err, errExecOutput) {
			if depth == 1 {
				return execSandboxListLS(ctx, cli, containerID, p)
			}
			return nil, fmt.Errorf("list %s failed (exit %d)", p, code)
		}
	}

	var paths []string
	truncated := errors.Is(err, errExecOutput)
	if truncated {
		// L1: discard any partial trailing line cut mid-path by the byte cap.
		if idx := bytes.LastIndexByte(out, '\n'); idx >= 0 {
			out = out[:idx]
		} else {
			out = nil
		}
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || line == p {
			continue
		}
		if len(paths) >= sandboxMaxListEntries {
			truncated = true
			break
		}
		paths = append(paths, line)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return &agentpb.SandboxFileResult{Truncated: truncated}, nil
	}

	// Stat in chunks of 200 paths so we never exceed ARG_MAX.
	var entries []*agentpb.SandboxFileEntry
	statOK := true
	for off := 0; off < len(paths); off += 200 {
		end := min(len(paths), off+200)
		argv := append([]string{"stat", "-c", "%F\t%s\t%a\t%Y\t%n", "--"}, paths[off:end]...)
		sout, scode, serr := execIO(ctx, cli, containerID, SandboxUser, argv, nil, maxListBytes)
		if serr != nil || scode != 0 {
			statOK = false
			break
		}
		entries = append(entries, parseStatOutput(sout)...)
	}
	if statOK {
		return &agentpb.SandboxFileResult{Entries: entries, Size: int64(len(entries)), Truncated: truncated}, nil
	}
	// Fallback: return paths discovered by find without stat metadata.
	entries = make([]*agentpb.SandboxFileEntry, 0, len(paths))
	for _, fp := range paths {
		entries = append(entries, &agentpb.SandboxFileEntry{Name: path.Base(fp), Path: fp})
	}
	return &agentpb.SandboxFileResult{Entries: entries, Size: int64(len(entries)), Truncated: truncated}, nil
}

func execSandboxListLS(ctx context.Context, cli ExecClient, containerID, p string) (*agentpb.SandboxFileResult, error) {
	out, code, err := execIO(ctx, cli, containerID, SandboxUser, []string{"ls", "-la", "--", p}, nil, min(sandboxMaxListBytes, 1<<20))
	over := errors.Is(err, errExecOutput)
	if err != nil && !over {
		return nil, err
	}
	if over {
		if idx := bytes.LastIndexByte(out, '\n'); idx >= 0 {
			out = out[:idx]
		} else {
			out = nil
		}
	} else {
		if code == 126 || code == 127 {
			return nil, ErrSandboxUtilityMissing
		}
		if code != 0 {
			return nil, fmt.Errorf("list %s failed (exit %d)", p, code)
		}
	}
	entries, truncated := parseLSOutput(p, out, sandboxMaxListEntries)
	return &agentpb.SandboxFileResult{Entries: entries, Size: int64(len(entries)), Truncated: truncated || over}, nil
}

func parseFindPrintf(raw []byte, limit int) ([]*agentpb.SandboxFileEntry, bool) {
	var out []*agentpb.SandboxFileEntry
	truncated := false
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		fields := strings.SplitN(string(rec), "\t", 5)
		if len(fields) != 5 {
			continue
		}
		if len(out) >= limit {
			truncated = true
			break
		}
		size, _ := strconv.ParseInt(fields[1], 10, 64)
		var mtime int64
		if f, err := strconv.ParseFloat(fields[3], 64); err == nil {
			mtime = int64(f)
		}
		fp := fields[4]
		out = append(out, &agentpb.SandboxFileEntry{
			Name:        path.Base(fp),
			Path:        fp,
			IsDir:       fields[0] == "d",
			Size:        size,
			Mode:        fields[2],
			ModTimeUnix: mtime,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, truncated
}

func parseStatOutput(raw []byte) []*agentpb.SandboxFileEntry {
	var out []*agentpb.SandboxFileEntry
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 5)
		if len(fields) != 5 {
			continue
		}
		size, _ := strconv.ParseInt(fields[1], 10, 64)
		mtime, _ := strconv.ParseInt(fields[3], 10, 64)
		fp := fields[4]
		out = append(out, &agentpb.SandboxFileEntry{
			Name:        path.Base(fp),
			Path:        fp,
			IsDir:       strings.Contains(strings.ToLower(fields[0]), "directory"),
			Size:        size,
			Mode:        fields[2],
			ModTimeUnix: mtime,
		})
	}
	return out
}

func parseLSOutput(base string, raw []byte, limit int) ([]*agentpb.SandboxFileEntry, bool) {
	var out []*agentpb.SandboxFileEntry
	truncated := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "total ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 9 {
			continue
		}
		name := strings.Join(fields[8:], " ")
		if name == "." || name == ".." {
			continue
		}
		if len(out) >= limit {
			truncated = true
			break
		}
		size, _ := strconv.ParseInt(fields[4], 10, 64)
		out = append(out, &agentpb.SandboxFileEntry{
			Name:  name,
			Path:  path.Join(base, name),
			IsDir: strings.HasPrefix(fields[0], "d"),
			Size:  size,
			Mode:  fields[0],
		})
	}
	return out, truncated
}

// ---------- P1b Image Pre-pull & Opt-In Warm Pool ----------

func canClaimWarm(req *agentpb.CreateSandbox, cpuMilli, memMB, diskMB, pids int, netMode string) bool {
	if netMode != string(core.SandboxNetworkIsolated) {
		return false
	}
	if req.GetStorageMode() == string(core.SandboxStorageVolume) ||
		req.GetWorkspaceMode() == string(core.SandboxWorkspaceReadOnly) ||
		req.GetPersistent() || req.GetNestedSandbox() {
		return false
	}
	if !req.GetReadonlyRootfs() || len(req.GetEnv()) > 0 || req.GetRegistryAuth() != nil {
		return false
	}
	return cpuMilli > 0 && memMB > 0 && diskMB > 0 && pids > 0
}

func warmLabelInt(labels map[string]string, key string, def int) int {
	if s := labels[key]; s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func sandboxRuntimeLabel(runtime string) string {
	if runtime == RuntimeGVisor {
		return RuntimeGVisor
	}
	return "standard"
}

func (r *Runtime) claimWarmContainer(ctx context.Context, req *agentpb.CreateSandbox, wantRuntime string) (string, bool) {
	r.warmClaimMu.Lock()
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("label", LabelSandboxWarm+"=1").Add("status", "running"),
	})
	if err != nil || len(list.Items) == 0 {
		r.warmClaimMu.Unlock()
		return "", false
	}
	wantImg := NormalizeImageRef(req.GetImage())
	wantRTLabel := sandboxRuntimeLabel(wantRuntime)
	wantCPU := int(req.GetCpuMilli())
	if wantCPU == 0 {
		wantCPU = core.DefaultSandboxCPUMilli
	}
	wantMem := int(req.GetMemoryMb())
	if wantMem == 0 {
		wantMem = core.DefaultSandboxMemoryMB
	}
	wantDisk := int(req.GetDiskMb())
	if wantDisk == 0 {
		wantDisk = min(core.DefaultSandboxDiskMB, core.MaxSandboxTmpfsDiskMB(wantMem))
	}
	wantPids := int(req.GetPidsLimit())
	if wantPids == 0 {
		wantPids = core.DefaultSandboxPids
	}
	for _, c := range list.Items {
		name := strings.TrimPrefix(firstName(c.Names), "/")
		// Only unclaimed warm containers (berth-sbx-warm-*) are ever eligible.
		if !strings.HasPrefix(name, SandboxWarmNamePrefix) {
			continue
		}
		if NormalizeImageRef(c.Labels[LabelImageRef]) != wantImg {
			continue
		}
		if rtLbl := c.Labels[LabelSandboxRuntime]; rtLbl != "" && rtLbl != wantRTLabel {
			continue
		}
		if warmLabelInt(c.Labels, LabelSandboxCPU, core.DefaultSandboxCPUMilli) != wantCPU ||
			warmLabelInt(c.Labels, LabelSandboxMem, core.DefaultSandboxMemoryMB) != wantMem ||
			warmLabelInt(c.Labels, LabelSandboxDisk, core.DefaultSandboxDiskMB) != wantDisk ||
			warmLabelInt(c.Labels, LabelSandboxPids, core.DefaultSandboxPids) != wantPids {
			continue
		}
		if wantRuntime != "" {
			gotRT, err := r.containerRuntime(ctx, c.ID)
			if err != nil || gotRT != wantRuntime {
				continue
			}
		} else {
			gotRT, err := r.containerRuntime(ctx, c.ID)
			if err == nil && gotRT == RuntimeGVisor {
				continue
			}
		}
		newName := claimedWarmName(req.GetOrgId(), req.GetSandboxId(), req.GetHardDeadlineUnix())
		if _, err := r.cli.ContainerRename(ctx, c.ID, client.ContainerRenameOptions{NewName: newName}); err != nil {
			continue
		}
		r.warmMu.Lock()
		if r.warmClaims == nil {
			r.warmClaims = map[string]warmClaim{}
		}
		r.warmClaims[req.GetSandboxId()] = warmClaim{
			containerID:  c.ID,
			orgID:        req.GetOrgId(),
			deadlineUnix: req.GetHardDeadlineUnix(),
		}
		r.warmMu.Unlock()
		r.warmClaimMu.Unlock()
		r.scheduleWarmReplenish()
		return c.ID, true
	}
	r.warmClaimMu.Unlock()
	return "", false
}

type warmSpecKey struct {
	normImg  string
	cpuMilli int
	memMB    int
	diskMB   int
	pids     int
}

type warmPoolTarget struct {
	raw      string
	count    int
	cpuMilli int
	memMB    int
	diskMB   int
	pids     int
}

func (t warmPoolTarget) key() warmSpecKey {
	return warmSpecKey{
		normImg:  NormalizeImageRef(t.raw),
		cpuMilli: t.cpuMilli,
		memMB:    t.memMB,
		diskMB:   t.diskMB,
		pids:     t.pids,
	}
}

func normalizeWarmTarget(img string, count, cpuMilli, memMB, diskMB, pids int) (warmPoolTarget, error) {
	if err := checkImageRef(img); err != nil {
		return warmPoolTarget{}, err
	}
	if cpuMilli == 0 {
		cpuMilli = core.DefaultSandboxCPUMilli
	}
	if cpuMilli < core.MinSandboxCPUMilli || cpuMilli > core.MaxSandboxCPUMilliLimit {
		return warmPoolTarget{}, invalid("warm target cpu_milli %d out of range [%d,%d]", cpuMilli, core.MinSandboxCPUMilli, core.MaxSandboxCPUMilliLimit)
	}
	if memMB == 0 {
		memMB = core.DefaultSandboxMemoryMB
	}
	if memMB < core.MinSandboxMemoryMB || memMB > core.MaxSandboxMemoryMBLimit {
		return warmPoolTarget{}, invalid("warm target memory_mb %d out of range [%d,%d]", memMB, core.MinSandboxMemoryMB, core.MaxSandboxMemoryMBLimit)
	}
	if diskMB == 0 {
		diskMB = min(core.DefaultSandboxDiskMB, core.MaxSandboxTmpfsDiskMB(memMB))
	}
	if diskMB < core.MinSandboxDiskMB || diskMB > core.MaxSandboxDiskMBLimit {
		return warmPoolTarget{}, invalid("warm target disk_mb %d out of range [%d,%d]", diskMB, core.MinSandboxDiskMB, core.MaxSandboxDiskMBLimit)
	}
	if diskMB > memMB {
		return warmPoolTarget{}, invalid("warm target tmpfs disk_mb %d exceeds memory_mb %d", diskMB, memMB)
	}
	if pids == 0 {
		pids = core.DefaultSandboxPids
	}
	if pids < core.MinSandboxPids || pids > core.MaxSandboxPids {
		return warmPoolTarget{}, invalid("warm target pids_limit %d out of range [%d,%d]", pids, core.MinSandboxPids, core.MaxSandboxPids)
	}
	return warmPoolTarget{
		raw:      img,
		count:    min(count, sandboxMaxWarmPerImage),
		cpuMilli: cpuMilli,
		memMB:    memMB,
		diskMB:   diskMB,
		pids:     pids,
	}, nil
}

func (r *Runtime) scheduleWarmReplenish() {
	r.warmReplenishMu.Lock()
	defer r.warmReplenishMu.Unlock()
	if r.warmReplenishClosed || r.lastWarmSync == nil {
		return
	}
	if r.warmReplenishTimer != nil {
		r.warmReplenishTimer.Reset(warmReplenishDebounce)
		return
	}
	r.warmReplenishTimer = time.AfterFunc(warmReplenishDebounce, func() {
		r.warmReplenishMu.Lock()
		r.warmReplenishTimer = nil
		if r.warmReplenishClosed || r.lastWarmSync == nil {
			r.warmReplenishMu.Unlock()
			return
		}
		if r.warmReplenishCtx == nil {
			r.warmReplenishCtx, r.warmReplenishCancel = context.WithCancel(context.Background())
		}
		ctx, cancel := context.WithTimeout(r.warmReplenishCtx, 2*time.Minute)
		r.warmReplenishMu.Unlock()
		defer cancel()

		r.warmSyncMu.Lock()
		defer r.warmSyncMu.Unlock()
		// Read the spec only now: a panel sync may have replaced it while this run waited.
		r.warmReplenishMu.Lock()
		spec := proto.Clone(r.lastWarmSync).(*agentpb.SandboxPoolSync)
		r.warmReplenishMu.Unlock()
		_ = r.syncSandboxPoolLocked(ctx, spec)
	})
}

func (r *Runtime) stopWarmReplenish() {
	r.warmReplenishMu.Lock()
	r.warmReplenishClosed = true
	if r.warmReplenishTimer != nil {
		r.warmReplenishTimer.Stop()
		r.warmReplenishTimer = nil
	}
	cancel := r.warmReplenishCancel
	r.warmReplenishMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// SyncSandboxPool pulls pre-pull images (0 RAM) and reconciles opt-in warm empty containers.
// Warm containers default to 0; excess, unlisted, or runtime-mismatched warm containers are force-removed (L2).
// Never holds r.warmMu across network image pulls or container creation so sandbox lifecycle
// operations on the node are never stalled by warm-pool maintenance.
func (r *Runtime) SyncSandboxPool(ctx context.Context, req *agentpb.SandboxPoolSync) error {
	if req != nil {
		r.warmReplenishMu.Lock()
		if !r.warmReplenishClosed {
			r.lastWarmSync = proto.Clone(req).(*agentpb.SandboxPoolSync)
		}
		r.warmReplenishMu.Unlock()
	}
	r.warmSyncMu.Lock()
	defer r.warmSyncMu.Unlock()
	return r.syncSandboxPoolLocked(ctx, req)
}

// syncSandboxPoolLocked is SyncSandboxPool for a caller that holds warmSyncMu.
func (r *Runtime) syncSandboxPoolLocked(ctx context.Context, req *agentpb.SandboxPoolSync) error {
	var errs []error

	// 1. Pre-pull requested public template images into the image store + pull ledger.
	seenPull := map[string]bool{}
	for _, img := range req.GetPrepullImages() {
		if img == "" || seenPull[img] || isLocalBuild(img) {
			continue
		}
		seenPull[img] = true
		if err := r.prepullPublicImage(ctx, img); err != nil {
			errs = append(errs, fmt.Errorf("prepull %s: %w", img, err))
		}
	}

	// 2. Validate desired warm pool targets (supporting typed WarmTargets with template resource
	// specs as well as legacy WarmPool image->count entries) and pre-pull all warm images BEFORE
	// acquiring any warm pool lock so network pulls never block sandbox create/destroy/reap.
	wantBySpec := map[warmSpecKey]warmPoolTarget{}
	coveredImages := map[string]bool{}
	for _, wt := range req.GetWarmTargets() {
		img := wt.GetImage()
		if img == "" || wt.GetCount() <= 0 || isLocalBuild(img) {
			continue
		}
		t, err := normalizeWarmTarget(img, int(wt.GetCount()), int(wt.GetCpuMilli()), int(wt.GetMemoryMb()), int(wt.GetDiskMb()), int(wt.GetPidsLimit()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		k := t.key()
		if prev, exists := wantBySpec[k]; exists {
			t.count = min(prev.count+t.count, sandboxMaxWarmPerImage)
		}
		wantBySpec[k] = t
		coveredImages[k.normImg] = true
	}
	for img, n := range req.GetWarmPool() {
		if img == "" || n <= 0 || isLocalBuild(img) {
			continue
		}
		if coveredImages[NormalizeImageRef(img)] {
			continue
		}
		t, err := normalizeWarmTarget(img, int(n), 0, 0, 0, 0)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		wantBySpec[t.key()] = t
	}

	runtime := ""
	if req.GetUseRunsc() {
		ok, err := r.hasRunsc(ctx)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !ok && len(wantBySpec) > 0 {
			return errors.Join(append(errs, errors.New("runsc requested for warm pool but gVisor is unavailable"))...)
		}
		runtime = RuntimeGVisor
	}
	wantRTLabel := sandboxRuntimeLabel(runtime)

	pulledImg := map[string]bool{}
	for k, want := range wantBySpec {
		if pulledImg[k.normImg] {
			continue
		}
		if err := r.prepullPublicImage(ctx, want.raw); err != nil {
			errs = append(errs, fmt.Errorf("warm pool image %s: %w", want.raw, err))
			continue
		}
		pulledImg[k.normImg] = true
	}

	// 3. Reconcile existing warm containers and compute deficits without holding r.warmMu.
	needBySpec, err := r.reconcileWarmPool(ctx, wantBySpec, runtime, wantRTLabel)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	// 4. Create missing warm containers WITHOUT holding r.warmMu or r.warmClaimMu across Docker I/O.
	for k, need := range needBySpec {
		if need <= 0 || !pulledImg[k.normImg] {
			continue
		}
		want := wantBySpec[k]
		for range need {
			id, err := r.createWarmContainerForSpec(ctx, want, runtime)
			if err != nil {
				errs = append(errs, fmt.Errorf("create warm sandbox %s: %w", want.raw, err))
				break
			}
			r.trimSurplusWarm(ctx, id, k, wantRTLabel, want.count)
		}
	}
	return errors.Join(errs...)
}

func warmSpecOfContainer(labels map[string]string) warmSpecKey {
	return warmSpecKey{
		normImg:  NormalizeImageRef(labels[LabelImageRef]),
		cpuMilli: warmLabelInt(labels, LabelSandboxCPU, core.DefaultSandboxCPUMilli),
		memMB:    warmLabelInt(labels, LabelSandboxMem, core.DefaultSandboxMemoryMB),
		diskMB:   warmLabelInt(labels, LabelSandboxDisk, core.DefaultSandboxDiskMB),
		pids:     warmLabelInt(labels, LabelSandboxPids, core.DefaultSandboxPids),
	}
}

func (r *Runtime) reconcileWarmPool(ctx context.Context, wantBySpec map[warmSpecKey]warmPoolTarget, runtime, wantRTLabel string) (map[warmSpecKey]int, error) {
	r.warmClaimMu.Lock()
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelSandboxWarm+"=1"),
	})
	if err != nil {
		r.warmClaimMu.Unlock()
		return nil, fmt.Errorf("list warm sandboxes: %w", err)
	}

	have := map[warmSpecKey][]string{}
	var evict []string
	for _, c := range list.Items {
		name := strings.TrimPrefix(firstName(c.Names), "/")
		// Claimed containers belong to active sandboxes; never touch them here.
		if !strings.HasPrefix(name, SandboxWarmNamePrefix) {
			continue
		}
		sk := warmSpecOfContainer(c.Labels)
		want, ok := wantBySpec[sk]
		if !ok || c.State != container.StateRunning || len(have[sk]) >= want.count {
			evict = append(evict, c.ID)
			continue
		}
		// L2: evict any warm container whose runtime label does not match req.UseRunsc
		// (both runsc->standard and standard->runsc transitions, plus legacy unlabeled containers).
		if c.Labels[LabelSandboxRuntime] != wantRTLabel {
			evict = append(evict, c.ID)
			continue
		}
		if runtime != "" {
			if gotRT, err := r.containerRuntime(ctx, c.ID); err != nil || gotRT != runtime {
				evict = append(evict, c.ID)
				continue
			}
		} else {
			if gotRT, err := r.containerRuntime(ctx, c.ID); err == nil && gotRT == RuntimeGVisor {
				evict = append(evict, c.ID)
				continue
			}
		}
		have[sk] = append(have[sk], c.ID)
	}
	for _, id := range evict {
		_, _ = r.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	r.warmClaimMu.Unlock()

	needBySpec := make(map[warmSpecKey]int, len(wantBySpec))
	for sk, want := range wantBySpec {
		if need := want.count - len(have[sk]); need > 0 {
			needBySpec[sk] = need
		}
	}
	return needBySpec, nil
}

func (r *Runtime) trimSurplusWarm(ctx context.Context, createdID string, sk warmSpecKey, wantRTLabel string, wantCount int) {
	if createdID == "" || wantCount <= 0 {
		return
	}
	r.warmClaimMu.Lock()
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("label", LabelSandboxWarm+"=1").Add("status", "running"),
	})
	if err != nil {
		r.warmClaimMu.Unlock()
		return
	}
	count := 0
	stillUnclaimed := false
	for _, c := range list.Items {
		name := strings.TrimPrefix(firstName(c.Names), "/")
		if !strings.HasPrefix(name, SandboxWarmNamePrefix) {
			continue
		}
		if warmSpecOfContainer(c.Labels) != sk || c.Labels[LabelSandboxRuntime] != wantRTLabel {
			continue
		}
		count++
		if c.ID == createdID {
			stillUnclaimed = true
		}
	}
	removeSurplus := count > wantCount && stillUnclaimed
	if removeSurplus {
		_, _ = r.cli.ContainerRemove(ctx, createdID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	r.warmClaimMu.Unlock()
}

func (r *Runtime) prepullPublicImage(ctx context.Context, image string) error {
	if err := checkImageRef(image); err != nil {
		return err
	}
	unlock := r.pulls.lockImage(image)
	defer unlock()
	id, _, found, err := (cliImages{r}).inspectImage(ctx, image)
	if err != nil {
		return err
	}
	if found && r.pulls.allowed(id, imageOwner{}) {
		return nil
	}
	if err := r.pull(ctx, image, nil); err != nil {
		return err
	}
	id, _, found, err = (cliImages{r}).inspectImage(ctx, image)
	if err != nil || !found {
		return err
	}
	r.pulls.record(id, principalAnyone)
	return nil
}

func sandboxWarmCreateOptions(warmName, image, runtime string, podman bool, extra map[string]string) client.ContainerCreateOptions {
	return sandboxWarmCreateOptionsForSpec(
		warmName, image, runtime,
		core.DefaultSandboxCPUMilli, core.DefaultSandboxMemoryMB, core.DefaultSandboxDiskMB, core.DefaultSandboxPids,
		podman, extra,
	)
}

func sandboxWarmCreateOptionsForSpec(warmName, image, runtime string, cpuMilli, memMB, diskMB, pids int, podman bool, extra map[string]string) client.ContainerCreateOptions {
	labels := map[string]string{
		LabelManaged:        "1",
		LabelSandboxWarm:    "1",
		LabelImageRef:       image,
		LabelSandboxRuntime: sandboxRuntimeLabel(runtime),
		LabelSandboxCPU:     strconv.Itoa(cpuMilli),
		LabelSandboxMem:     strconv.Itoa(memMB),
		LabelSandboxDisk:    strconv.Itoa(diskMB),
		LabelSandboxPids:    strconv.Itoa(pids),
	}
	maps.Copy(labels, extra)

	pids64 := int64(pids)
	memBytes := int64(memMB) << 20
	tmpMB := min(256, max(32, diskMB/2))
	stopTimeout := sandboxStopWait

	return client.ContainerCreateOptions{
		Name: warmName,
		Config: &container.Config{
			Image:       image,
			User:        SandboxUser,
			WorkingDir:  SandboxHomeDir,
			Entrypoint:  append([]string(nil), SandboxKeepaliveCmd...),
			Env:         []string{"HOME=" + SandboxHomeDir, "TMPDIR=/tmp"},
			Labels:      labels,
			StopTimeout: &stopTimeout,
			Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		},
		HostConfig: &container.HostConfig{
			LogConfig:      logConfig(1 << 20),
			RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyDisabled},
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			Privileged:     false,
			ReadonlyRootfs: true,
			Runtime:        runtime,
			NetworkMode:    container.NetworkMode("none"),
			OomScoreAdj:    core.OOMScoreDisposable,
			Tmpfs: map[string]string{
				SandboxHomeDir: sandboxHomeTmpfsOpts(diskMB, podman),
				"/tmp":         fmt.Sprintf("rw,size=%dm,mode=1777,nodev,nosuid,exec", tmpMB),
			},
			Resources: container.Resources{
				NanoCPUs:   int64(cpuMilli) * 1_000_000,
				Memory:     memBytes,
				MemorySwap: memBytes,
				PidsLimit:  &pids64,
			},
		},
	}
}

func (r *Runtime) createWarmContainer(ctx context.Context, image, runtime string) (string, error) {
	return r.createWarmContainerForSpec(ctx, warmPoolTarget{
		raw:      image,
		cpuMilli: core.DefaultSandboxCPUMilli,
		memMB:    core.DefaultSandboxMemoryMB,
		diskMB:   core.DefaultSandboxDiskMB,
		pids:     core.DefaultSandboxPids,
	}, runtime)
}

func (r *Runtime) createWarmContainerForSpec(ctx context.Context, spec warmPoolTarget, runtime string) (string, error) {
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	warmName := SandboxWarmNamePrefix + hex.EncodeToString(suffix[:])

	image := spec.raw
	unlockImg := r.pulls.lockImage(image)
	_, imgLabels, found, err := (cliImages{r}).inspectImage(ctx, image)
	if err != nil {
		unlockImg()
		return "", err
	}
	if !found {
		unlockImg()
		return "", fmt.Errorf("warm pool image %s is not on this node", image)
	}
	if err := validateSandboxImageLabels(image, imgLabels, false); err != nil {
		unlockImg()
		return "", err
	}

	opts := sandboxWarmCreateOptionsForSpec(warmName, image, runtime, spec.cpuMilli, spec.memMB, spec.diskMB, spec.pids, r.engine.EngineKind() == engine.Podman, r.extra)
	r.engineLogConfig(opts.HostConfig)
	res, err := r.create(ctx, opts)
	unlockImg()
	if err != nil {
		return "", err
	}
	if err := r.checkRuntime(ctx, res.ID, runtime); err != nil {
		return "", err
	}
	preIns, err := r.cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{})
	if err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return "", fmt.Errorf("inspect warm sandbox container: %w", err)
	}
	if err := verifySandboxContainerLabels(preIns.Container, opts.Config.Labels); err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return "", err
	}
	if err := r.startContainer(ctx, res.ID); err != nil {
		_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return "", err
	}
	return res.ID, nil
}
