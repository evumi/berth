//go:build !linux

package buildclient

import "os/exec"

func setParentDeathSignal(_ *exec.Cmd) {}
