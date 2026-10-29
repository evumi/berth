// Package procstat reads process figures from procfs; shared by the agent and the panel.
package procstat

import (
	"os"
	"strconv"
	"strings"
)

// VmRSS returns the resident set (KiB) from a /proc/<pid>/status file; false when the file is
// missing or has no VmRSS line (not Linux).
func VmRSS(statusPath string) (uint64, bool) {
	b, err := os.ReadFile(statusPath)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
