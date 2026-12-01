package main

import (
	"strconv"
	"strings"
)

func addressSpaceLimitBytes(goMemLimitEnv string) uint64 {
	const defaultMB, floorMiB, capMiB = 256, 4096, 16384
	mb := defaultMB
	if n, err := strconv.Atoi(strings.TrimSuffix(goMemLimitEnv, "MiB")); err == nil && n > 0 {
		mb = n
	}
	limit := min(mb+floorMiB, capMiB)
	return uint64(limit) << 20
}
