package docker

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// minSandboxCPUDelta is the smallest wall-clock gap between two CPU samples used to compute a
// rate; shorter intervals risk dividing a single kernel CPU jiffy into a fake multi-core spike.
const minSandboxCPUDelta = time.Second

type sandboxCPUSample struct {
	total     uint64
	at        time.Time
	lastMilli int32
}

// SandboxStats takes one non-blocking stats sample of every running sandbox container (excluding
// unclaimed warm-pool containers). CPU is computed from the delta to the previous sample per
// container so no call blocks waiting for a 1 s daemon pre-sample.
func (r *Runtime) SandboxStats(ctx context.Context) ([]*agentpb.SandboxStats, error) {
	list, err := r.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	running := make([]*agentpb.RunningSandbox, 0, len(list))
	for _, s := range list {
		if strings.EqualFold(s.GetState(), "running") && s.GetContainerId() != "" && s.GetSandboxId() != "" {
			running = append(running, s)
		}
	}
	if len(running) == 0 {
		r.statsMu.Lock()
		clear(r.sbxPrev)
		r.statsMu.Unlock()
		return nil, nil
	}

	out := make([]*agentpb.SandboxStats, len(running))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, s := range running {
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			out[i] = r.oneSandboxStat(ctx, s.GetContainerId(), s.GetSandboxId(), true)
		})
	}
	wg.Wait()

	live := make(map[string]bool, len(running))
	res := make([]*agentpb.SandboxStats, 0, len(running))
	for i, st := range out {
		live[running[i].GetContainerId()] = true
		if st != nil {
			res = append(res, st)
		}
	}
	r.statsMu.Lock()
	for id := range r.sbxPrev {
		if !live[id] {
			delete(r.sbxPrev, id)
		}
	}
	r.statsMu.Unlock()
	return res, nil
}

func (r *Runtime) recordSandboxCPU(containerID string, cur cpuSample, updateBaseline bool) int32 {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	if r.sbxPrev == nil {
		r.sbxPrev = map[string]sandboxCPUSample{}
	}
	prev, ok := r.sbxPrev[containerID]
	if !ok {
		r.sbxPrev[containerID] = sandboxCPUSample{total: cur.total, at: cur.at}
		return 0
	}
	// Never overwrite the baseline with an older timestamp when concurrent samples finish out of order.
	if !cur.at.After(prev.at) {
		return 0
	}
	if cur.at.Sub(prev.at) < minSandboxCPUDelta {
		if !updateBaseline {
			return prev.lastMilli
		}
		return 0
	}
	milli := cpuMilli(cpuSample{total: prev.total, at: prev.at}, cur, true)
	if updateBaseline {
		r.sbxPrev[containerID] = sandboxCPUSample{total: cur.total, at: cur.at, lastMilli: milli}
	}
	return milli
}

func (r *Runtime) oneSandboxStat(ctx context.Context, containerID, sandboxID string, updateBaseline bool) *agentpb.SandboxStats {
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if sample, ok := r.readCgroupStatsFast(sctx, containerID); ok {
		cur := cpuSample{total: sample.cpuNS, at: sample.at}
		return &agentpb.SandboxStats{
			SandboxId:  sandboxID,
			CpuMilli:   r.recordSandboxCPU(containerID, cur, updateBaseline),
			MemoryMb:   int32(sample.memBytes >> 20),
			NetRxBytes: sample.netRx,
			NetTxBytes: sample.netTx,
		}
	}
	res, err := r.cli.ContainerStats(sctx, containerID, client.ContainerStatsOptions{})
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	s, err := decodeSlimStats(res.Body)
	if err != nil {
		return nil
	}
	out := &agentpb.SandboxStats{SandboxId: sandboxID}
	at := s.Read
	if at.IsZero() {
		at = time.Now()
	}
	cur := cpuSample{total: s.CPUStats.CPUUsage.TotalUsage, at: at}
	out.CpuMilli = r.recordSandboxCPU(containerID, cur, updateBaseline)
	out.MemoryMb = int32(slimUsedMemory(s.MemoryStats.Usage, s.MemoryStats.Stats.InactiveFile, s.MemoryStats.Stats.TotalInactiveFile) >> 20)
	for _, n := range s.Networks {
		out.NetRxBytes += int64(n.RxBytes)
		out.NetTxBytes += int64(n.TxBytes)
	}
	return out
}

