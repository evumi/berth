package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

func TestSelfRSS(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(dir, "self", "status"), "Name:\tberth-agent\nVmPeak:\t  90000 kB\nVmRSS:\t   51200 kB\nThreads:\t12\n"); err != nil {
		t.Fatal(err)
	}
	m := &nodeMetrics{procRoot: dir}
	if kib, ok := m.selfRSS(); !ok || kib != 51200 {
		t.Fatalf("rss %d %v", kib, ok)
	}
	if _, ok := (&nodeMetrics{procRoot: t.TempDir()}).selfRSS(); ok {
		t.Fatal("missing status file reported a value")
	}
}

func TestMemoryBreakdown(t *testing.T) {
	const mib = 1 << 20
	n := nodeSample{memTotalMB: 4000, memUsedMB: 3000}
	stats := []*agentpb.ContainerStats{{MemoryMb: 100}, {MemoryMb: 250}, nil}
	sys := docker.SystemMemory{Buildkit: 300 * mib, Ingress: 40 * mib, Proxies: 12 * mib, Registry: 20 * mib, Other: 5 * mib}
	got := memoryBreakdown(n, 51200, stats, sys)
	want := &agentpb.MemoryBreakdown{TotalMb: 4000, AgentMb: 50, WorkloadsMb: 350, BuildkitMb: 300,
		IngressMb: 40, ProxiesMb: 12, RegistryMb: 20, SystemOtherMb: 5}
	if got.String() != want.String() {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if got.HeadscaleMb != nil {
		t.Fatal("a node without Headscale reports a value")
	}
	sys.Headscale, sys.HasHeadscale = 33*mib, true
	if got = memoryBreakdown(n, 51200, stats, sys); got.HeadscaleMb == nil || got.GetHeadscaleMb() != 33 || got.GetSystemOtherMb() != 5 {
		t.Fatalf("with Headscale: %v", got)
	}
}

// The heartbeat goes out without a breakdown when the runtime cannot report system containers.
func TestMemoryBreakdownOptional(t *testing.T) {
	a := &agent{rt: &fakeRuntime{}, node: &nodeMetrics{procRoot: t.TempDir()}}
	if sys := <-a.systemMemory(t.Context(), nodeSample{memTotalMB: 1000}); sys != nil {
		t.Fatalf("got %v", sys)
	}
}
