package docker

import (
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestRunnerCreateOptionsSecurityInvariants(t *testing.T) {
	baseReq := &agentpb.RunEphemeralRunner{
		JobId:            "rjb_test123",
		OrgId:            "org_abc",
		EncodedJitConfig: "secret-jit-blob-xyz",
		Mode:             "sandbox",
		CpuMilli:         2000,
		MemoryMb:         2048,
		CacheUrl:         "https://panel.test/api/v1/internal/runner/cache/",
		CacheToken:       "secret-cache-tok",
	}

	// Sandbox mode fails closed without gVisor or sandbox egress firewall.
	if _, err := runnerCreateOptions(baseReq, false, RunnerRuntimeOpts{SandboxEgressIsolation: true}); err == nil {
		t.Fatal("sandbox runner must fail closed when runsc is absent")
	}
	if _, err := runnerCreateOptions(baseReq, true, RunnerRuntimeOpts{SandboxEgressIsolation: false}); err == nil {
		t.Fatal("sandbox runner must fail closed when BERTH-SBX-FWD isolation is absent")
	}

	opts, err := runnerCreateOptions(baseReq, true, RunnerRuntimeOpts{SandboxEgressIsolation: true})
	if err != nil {
		t.Fatalf("runnerCreateOptions sandbox: %v", err)
	}
	// Hard Rule 6 checks: gVisor, no privileged, no host binds, no docker.sock, drop ALL caps, non-root.
	if opts.HostConfig.Runtime != "runsc" {
		t.Fatalf("want runsc runtime, got %q", opts.HostConfig.Runtime)
	}
	if opts.HostConfig.Privileged || len(opts.HostConfig.Binds) != 0 || len(opts.HostConfig.Mounts) != 0 {
		t.Fatalf("runner violated Hard Rule 6: privileged=%v binds=%v mounts=%v", opts.HostConfig.Privileged, opts.HostConfig.Binds, opts.HostConfig.Mounts)
	}
	if opts.Config.User != DefaultRunnerUser || !slices.Contains(opts.HostConfig.CapDrop, "ALL") {
		t.Fatalf("runner missing non-root/CapDrop ALL: user=%q caps=%v", opts.Config.User, opts.HostConfig.CapDrop)
	}
	if string(opts.HostConfig.NetworkMode) != SandboxNetworkName {
		t.Fatalf("sandbox runner must attach to %s, got %q", SandboxNetworkName, opts.HostConfig.NetworkMode)
	}
	// Hard Rule 1 & 3: JIT config must NOT appear in argv (Entrypoint/Cmd)!
	for _, arg := range append(append([]string(nil), opts.Config.Entrypoint...), opts.Config.Cmd...) {
		if strings.Contains(arg, "secret-jit-blob") {
			t.Fatalf("JIT config leaked into container argv: %q", arg)
		}
	}
	// Must never carry berth.instance or berth.sandbox labels.
	if opts.Config.Labels[LabelRunner] != "rjb_test123" || opts.Config.Labels[LabelInstance] != "" || opts.Config.Labels[LabelSandbox] != "" {
		t.Fatalf("unexpected runner labels: %+v", opts.Config.Labels)
	}

	// Dedicated CI mode fails closed unless explicitly opted in.
	dedReq := &agentpb.RunEphemeralRunner{
		JobId:            "rjb_ded1",
		OrgId:            "org_abc",
		EncodedJitConfig: "secret-jit-2",
		Mode:             "dedicated_ci",
	}
	if _, err := runnerCreateOptions(dedReq, false, RunnerRuntimeOpts{AllowDedicatedCI: false, SandboxEgressIsolation: true}); err == nil {
		t.Fatal("dedicated_ci must fail closed when AllowDedicatedCI is false")
	}
	if _, err := runnerCreateOptions(dedReq, false, RunnerRuntimeOpts{AllowDedicatedCI: true, SandboxEgressIsolation: false}); err == nil {
		t.Fatal("dedicated_ci must fail closed when SandboxEgressIsolation is false")
	}
	dedOpts, err := runnerCreateOptions(dedReq, false, RunnerRuntimeOpts{AllowDedicatedCI: true, SandboxEgressIsolation: true, DedicatedCIRuntime: "sysbox-runc"})
	if err != nil {
		t.Fatalf("dedicated_ci opted in: %v", err)
	}
	if dedOpts.HostConfig.Runtime != "sysbox-runc" || dedOpts.HostConfig.Privileged || len(dedOpts.HostConfig.Binds) != 0 || string(dedOpts.HostConfig.NetworkMode) != SandboxNetworkName {
		t.Fatalf("dedicated_ci options unexpected: runtime=%q priv=%v binds=%v net=%q", dedOpts.HostConfig.Runtime, dedOpts.HostConfig.Privileged, dedOpts.HostConfig.Binds, dedOpts.HostConfig.NetworkMode)
	}
}
