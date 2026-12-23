//go:build linux

package edge

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

func detectSystemMemory() int64 {
	var best int64
	consider := func(v int64) {
		if v > 0 && (best == 0 || v < best) {
			best = v
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		consider(parseMeminfoTotal(b))
	}
	if cg, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		if rel := parseCgroupV2Path(cg); rel != "" {
			cur := path.Clean("/" + rel)
			for {
				p := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(cur, "/"), "memory.max")
				if b, err := os.ReadFile(p); err == nil {
					consider(parseCgroupMemoryLimit(b))
				}
				if cur == "/" || cur == "." {
					break
				}
				cur = path.Dir(cur)
			}
		}
	}
	if b, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes"); err == nil {
		consider(parseCgroupMemoryLimit(b))
	}
	return best
}
