package agent

import (
	"os"
	"runtime"
)

func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o600) }

func numCPU() int { return runtime.NumCPU() }
