package agent

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/procstat"
)

// nodeMetrics samples host CPU, memory and disk from procfs. CPU is the delta since the previous
// sample, so the first heartbeat reports 0.
type nodeMetrics struct {
	procRoot string // "/proc"; tests point it at a fixture
	diskPath string

	mu        sync.Mutex
	prevBusy  uint64
	prevTotal uint64
	have      bool
}

type nodeSample struct {
	cpuUsedMilli int32
	memUsedMB    int32
	memTotalMB   int32
	diskFreeMB   int32
	diskTotalMB  int32
}

func (m *nodeMetrics) sample() nodeSample {
	var s nodeSample
	if busy, total, ok := m.readCPU(); ok {
		m.mu.Lock()
		if m.have && total > m.prevTotal && busy >= m.prevBusy {
			frac := float64(busy-m.prevBusy) / float64(total-m.prevTotal)
			s.cpuUsedMilli = int32(frac * float64(runtime.NumCPU()) * 1000)
		}
		m.prevBusy, m.prevTotal, m.have = busy, total, true
		m.mu.Unlock()
	}
	if total, avail, ok := m.readMem(); ok {
		s.memTotalMB = int32(total >> 10)
		s.memUsedMB = int32((total - avail) >> 10)
	}
	if m.diskPath != "" {
		var st syscall.Statfs_t
		if err := syscall.Statfs(m.diskPath, &st); err == nil {
			s.diskFreeMB = int32(st.Bavail * uint64(st.Bsize) >> 20)
			// Used plus available, as df counts it: root's reserved blocks are neither.
			s.diskTotalMB = int32((st.Blocks - st.Bfree + st.Bavail) * uint64(st.Bsize) >> 20)
		}
	}
	return s
}

// readCPU returns busy and total jiffies from the aggregate "cpu" line.
func (m *nodeMetrics) readCPU() (busy, total uint64, ok bool) {
	b, err := os.ReadFile(filepath.Join(m.procRoot, "stat"))
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	f := strings.Fields(string(line))
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, false
	}
	for i, v := range f[1:] {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		// guest and guest_nice (fields 9, 10) are already counted in user and nice
		if i >= 8 {
			break
		}
		total += n
		if i != 3 && i != 4 { // idle, iowait
			busy += n
		}
	}
	return busy, total, true
}

// readMem returns MemTotal and MemAvailable in KiB.
func (m *nodeMetrics) readMem() (total, avail uint64, ok bool) {
	f, err := os.Open(filepath.Join(m.procRoot, "meminfo"))
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var gotT, gotA bool
	for sc.Scan() {
		k, v, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "MemTotal":
			total, gotT = n, true
		case "MemAvailable":
			avail, gotA = n, true
		}
	}
	return total, avail, gotT && gotA && avail <= total
}

// selfRSS returns this process's resident set (VmRSS) in KiB.
func (m *nodeMetrics) selfRSS() (uint64, bool) {
	return procstat.VmRSS(filepath.Join(m.procRoot, "self", "status"))
}

// SystemMemoryReader reports the memory of Berth's own containers (*docker.Runtime). Optional:
// without it the heartbeat carries no memory breakdown.
type SystemMemoryReader interface {
	SystemMemory(ctx context.Context) (docker.SystemMemory, error)
}

// HeadscaleNamer is told the name of the mesh's Headscale container when it is not the default,
// so that SystemMemory finds it (*docker.Runtime, *meshRuntime).
type HeadscaleNamer interface {
	SetHeadscaleContainer(name string)
}

// memoryBreakdown splits the sampled used memory by owner. The panel derives the rest (OS and
// processes Berth does not run) from memory_used_mb.
func memoryBreakdown(n nodeSample, agentKiB uint64, stats []*agentpb.ContainerStats, sys docker.SystemMemory) *agentpb.MemoryBreakdown {
	var workloads int32
	for _, c := range stats {
		workloads += c.GetMemoryMb()
	}
	out := &agentpb.MemoryBreakdown{
		TotalMb:       n.memTotalMB,
		AgentMb:       int32(agentKiB >> 10),
		WorkloadsMb:   workloads,
		BuildkitMb:    int32(sys.Buildkit >> 20),
		IngressMb:     int32(sys.Ingress >> 20),
		ProxiesMb:     int32(sys.Proxies >> 20),
		RegistryMb:    int32(sys.Registry >> 20),
		SystemOtherMb: int32(sys.Other >> 20),
	}
	if sys.HasHeadscale {
		mb := int32(sys.Headscale >> 20)
		out.HeadscaleMb = &mb
	}
	return out
}