// SandboxUsage collects fresh CPU/RAM metrics plus /home/user, /tmp, and / mount usage for one
// running sandbox container owned by (sandbox_id, org_id).
func (r *Runtime) SandboxUsage(ctx context.Context, req *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error) {
	ins, err := r.runningSandboxContainer(ctx, req.GetSandboxId(), req.GetOrgId())
	if err != nil {
		return nil, err
	}
	out := &agentpb.SandboxUsageResult{}
	if st := r.oneSandboxStat(ctx, ins.ID, req.GetSandboxId(), false); st != nil {
		out.CpuMilli = st.GetCpuMilli()
		out.MemoryMb = st.GetMemoryMb()
		out.NetRxBytes = st.GetNetRxBytes()
		out.NetTxBytes = st.GetNetTxBytes()
	}

	homeLimit := int64(0)
	tmpLimit := int64(64 << 20)
	readonlyRootfs := true
	homeFstype := "tmpfs"
	homeReadOnly := false
	if ins.Config != nil {
		if ins.Config.Labels[LabelSandboxStorage] == string(core.SandboxStorageVolume) || ins.Config.Labels[LabelSandboxVolume] != "" {
			homeFstype = "volume"
		}
		if ins.Config.Labels[LabelSandboxWorkspace] == string(core.SandboxWorkspaceReadOnly) {
			homeReadOnly = true
		}
		if mb, perr := strconv.ParseInt(ins.Config.Labels[LabelSandboxDisk], 10, 64); perr == nil && mb > 0 {
			homeLimit = mb << 20
		}
	}
	if ins.HostConfig != nil {
		readonlyRootfs = ins.HostConfig.ReadonlyRootfs
		if v := parseTmpfsSizeBytes(ins.HostConfig.Tmpfs[SandboxHomeDir]); v > 0 {
			homeLimit = v
		}
		if v := parseTmpfsSizeBytes(ins.HostConfig.Tmpfs["/tmp"]); v > 0 {
			tmpLimit = v
		}
	}

	dfUsage := map[string]sandboxDFEntry{}
	dfCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if raw, code, execErr := execIO(dfCtx, r.cli, ins.ID, SandboxUser, []string{"df", "-k", "-P", SandboxHomeDir, "/tmp"}, nil, 16<<10); execErr == nil && code == 0 {
		dfUsage = parseSandboxDFOutput(string(raw))
	}

	buildMount := func(mountPath, label, fstype string, readOnly bool, fallbackLimit int64) *agentpb.SandboxMountUsage {
		m := &agentpb.SandboxMountUsage{
			Path:       mountPath,
			Label:      label,
			Fstype:     fstype,
			ReadOnly:   readOnly,
			UsedBytes:  -1,
			LimitBytes: fallbackLimit,
		}
		if e, ok := dfUsage[mountPath]; ok {
			m.UsedBytes = e.usedBytes
			if e.limitBytes > 0 {
				m.LimitBytes = e.limitBytes
			}
		}
		return m
	}

	out.Mounts = []*agentpb.SandboxMountUsage{
		buildMount(SandboxHomeDir, "workspace", homeFstype, homeReadOnly, homeLimit),
		buildMount("/tmp", "tmp", "tmpfs", false, tmpLimit),
		{
			Path:       "/",
			Label:      "rootfs",
			Fstype:     "overlay",
			ReadOnly:   readonlyRootfs,
			UsedBytes:  -1,
			LimitBytes: 0,
		},
	}
	return out, nil
}

type sandboxDFEntry struct {
	usedBytes  int64
	limitBytes int64
}

// parseSandboxDFOutput parses POSIX `df -k -P` lines into mountpoint -> (used, total) bytes.
func parseSandboxDFOutput(out string) map[string]sandboxDFEntry {
	res := map[string]sandboxDFEntry{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		totalKB, err1 := strconv.ParseInt(fields[1], 10, 64)
		usedKB, err2 := strconv.ParseInt(fields[2], 10, 64)
		if err1 != nil || err2 != nil || totalKB < 0 || usedKB < 0 {
			continue
		}
		mount := strings.Join(fields[5:], " ")
		if mount != SandboxHomeDir && mount != "/tmp" {
			continue
		}
		res[mount] = sandboxDFEntry{
			usedBytes:  usedKB << 10,
			limitBytes: totalKB << 10,
		}
	}
	return res
}

// parseTmpfsSizeBytes extracts size=<N>[k|m|g] from a Docker/Podman tmpfs options string.
func parseTmpfsSizeBytes(opts string) int64 {
	for _, part := range strings.Split(opts, ",") {
		p := strings.TrimSpace(part)
		if !strings.HasPrefix(p, "size=") {
			continue
		}
		v := strings.ToLower(strings.TrimPrefix(p, "size="))
		if v == "" {
			return 0
		}
		mult := int64(1)
		switch v[len(v)-1] {
		case 'k':
			mult = 1 << 10
			v = v[:len(v)-1]
		case 'm':
			mult = 1 << 20
			v = v[:len(v)-1]
		case 'g':
			mult = 1 << 30
			v = v[:len(v)-1]
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return 0
		}
		return n * mult
	}
	return 0
}
