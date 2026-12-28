//go:build linux

package docker

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"
)

const cgroupV2Root = "/sys/fs/cgroup"

func (r *Runtime) resolveCgroupMeta(ctx context.Context, containerID string) (cgroupMeta, bool) {
	r.cgroupMu.Lock()
	if r.cgroupCache != nil {
		if meta, ok := r.cgroupCache[containerID]; ok {
			r.cgroupMu.Unlock()
			return meta, !meta.disabled && meta.cgroupPath != ""
		}
	}
	r.cgroupMu.Unlock()

	ins, err := r.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil || ins.Container.State == nil || !ins.Container.State.Running || ins.Container.State.Pid <= 0 {
		return cgroupMeta{}, false
	}
	pid := ins.Container.State.Pid
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		r.cacheCgroupMeta(containerID, cgroupMeta{disabled: true})
		return cgroupMeta{}, false
	}
	rel, ok := parseCgroupV2RelPath(raw)
	if !ok {
		r.cacheCgroupMeta(containerID, cgroupMeta{disabled: true})
		return cgroupMeta{}, false
	}
	full := filepath.Join(cgroupV2Root, filepath.FromSlash(rel))
	if !strings.HasPrefix(full, cgroupV2Root+string(filepath.Separator)) {
		r.cacheCgroupMeta(containerID, cgroupMeta{disabled: true})
		return cgroupMeta{}, false
	}
	// Verify cpu.stat and memory.current are readable before caching the fast path.
	if _, err := os.Stat(filepath.Join(full, "memory.current")); err != nil {
		r.cacheCgroupMeta(containerID, cgroupMeta{disabled: true})
		return cgroupMeta{}, false
	}
	meta := cgroupMeta{pid: pid, cgroupPath: full}
	r.cacheCgroupMeta(containerID, meta)
	return meta, true
}

func (r *Runtime) cacheCgroupMeta(containerID string, meta cgroupMeta) {
	r.cgroupMu.Lock()
	if r.cgroupCache == nil {
		r.cgroupCache = map[string]cgroupMeta{}
	}
	r.cgroupCache[containerID] = meta
	r.cgroupMu.Unlock()
}

func (r *Runtime) invalidateCgroupMeta(containerID string) {
	if containerID == "" {
		return
	}
	r.cgroupMu.Lock()
	delete(r.cgroupCache, containerID)
	r.cgroupMu.Unlock()
}

func (r *Runtime) pruneCgroupMeta(live map[string]bool) {
	r.cgroupMu.Lock()
	for id := range r.cgroupCache {
		if !live[id] {
			delete(r.cgroupCache, id)
		}
	}
	r.cgroupMu.Unlock()
}

// readCgroupMemoryFast reads used memory directly from cgroup v2 memory.current and memory.stat.
func (r *Runtime) readCgroupMemoryFast(ctx context.Context, containerID string) (uint64, bool) {
	meta, ok := r.resolveCgroupMeta(ctx, containerID)
	if !ok {
		return 0, false
	}
	memCurRaw, err := os.ReadFile(filepath.Join(meta.cgroupPath, "memory.current"))
	if err != nil {
		r.invalidateCgroupMeta(containerID)
		return 0, false
	}
	cur, ok := parseUintLine(memCurRaw)
	if !ok {
		r.invalidateCgroupMeta(containerID)
		return 0, false
	}
	if statRaw, err := os.ReadFile(filepath.Join(meta.cgroupPath, "memory.stat")); err == nil {
		if inact, ok := parseMemoryStatInactiveFile(statRaw); ok && inact < cur {
			cur -= inact
		}
	}
	return cur, true
}

// readCgroupStatsFast reads CPU, memory, and network counters directly from cgroup v2 and
// /proc/<pid>/net/dev, avoiding a Docker daemon /stats HTTP round-trip per container.
func (r *Runtime) readCgroupStatsFast(ctx context.Context, containerID string) (cgroupSample, bool) {
	meta, ok := r.resolveCgroupMeta(ctx, containerID)
	if !ok {
		return cgroupSample{}, false
	}
	cpuRaw, err := os.ReadFile(filepath.Join(meta.cgroupPath, "cpu.stat"))
	if err != nil {
		r.invalidateCgroupMeta(containerID)
		return cgroupSample{}, false
	}
	cpuNS, ok := parseCPUStatUsageNS(cpuRaw)
	if !ok {
		r.invalidateCgroupMeta(containerID)
		return cgroupSample{}, false
	}
	at := time.Now()
	memCurRaw, err := os.ReadFile(filepath.Join(meta.cgroupPath, "memory.current"))
	if err != nil {
		r.invalidateCgroupMeta(containerID)
		return cgroupSample{}, false
	}
	mem, ok := parseUintLine(memCurRaw)
	if !ok {
		r.invalidateCgroupMeta(containerID)
		return cgroupSample{}, false
	}
	if statRaw, err := os.ReadFile(filepath.Join(meta.cgroupPath, "memory.stat")); err == nil {
		if inact, ok := parseMemoryStatInactiveFile(statRaw); ok && inact < mem {
			mem -= inact
		}
	}
	var rx, tx int64
	if meta.pid > 0 {
		if netRaw, err := os.ReadFile("/proc/" + strconv.Itoa(meta.pid) + "/net/dev"); err == nil {
			if nrx, ntx, nok := parseProcNetDev(netRaw); nok {
				rx, tx = nrx, ntx
			}
		} else {
			// PID may have changed or exited; invalidate cache so next sample re-checks.
			r.invalidateCgroupMeta(containerID)
			return cgroupSample{}, false
		}
	}
	return cgroupSample{
		at:       at,
		cpuNS:    cpuNS,
		memBytes: mem,
		netRx:    rx,
		netTx:    tx,
	}, true
}
