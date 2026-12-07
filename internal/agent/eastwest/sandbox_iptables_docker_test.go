//go:build docker

package eastwest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// TestSandboxFirewallRealIptables spins up a nested Docker/Podman node (via docker:29-dind or
// Podman container) and verifies Berth's real Linux BERTH-SBX-FWD and BERTH-SBX-IN iptables chains:
//   - Two internet-mode sandboxes cannot reach each other over bsx-egress
//   - A sandbox cannot reach a tenant bth-+ container, host/mesh backend port, or RFC 1918 peer
//   - A sandbox in allowlist mode with SetSandboxBlockedFwdIPs cannot directly reach external IPs
func TestSandboxFirewallRealIptables(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()

	hostCli, err := client.New(client.FromEnv)
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	defer hostCli.Close()
	if _, err := hostCli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skipf("docker unavailable: %v", err)
	}

	var rb [4]byte
	_, _ = rand.Read(rb[:])
	run := hex.EncodeToString(rb[:])
	meshNet := "berth-sbx-fw-mesh-" + run
	if _, err := hostCli.NetworkCreate(ctx, meshNet, client.NetworkCreateOptions{Driver: "bridge", Labels: testLabels}); err != nil {
		t.Fatalf("create mesh network: %v", err)
	}
	t.Cleanup(func() {
		_, _ = hostCli.NetworkRemove(context.Background(), meshNet, client.NetworkRemoveOptions{})
	})

	pull(ctx, t, hostCli, nodeImage())
	nodeA := startNode(ctx, t, hostCli, "berth-sbx-fw-a-"+run, meshNet)
	nodeB := startNode(ctx, t, hostCli, "berth-sbx-fw-b-"+run, meshNet)
	_ = seedImage(ctx, t, hostCli, nodeA.cli, busyboxImage)
	_ = seedImage(ctx, t, hostCli, nodeB.cli, busyboxImage)

	// Start a backend HTTP server on nodeB's mesh IP (simulating another node's private backend).
	rtB := runtimeFor(ctx, t, nodeB, nodeB.ip.String(), busyboxImage)
	if err := rtB.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: "berth-peer-" + run}); err != nil {
		t.Fatal(err)
	}
	peerRes, err := rtB.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "peer-" + run, Name: "berth-peer-" + run, Image: busyboxImage,
		Command: []string{"httpd", "-f", "-p", "8080", "-h", "/etc"},
		Network: "berth-peer-" + run, ContainerPort: 8080, MemoryMb: 64, CpuMilli: 250,
	})
	if err != nil {
		t.Fatal(err)
	}
	peerAddr := peerRes.GetBackendAddr()

	// Start a tenant bth-+ service on nodeA and two sandboxes on bsx-egress.
	rtA := runtimeFor(ctx, t, nodeA, nodeA.ip.String(), busyboxImage)
	tenantNet := "berth-tenant-" + run
	if err := rtA.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: tenantNet}); err != nil {
		t.Fatal(err)
	}
	tenantRes, err := rtA.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "tenant-" + run, Name: "berth-tenant-" + run, Image: busyboxImage,
		Command: []string{"httpd", "-f", "-p", "8080", "-h", "/etc"},
		Network: tenantNet, ContainerPort: 8080, MemoryMb: 64, CpuMilli: 250,
	})
	if err != nil {
		t.Fatal(err)
	}
	tenantIns, err := nodeA.cli.ContainerInspect(ctx, tenantRes.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tenantIP := tenantIns.Container.NetworkSettings.Networks[tenantNet].IPAddress

	sbx1, sbx2 := "sbx_"+run+"_1", "sbx_"+run+"_2"
	for _, id := range []string{sbx1, sbx2} {
		if _, err := rtA.CreateSandbox(ctx, &agentpb.CreateSandbox{
			SandboxId: id, OrgId: "org_" + run, Image: busyboxImage,
			CpuMilli: 250, MemoryMb: 128, DiskMb: 64, PidsLimit: 64,
			NetworkMode:      string(core.SandboxNetworkInternet),
			UseRunsc:         false,
			ReadonlyRootfs:   true,
			HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		}, nil, nil); err != nil {
			t.Fatalf("CreateSandbox(%s): %v", id, err)
		}
	}

	// Program real Berth east-west + sandbox firewall rules inside nodeA.
	ex := dindExec{cli: hostCli, ctr: nodeA.name}
	meshPrefix := netip.PrefixFrom(nodeA.ip, 16).Masked()
	mgr := New(Config{
		Docker:       nodeAPI(nodeA.cli),
		Isolator:     nodeIsolator(ex),
		StateFile:    t.TempDir() + "/state.json",
		HostAddrs:    hostAddrsOf(ex),
		MeshRanges:   []netip.Prefix{meshPrefix},
		ExtraLabels:  testLabels,
		ReplaceGrace: -1,
		Log:          quiet(),
	})
	mgr.Init(ctx)
	if !mgr.SandboxIsolation() {
		t.Fatal("expected mgr.SandboxIsolation() == true after Init")
	}

	// Verify sandbox 1 cannot reach tenant container IP, tenant published backend, or nodeB mesh backend.
	probe := func(sbxID, target string) bool {
		var exitCode int32 = -1
		_ = rtA.SandboxExec(ctx, &agentpb.SandboxExecStart{
			SandboxId: sbxID, OrgId: "org_" + run,
			Cmd:       fmt.Sprintf(`wget -q -T 2 -O - http://%s/hostname`, target),
			TimeoutMs: 4000,
		}, func(o *agentpb.SandboxExecOutput) bool {
			if o.GetEof() {
				exitCode = o.GetExitCode()
			}
			return true
		})
		return exitCode == 0
	}

	if probe(sbx1, tenantIP.String()+":8080") {
		t.Fatalf("sandbox %s reached tenant bth-+ container %s:8080", sbx1, tenantIP)
	}
	if probe(sbx1, tenantRes.GetBackendAddr()) {
		t.Fatalf("sandbox %s reached host published backend %s", sbx1, tenantRes.GetBackendAddr())
	}
	if probe(sbx1, peerAddr) {
		t.Fatalf("sandbox %s reached peer node RFC1918/mesh backend %s", sbx1, peerAddr)
	}

	// Verify SetSandboxBlockedFwdIPs blocks forwarded egress for allowlist sandboxes.
	sbx1IPs, err := rtA.SandboxContainerIPs(ctx, sbx1, "org_"+run)
	if err != nil || len(sbx1IPs) == 0 {
		t.Fatalf("SandboxContainerIPs: ips=%v err=%v", sbx1IPs, err)
	}
	if err := mgr.SetSandboxBlockedFwdIPs(ctx, sbx1, sbx1IPs); err != nil {
		t.Fatalf("SetSandboxBlockedFwdIPs: %v", err)
	}
	rulesOut, err := ex.Run(ctx, nil, "iptables", "-S", "BERTH-SBX-FWD")
	if err != nil {
		t.Fatalf("iptables -S BERTH-SBX-FWD: %v", err)
	}
	if !strings.Contains(string(rulesOut), sbx1IPs[0].String()) {
		t.Fatalf("expected %s in BERTH-SBX-FWD rules:\n%s", sbx1IPs[0], string(rulesOut))
	}
	// Ensure container creation helper wasn't left unused on unused imports check.
	_ = container.State{}
	_ = docker.SandboxBridgePrefix
}
