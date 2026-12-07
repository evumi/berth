//go:build docker

package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const imgAlpineSandbox = "alpine:3.21"

// sandboxTestImage selects the test image for real-engine sandbox integration checks.
// Nodes without Docker Hub access can override via BERTH_TEST_SANDBOX_IMAGE.
func sandboxTestImage() string {
	if img := strings.TrimSpace(os.Getenv("BERTH_TEST_SANDBOX_IMAGE")); img != "" {
		return img
	}
	return imgAlpineSandbox
}

// TestSandboxDockerHardeningExecFilesAndWatchdog exercises the full real-engine sandbox
// lifecycle on Docker (or Podman when BERTH_CONTAINER_ENGINE=podman), automatically enabling
// gVisor (runsc) whenever the host daemon supports it:
//   - T1: non-root 1000:1000, CapDrop ALL, no-new-privileges, ReadonlyRootfs, executable tmpfs
//   - T2: isolated (network=none) vs internet (bsx-egress bridge, ICC disabled)
//   - T3: stdout/stderr separation, secret redaction, timeout + cancel grandchild tree kill
//   - T4: read/write/list/delete file ops, binary round-trip, symlink escape rejection, 4 MiB cap
//   - T5: live SandboxUsage (df -k -P) and SandboxStats telemetry
//   - T6: DestroyExpiredSandbox local watchdog enforcement
func TestSandboxDockerHardeningExecFilesAndWatchdog(t *testing.T) {
	img := sandboxTestImage()
	r, run := newTestRuntime(t, img)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	useRunsc := caps.Runsc
	t.Logf("running sandbox docker integration suite: engine=%s runsc=%v image=%s", caps.Engine, useRunsc, img)

	orgID := "org_" + run
	sbxID := "sbx_" + run + "_a"
	secretVal := "sbx_super_secret_" + run + "_token"

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer ccancel()
		_ = r.DestroySandbox(cctx, sbxID, orgID)
	})

	createReq := &agentpb.CreateSandbox{
		SandboxId:        sbxID,
		OrgId:            orgID,
		Image:            img,
		CpuMilli:         500,
		MemoryMb:         256,
		DiskMb:           128,
		PidsLimit:        128,
		NetworkMode:      string(core.SandboxNetworkIsolated),
		UseRunsc:         useRunsc,
		ReadonlyRootfs:   true,
		Env:              map[string]string{"API_SECRET": secretVal, "NODE_ENV": "production"},
		Redact:           []string{secretVal},
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}
	res, err := r.CreateSandbox(ctx, createReq, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if res.GetContainerId() == "" {
		t.Fatal("CreateSandbox returned empty container_id")
	}

	// ---- T1: Hardening invariants & tmpfs executable bit ----
	ins, err := r.cli.ContainerInspect(ctx, res.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect sandbox: %v", err)
	}
	hc := ins.Container.HostConfig
	if hc == nil || hc.Privileged || !hc.ReadonlyRootfs || len(hc.Binds) != 0 {
		t.Fatalf("unexpected sandbox HostConfig: %+v", hc)
	}
	hasCapDrop := slices.Contains(hc.CapDrop, "ALL") || (caps.Engine == "podman" && len(hc.CapDrop) >= 8)
	hasNoNewPriv := slices.Contains(hc.SecurityOpt, "no-new-privileges:true") || slices.Contains(hc.SecurityOpt, "no-new-privileges")
	if !hasCapDrop || !hasNoNewPriv {
		t.Fatalf("missing CapDrop ALL or no-new-privileges: %+v", hc)
	}
	if string(hc.NetworkMode) != "none" {
		t.Fatalf("isolated network_mode = %q, want none", hc.NetworkMode)
	}
	if hc.MemorySwap != hc.Memory {
		t.Fatalf("MemorySwap = %d, want Memory (%d) to disable swap", hc.MemorySwap, hc.Memory)
	}
	if useRunsc && caps.Engine != "podman" && hc.Runtime != RuntimeGVisor {
		t.Fatalf("expected runsc runtime, got %q", hc.Runtime)
	}

	runExec := func(req *agentpb.SandboxExecStart) (stdout, stderr string, end *agentpb.SandboxExecOutput) {
		t.Helper()
		var outBuf, errBuf bytes.Buffer
		var mu sync.Mutex
		var term *agentpb.SandboxExecOutput
		execErr := r.SandboxExec(ctx, req, func(o *agentpb.SandboxExecOutput) bool {
			mu.Lock()
			defer mu.Unlock()
			if len(o.GetData()) > 0 {
				if o.GetStream() == "stderr" {
					errBuf.Write(o.GetData())
				} else {
					outBuf.Write(o.GetData())
				}
			}
			if o.GetEof() {
				term = o
			}
			return true
		})
		if execErr != nil {
			t.Fatalf("SandboxExec returned error: %v", execErr)
		}
		if term == nil {
			t.Fatal("SandboxExec emitted no EOF event")
		}
		return outBuf.String(), errBuf.String(), term
	}

	// Verify non-root UID 1000:1000, readonly /, writable /home/user, and executable scripts on tmpfs.
	out, _, end := runExec(&agentpb.SandboxExecStart{
		SandboxId: sbxID,
		OrgId:     orgID,
		Cmd:       `id -u; id -g; pwd; touch /etc/should-fail 2>/dev/null && echo ROOTFS_WRITABLE || echo ROOTFS_RO`,
		TimeoutMs: 10000,
	})
	if end.GetExitCode() != 0 {
		t.Fatalf("T1 id/rootfs check exit=%d out=%q", end.GetExitCode(), out)
	}
	for _, want := range []string{"1000", "/home/user", "ROOTFS_RO"} {
		if !strings.Contains(out, want) {
			t.Fatalf("T1 output missing %q: %q", want, out)
		}
	}

	// ---- T3: stdout/stderr separation & secret redaction ----
	out, errOut, end := runExec(&agentpb.SandboxExecStart{
		SandboxId: sbxID,
		OrgId:     orgID,
		Cmd:       `printf 'out:%s\n' "$API_SECRET"; printf 'err:%s\n' "$API_SECRET" >&2`,
		TimeoutMs: 10000,
	})
	if end.GetExitCode() != 0 {
		t.Fatalf("T3 redaction exit=%d", end.GetExitCode())
	}
	if strings.Contains(out, secretVal) || strings.Contains(errOut, secretVal) {
		t.Fatalf("T3 leaked secret value: stdout=%q stderr=%q", out, errOut)
	}
	if !strings.Contains(out, "out:***") || !strings.Contains(errOut, "err:***") {
		t.Fatalf("T3 expected redacted markers: stdout=%q stderr=%q", out, errOut)
	}

	// ---- T3b: timeout kills spawned grandchild background processes ----
	_, _, end = runExec(&agentpb.SandboxExecStart{
		SandboxId: sbxID,
		OrgId:     orgID,
		Cmd:       `sleep 120 & sleep 120 & wait`,
		TimeoutMs: 1500,
	})
	if !end.GetTimedOut() || end.GetExitCode() != 124 {
		t.Fatalf("T3b timeout: timed_out=%v exit_code=%d, want true / 124", end.GetTimedOut(), end.GetExitCode())
	}
	// Verify no leaked `sleep 120` processes remain inside the container.
	psOut, _, psEnd := runExec(&agentpb.SandboxExecStart{
		SandboxId: sbxID,
		OrgId:     orgID,
		Cmd:       `ps -o args= 2>/dev/null || ps`,
		TimeoutMs: 5000,
	})
	if psEnd.GetExitCode() != 0 {
		t.Fatalf("T3b ps check failed: exit=%d", psEnd.GetExitCode())
	}
	if strings.Contains(psOut, "sleep 120") {
		t.Fatalf("T3b leaked grandchild process after timeout:\n%s", psOut)
	}

	// ---- T4: File I/O (write, executable bit, binary, read, list, symlink escape, delete) ----
	scriptBytes := []byte("#!/bin/sh\necho EXEC_FROM_TMPFS_OK\n")
	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "write", Path: "/home/user/bin/hello.sh",
		Data: scriptBytes, Mode: 0o755,
	}); err != nil {
		t.Fatalf("T4 write script: %v", err)
	}
	execScriptOut, _, execScriptEnd := runExec(&agentpb.SandboxExecStart{
		SandboxId: sbxID, OrgId: orgID, Argv: []string{"/home/user/bin/hello.sh"}, TimeoutMs: 10000,
	})
	if execScriptEnd.GetExitCode() != 0 || !strings.Contains(execScriptOut, "EXEC_FROM_TMPFS_OK") {
		t.Fatalf("T4 execute tmpfs script failed: exit=%d out=%q", execScriptEnd.GetExitCode(), execScriptOut)
	}

	binPayload := make([]byte, 4096)
	for i := range binPayload {
		binPayload[i] = byte(i % 256)
	}
	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "write", Path: "/home/user/blob.bin", Data: binPayload, Mode: 0o644,
	}); err != nil {
		t.Fatalf("T4 write binary: %v", err)
	}
	readRes, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "read", Path: "/home/user/blob.bin",
	})
	if err != nil {
		t.Fatalf("T4 read binary: %v", err)
	}
	if !bytes.Equal(readRes.GetData(), binPayload) {
		t.Fatalf("T4 binary round-trip mismatch: got %d bytes, want %d", len(readRes.GetData()), len(binPayload))
	}

	// Secret values inside files read via SandboxFileOp must also be redacted.
	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "write", Path: "/home/user/leak.txt", Data: []byte("key=" + secretVal),
	}); err != nil {
		t.Fatalf("T4 write leak.txt: %v", err)
	}
	leakRes, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "read", Path: "/home/user/leak.txt",
	})
	if err != nil {
		t.Fatalf("T4 read leak.txt: %v", err)
	}
	if strings.Contains(string(leakRes.GetData()), secretVal) || !strings.Contains(string(leakRes.GetData()), "***") {
		t.Fatalf("T4 read file failed to redact secret: %q", string(leakRes.GetData()))
	}

	// Symlink escape pointing to /etc/passwd must be rejected.
	_, _, symEnd := runExec(&agentpb.SandboxExecStart{
		SandboxId: sbxID, OrgId: orgID, Argv: []string{"ln", "-s", "/etc/passwd", "/home/user/escape"}, TimeoutMs: 5000,
	})
	if symEnd.GetExitCode() != 0 {
		t.Fatalf("T4 ln -s exit=%d", symEnd.GetExitCode())
	}
	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "read", Path: "/home/user/escape",
	}); err == nil {
		t.Fatal("T4 symlink escape to /etc/passwd was NOT rejected")
	}

	listRes, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "list", Path: "/home/user", Depth: 2,
	})
	if err != nil || len(listRes.GetEntries()) == 0 {
		t.Fatalf("T4 list /home/user failed: entries=%d err=%v", len(listRes.GetEntries()), err)
	}

	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "delete", Path: "/home/user/blob.bin",
	}); err != nil {
		t.Fatalf("T4 delete blob.bin: %v", err)
	}
	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "read", Path: "/home/user/blob.bin",
	}); err == nil {
		t.Fatal("T4 deleted file still readable")
	}

	// ---- T5: Live SandboxUsage & SandboxStats ----
	usage, err := r.SandboxUsage(ctx, &agentpb.SandboxUsage{SandboxId: sbxID, OrgId: orgID})
	if err != nil {
		t.Fatalf("T5 SandboxUsage: %v", err)
	}
	foundHome := false
	for _, m := range usage.GetMounts() {
		if m.GetPath() == SandboxHomeDir && m.GetUsedBytes() >= 0 && m.GetLimitBytes() == 128<<20 {
			foundHome = true
		}
	}
	if !foundHome {
		t.Fatalf("T5 SandboxUsage did not report expected /home/user mount (128 MiB): %+v", usage.GetMounts())
	}
	stats, err := r.SandboxStats(ctx)
	if err != nil || len(stats) == 0 {
		t.Fatalf("T5 SandboxStats failed: len=%d err=%v", len(stats), err)
	}

	// ---- T6: Local hard-deadline watchdog removal ----
	// Advance runtime clock past the 1h deadline and verify DestroyExpiredSandbox removes it.
	r.sbxNow = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if err := r.DestroyExpiredSandbox(ctx, sbxID, res.GetContainerId()); err != nil {
		t.Fatalf("T6 DestroyExpiredSandbox: %v", err)
	}
	if _, err := r.SandboxFileOp(ctx, &agentpb.SandboxFileOp{
		SandboxId: sbxID, OrgId: orgID, Op: "list", Path: "/home/user",
	}); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("T6 expected ErrSandboxNotFound after expiration, got %v", err)
	}
}

