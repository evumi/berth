package docker

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
)

// Docker's default seccomp profile, unmodified, from github.com/moby/profiles (Apache-2.0),
// seccomp/default.json at commit 9ee3204f0d0c.
//
//go:embed seccomp_default.json
var defaultSeccompProfile []byte

// nestedSandboxSyscalls are what bubblewrap needs to build a sandbox of its own: a user namespace,
// the namespaces it then owns, and the mounts inside them. Docker's profile allows them only with
// CAP_SYS_ADMIN. clone3 stays ENOSYS, so libc falls back to clone.
var nestedSandboxSyscalls = []string{"clone", "mount", "pivot_root", "umount2", "unshare"}

// nestedSandboxSecurityOpt is the security option for a container whose programs may sandbox their
// own children. Use it only with gVisor: there the profile filters calls into gVisor's own kernel,
// and the filters between gVisor and the host stay as they are. Under runc the same calls would
// reach the host kernel. No capability is added.
var nestedSandboxSecurityOpt = sync.OnceValues(func() (string, error) {
	var profile map[string]json.RawMessage
	if err := json.Unmarshal(defaultSeccompProfile, &profile); err != nil {
		return "", fmt.Errorf("parse the default seccomp profile: %w", err)
	}
	var rules []any
	if err := json.Unmarshal(profile["syscalls"], &rules); err != nil {
		return "", fmt.Errorf("parse the default seccomp rules: %w", err)
	}
	merged, err := json.Marshal(append(rules, map[string]any{"names": nestedSandboxSyscalls, "action": "SCMP_ACT_ALLOW"}))
	if err != nil {
		return "", err
	}
	profile["syscalls"] = merged
	out, err := json.Marshal(profile)
	if err != nil {
		return "", err
	}
	return "seccomp=" + string(out), nil
})
