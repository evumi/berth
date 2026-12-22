package edge

import (
	"bytes"
	"math"
	"strconv"
	"strings"
)

// maxRaisedMemoryLimitDefault caps raiseMemoryLimit when system/cgroup RAM cannot be detected.
const maxRaisedMemoryLimitDefault = 4 << 30

// computeMemoryLimit returns the soft memory limit to install for the agent plus its caches,
// bounded to a safe fraction (75%) of detected available system/cgroup memory (or
// maxRaisedMemoryLimitDefault when unavailable), and never lowering below base.
func computeMemoryLimit(base, caches, avail int64) int64 {
	if base <= 0 {
		return 0
	}
	if caches < 0 {
		caches = 0
	}
	target := base + caches
	if target < base { // int64 overflow
		target = math.MaxInt64
	}
	capLimit := max(base, int64(maxRaisedMemoryLimitDefault))
	if avail > 0 {
		capLimit = max(base, avail/4*3)
	}
	return min(target, capLimit)
}

// parseMeminfoTotal extracts MemTotal in bytes from /proc/meminfo contents; 0 if absent.
func parseMeminfoTotal(data []byte) int64 {
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kb <= 0 || kb > math.MaxInt64/1024 {
			return 0
		}
		return kb * 1024
	}
	return 0
}

// parseCgroupV2Path returns the unified cgroup v2 relative path from /proc/self/cgroup ("" if none).
func parseCgroupV2Path(data []byte) string {
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte("0::")) {
			continue
		}
		return strings.TrimSpace(string(line[3:]))
	}
	return ""
}

// parseCgroupMemoryLimit parses a cgroup v2 memory.max or v1 memory.limit_in_bytes value.
// Returns 0 for "max", unparseable text, or cgroup v1 unlimited sentinels (>= 1<<60).
func parseCgroupMemoryLimit(data []byte) int64 {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "max" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= 1<<60 {
		return 0
	}
	return v
}