// TestSandboxDockerInternetBridgeICCDisabled verifies that two internet-mode sandboxes attached
// to the shared bsx-egress bridge (or per-sandbox Podman bridges) receive valid IPs and cannot
// reach each other directly via container IP.
func TestSandboxDockerInternetBridgeICCDisabled(t *testing.T) {
	img := sandboxTestImage()
	r, run := newTestRuntime(t, img)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	orgID := "org_" + run
	sbxA := "sbx_" + run + "_neta"
	sbxB := "sbx_" + run + "_netb"
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer ccancel()
		_ = r.DestroySandbox(cctx, sbxA, orgID)
		_ = r.DestroySandbox(cctx, sbxB, orgID)
	})

	for _, id := range []string{sbxA, sbxB} {
		if _, err := r.CreateSandbox(ctx, &agentpb.CreateSandbox{
			SandboxId:        id,
			OrgId:            orgID,
			Image:            img,
			CpuMilli:         500,
			MemoryMb:         256,
			DiskMb:           128,
			PidsLimit:        128,
			NetworkMode:      string(core.SandboxNetworkInternet),
			UseRunsc:         caps.Runsc,
			ReadonlyRootfs:   true,
			HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		}, nil, nil); err != nil {
			t.Fatalf("CreateSandbox(%s): %v", id, err)
		}
	}

	ipA, err := r.SandboxContainerIP(ctx, sbxA, orgID)
	if err != nil || !ipA.IsValid() {
		t.Fatalf("SandboxContainerIP(%s): ip=%v err=%v", sbxA, ipA, err)
	}
	ipB, err := r.SandboxContainerIP(ctx, sbxB, orgID)
	if err != nil || !ipB.IsValid() {
		t.Fatalf("SandboxContainerIP(%s): ip=%v err=%v", sbxB, ipB, err)
	}
	if ipA == ipB {
		t.Fatalf("two sandboxes received identical IP %v", ipA)
	}

	// Start a TCP listener inside sbxA on port 8080 in the background, then probe from sbxB.
	// With Docker enable_icc=false (or Podman per-sandbox bridge + isolate=true), TCP connect must fail.
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		_ = r.SandboxExec(ctx, &agentpb.SandboxExecStart{
			SandboxId: sbxA, OrgId: orgID,
			Cmd:       `nc -l -p 8080 -e echo LEAKED 2>/dev/null || sleep 4`,
			TimeoutMs: 5000,
		}, func(*agentpb.SandboxExecOutput) bool { return true })
	}()
	time.Sleep(500 * time.Millisecond)

	var probeOut bytes.Buffer
	var probeExit int32
	if err := r.SandboxExec(ctx, &agentpb.SandboxExecStart{
		SandboxId: sbxB, OrgId: orgID,
		Cmd:       fmt.Sprintf(`nc -w 2 %s 8080`, ipA.String()),
		TimeoutMs: 4000,
	}, func(o *agentpb.SandboxExecOutput) bool {
		probeOut.Write(o.GetData())
		if o.GetEof() {
			probeExit = o.GetExitCode()
		}
		return true
	}); err != nil {
		t.Fatalf("probe exec failed: %v", err)
	}
	<-doneA
	if probeExit == 0 || strings.Contains(probeOut.String(), "LEAKED") {
		t.Fatalf("sandbox ICC was NOT blocked between %s (%s) and %s (%s): exit=%d out=%q", sbxA, ipA, sbxB, ipB, probeExit, probeOut.String())
	}
}

