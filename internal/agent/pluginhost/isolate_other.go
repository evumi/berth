//go:build !linux

package pluginhost

import (
	"fmt"
	"os/exec"
)

// BuildIsolatedCommand is unsupported outside Linux because plugin isolation
// relies on chroot, Linux namespaces, and cgroup v2.
func BuildIsolatedCommand(spec IsolatedSpec) (*exec.Cmd, func(), error) {
	noop := func() {}
	s, err := spec.normalized()
	if err != nil {
		return nil, noop, err
	}
	return nil, noop, fmt.Errorf("%s isolation requires Linux", s.Name)
}
