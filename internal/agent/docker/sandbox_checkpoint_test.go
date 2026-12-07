package docker

import (
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestSandboxCreateOptionsVolumeAndReadOnlyWorkspace(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// 1. Persistent named volume with read-only workspace (no host bind mount, no /home/user tmpfs).
	req := &agentpb.CreateSandbox{
		SandboxId:      "sbx_vol1",
		OrgId:          "org_a",
		Image:          "python:3.13-slim",
		CpuMilli:       1000,
		MemoryMb:       256,
		DiskMb:         4096,
		PidsLimit:      256,
		NetworkMode:    string(core.SandboxNetworkIsolated),
		ReadonlyRootfs: true,
		StorageMode:    string(core.SandboxStorageVolume),
		WorkspaceMode:  string(core.SandboxWorkspaceReadOnly),
		VolumeName:     "berth-sbx-orga-sbxvol1",
		Persistent:     true,
	}
	opts, err := sandboxCreateOptionsForAt(req, RuntimeGVisor, "", nil, now)
	if err != nil {
		t.Fatalf("sandboxCreateOptionsForAt volume: %v", err)
	}
	if _, hasHomeTmpfs := opts.HostConfig.Tmpfs[SandboxHomeDir]; hasHomeTmpfs {
		t.Fatalf("volume mode should not mount /home/user as tmpfs: %+v", opts.HostConfig.Tmpfs)
	}
	if len(opts.HostConfig.Mounts) != 1 {
		t.Fatalf("expected 1 named volume mount, got %+v", opts.HostConfig.Mounts)
	}
	m := opts.HostConfig.Mounts[0]
	if m.Type != mount.TypeVolume || m.Source != "berth-sbx-orga-sbxvol1" || m.Target != SandboxHomeDir || !m.ReadOnly {
		t.Fatalf("unexpected volume mount: %+v", m)
	}
	if opts.Config.Labels[LabelSandboxPersistent] != "1" || opts.Config.Labels[LabelSandboxWorkspace] != "read-only" {
		t.Fatalf("unexpected persistence/workspace labels: %+v", opts.Config.Labels)
	}

	// 2. Tmpfs read-only workspace sets ro option on /home/user tmpfs mount.
	reqRO := &agentpb.CreateSandbox{
		SandboxId:        "sbx_ro1",
		OrgId:            "org_a",
		Image:            "python:3.13-slim",
		CpuMilli:         1000,
		MemoryMb:         512,
		DiskMb:           256,
		PidsLimit:        256,
		NetworkMode:      string(core.SandboxNetworkIsolated),
		ReadonlyRootfs:   true,
		StorageMode:      string(core.SandboxStorageTmpfs),
		WorkspaceMode:    string(core.SandboxWorkspaceReadOnly),
		HardDeadlineUnix: now.Add(time.Hour).Unix(),
	}
	optsRO, err := sandboxCreateOptionsForAt(reqRO, RuntimeGVisor, "", nil, now)
	if err != nil {
		t.Fatalf("sandboxCreateOptionsForAt tmpfs ro: %v", err)
	}
	if !strings.HasPrefix(optsRO.HostConfig.Tmpfs[SandboxHomeDir], "ro,") {
		t.Fatalf("expected ro tmpfs for read-only workspace, got %q", optsRO.HostConfig.Tmpfs[SandboxHomeDir])
	}

	// 3. canClaimWarm refuses volume, read-only, and persistent sandboxes, while allowing non-default tmpfs specs.
	if canClaimWarm(req, 1000, 256, 4096, 256, "isolated") {
		t.Fatal("volume/persistent/read-only sandbox must never claim a warm container")
	}
	if !canClaimWarm(&agentpb.CreateSandbox{ReadonlyRootfs: true}, 2000, 1024, 512, 256, "isolated") {
		t.Fatal("expected non-default tmpfs isolated sandbox to be eligible for warm pool matching")
	}
}

func TestCPUSignatureNonEmpty(t *testing.T) {
	sig := CPUSignature()
	if !strings.Contains(sig, "/") {
		t.Fatalf("expected os/arch in CPUSignature, got %q", sig)
	}
}