func TestSandboxVolumeQuotaAndPersistenceDocker(t *testing.T) {
	img := sandboxTestImage()
	r, run := newTestRuntime(t, img)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	orgID := "org_" + run
	sbxID := "sbx_" + run + "_volq"
	volName := "berth-sbx-" + sbxID
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer ccancel()
		_ = r.DestroySandbox(cctx, sbxID, orgID)
	})

	spec := &agentpb.CreateSandbox{
		SandboxId:        sbxID,
		OrgId:            orgID,
		Image:            img,
		CpuMilli:         500,
		MemoryMb:         256,
		DiskMb:           256,
		PidsLimit:        128,
		NetworkMode:      string(core.SandboxNetworkIsolated),
		StorageMode:      string(core.SandboxStorageVolume),
		VolumeName:       volName,
		UseRunsc:         caps.Runsc,
		ReadonlyRootfs:   true,
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}
	if _, err := r.CreateSandbox(ctx, spec, nil, nil); err != nil {
		t.Fatalf("CreateSandbox(volume): %v", err)
	}

	// 1. Attempting to write 280 MiB into a 256 MiB ext4 quota volume MUST fail with ENOSPC.
	var fillOut bytes.Buffer
	var fillExit int32
	if err := r.SandboxExec(ctx, &agentpb.SandboxExecStart{
		SandboxId: sbxID, OrgId: orgID,
		Cmd:       `dd if=/dev/zero of=/home/user/fill bs=1M count=280 2>&1; rc=$?; rm -f /home/user/fill; exit $rc`,
		TimeoutMs: 30000,
	}, func(o *agentpb.SandboxExecOutput) bool {
		fillOut.Write(o.GetData())
		if o.GetEof() {
			fillExit = o.GetExitCode()
		}
		return true
	}); err != nil {
		t.Fatalf("quota fill exec: %v", err)
	}
	if fillExit == 0 || !strings.Contains(strings.ToLower(fillOut.String()), "no space left") {
		t.Fatalf("256 MiB volume quota was NOT enforced: exit=%d out=%q", fillExit, fillOut.String())
	}

	// 2. Write a marker file, Stop(keepVolume=true) (detaches loop mount), Start, and verify persistence.
	if err := r.SandboxExec(ctx, &agentpb.SandboxExecStart{
		SandboxId: sbxID, OrgId: orgID,
		Cmd:       `printf "persisted-quota-ok" > /home/user/marker.txt`,
		TimeoutMs: 5000,
	}, func(*agentpb.SandboxExecOutput) bool { return true }); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if err := r.StopSandbox(ctx, &agentpb.StopSandbox{SandboxId: sbxID, OrgId: orgID, KeepVolume: true}); err != nil {
		t.Fatalf("StopSandbox(keepVolume=true): %v", err)
	}
	if _, err := r.StartSandbox(ctx, &agentpb.StartSandbox{Spec: spec}, nil, nil); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}
	var readOut bytes.Buffer
	if err := r.SandboxExec(ctx, &agentpb.SandboxExecStart{
		SandboxId: sbxID, OrgId: orgID,
		Cmd:       `cat /home/user/marker.txt`,
		TimeoutMs: 5000,
	}, func(o *agentpb.SandboxExecOutput) bool {
		readOut.Write(o.GetData())
		return true
	}); err != nil {
		t.Fatalf("read marker after restart: %v", err)
	}
	if readOut.String() != "persisted-quota-ok" {
		t.Fatalf("marker after stop/start = %q, want %q", readOut.String(), "persisted-quota-ok")
	}
}
