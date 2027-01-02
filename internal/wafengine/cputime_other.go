//go:build !unix

package wafengine

import "time"

func cpuTime() time.Duration { return 0 }
