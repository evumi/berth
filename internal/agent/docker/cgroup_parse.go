package docker

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"
)

type cgroupSample struct {
	at        time.Time
	cpuNS     uint64
	memBytes  uint64
	netRx     int64
	netTx     int64
}

type cgroupMeta struct {
	pid        int
	cgroupPath string // full host path under /sys/fs/cgroup
	disabled   bool   // true when cgroup v2 files are unavailable for this container
}

// slimStatsResponse decodes only the fields needed from Docker's /containers/{id}/stats?stream=false
// response, skipping BlkioStats, PreCPUStats, PercpuUsage, PidsStats, StorageStats, and the
// 40+ entry memory_stats.stats map.
type slimStatsResponse struct {
	Read     time.Time `json:"read"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64 `json:"usage"`
		Stats struct {
			InactiveFile      *uint64 `json:"inactive_file"`
			TotalInactiveFile *uint64 `json:"total_inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

type slimMemStatsResponse struct {
	MemoryStats struct {
		Usage uint64 `json:"usage"`
		Stats struct {
			InactiveFile      *uint64 `json:"inactive_file"`
			TotalInactiveFile *uint64 `json:"total_inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
}

func decodeSlimStats(r io.Reader) (slimStatsResponse, error) {
	var s slimStatsResponse
	err := json.NewDecoder(r).Decode(&s)
	return s, err
}

func decodeSlimMemStats(r io.Reader) (uint64, error) {
	var s slimMemStatsResponse
	if err := json.NewDecoder(r).Decode(&s); err != nil {
		return 0, err
	}
	return slimUsedMemory(s.MemoryStats.Usage, s.MemoryStats.Stats.InactiveFile, s.MemoryStats.Stats.TotalInactiveFile), nil
}

func slimUsedMemory(usage uint64, inactiveFile, totalInactiveFile *uint64) uint64 {
	mem := usage
	if inactiveFile != nil {
		if *inactiveFile < mem {
			mem -= *inactiveFile
		}
		return mem
	}
	if totalInactiveFile != nil && *totalInactiveFile < mem {
		mem -= *totalInactiveFile
	}
	return mem
}

// parseCgroupV2RelPath extracts the cgroup v2 hierarchy path from /proc/<pid>/cgroup content.
// A cgroup v2 entry has the form "0::<relpath>".
func parseCgroupV2RelPath(raw []byte) (string, bool) {
	for len(raw) > 0 {
		line := raw
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line = raw[:nl]
			raw = raw[nl+1:]
		} else {
			raw = nil
		}
		if bytes.HasPrefix(line, []byte("0::")) {
			p := strings.TrimSpace(string(line[3:]))
			if p == "" || p[0] != '/' {
				return "", false
			}
			// Reject path traversal.
			if strings.Contains(p, "..") {
				return "", false
			}
			return p, true
		}
	}
	return "", false
}

// parseCPUStatUsageNS parses "usage_usec <N>" from Linux cgroup v2 cpu.stat and returns nanoseconds.
func parseCPUStatUsageNS(raw []byte) (uint64, bool) {
	for len(raw) > 0 {
		line := raw
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line = raw[:nl]
			raw = raw[nl+1:]
		} else {
			raw = nil
		}
		const prefix = "usage_usec "
		if len(line) > len(prefix) && string(line[:len(prefix)]) == prefix {
			v, ok := parseUintASCII(bytes.TrimSpace(line[len(prefix):]))
			if !ok {
				return 0, false
			}
			return v * 1000, true
		}
	}
	return 0, false
}

// parseMemoryStatInactiveFile parses "inactive_file <N>" from Linux cgroup v2 memory.stat.
func parseMemoryStatInactiveFile(raw []byte) (uint64, bool) {
	for len(raw) > 0 {
		line := raw
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line = raw[:nl]
			raw = raw[nl+1:]
		} else {
			raw = nil
		}
		const prefix = "inactive_file "
		if len(line) > len(prefix) && string(line[:len(prefix)]) == prefix {
			return parseUintASCII(bytes.TrimSpace(line[len(prefix):]))
		}
	}
	return 0, false
}

// parseProcNetDev sums rx_bytes (field 0 after ':') and tx_bytes (field 8 after ':') across all
// non-loopback interfaces from /proc/<pid>/net/dev.
func parseProcNetDev(raw []byte) (rx, tx int64, ok bool) {
	lineNum := 0
	for len(raw) > 0 {
		line := raw
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line = raw[:nl]
			raw = raw[nl+1:]
		} else {
			raw = nil
		}
		lineNum++
		if lineNum <= 2 {
			continue // skip 2 header lines
		}
		colon := bytes.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		iface := bytes.TrimSpace(line[:colon])
		if len(iface) == 0 || (len(iface) == 2 && iface[0] == 'l' && iface[1] == 'o') {
			continue
		}
		rest := line[colon+1:]
		var field int
		var ifaceRx, ifaceTx uint64
		var gotRx, gotTx bool
		i := 0
		for i < len(rest) {
			for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
				i++
			}
			if i >= len(rest) {
				break
			}
			start := i
			for i < len(rest) && rest[i] != ' ' && rest[i] != '\t' && rest[i] != '\r' {
				i++
			}
			if field == 0 {
				if v, vok := parseUintASCII(rest[start:i]); vok {
					ifaceRx = v
					gotRx = true
				}
			} else if field == 8 {
				if v, vok := parseUintASCII(rest[start:i]); vok {
					ifaceTx = v
					gotTx = true
				}
				break
			}
			field++
		}
		if gotRx && gotTx {
			rx += int64(ifaceRx)
			tx += int64(ifaceTx)
			ok = true
		}
	}
	return rx, tx, ok
}

func parseUintASCII(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (1<<64-1-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

func parseUintLine(raw []byte) (uint64, bool) {
	b := bytes.TrimSpace(raw)
	if v, ok := parseUintASCII(b); ok {
		return v, true
	}
	u, err := strconv.ParseUint(string(b), 10, 64)
	return u, err == nil
}
