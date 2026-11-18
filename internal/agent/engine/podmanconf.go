package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/agent/atomicfile"
)

// PodmanConfDir is containers.conf's drop-in directory. Berth writes one file per runtime it
// registers and never edits the operator's containers.conf.
const PodmanConfDir = "/etc/containers/containers.conf.d"

var runtimeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// PodmanRuntimeConf is the drop-in file that registers the named runtime.
func PodmanRuntimeConf(dir, name string) string {
	return filepath.Join(dir, "50-berth-runtime-"+name+".conf")
}

// RenderPodmanRuntime is the drop-in's content: the runtime's search path, replacing
// containers.conf's default list for that name. No runtime options: Docker's runsc entry needs
// --network=host only to reach the embedded DNS at 127.0.0.11, which Podman does not have.
func RenderPodmanRuntime(name, path string) ([]byte, error) {
	if !runtimeNameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid runtime name %q", name)
	}
	// The path goes into a TOML basic string: refuse what would need escaping.
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\"\\\n\r\t") {
		return nil, fmt.Errorf("invalid runtime path %q", path)
	}
	return []byte("# Written by berth-agent setup-runtime. Removed by --remove.\n[engine.runtimes]\n" +
		name + " = [\"" + path + "\"]\n"), nil
}

// ApplyPodmanRuntime writes or removes the drop-in. It reports whether the file changed; the
// Podman API service reads containers.conf at start, so a change needs
// `systemctl restart podman.service` (running containers are not affected).
func ApplyPodmanRuntime(dir, name, path string, remove bool) (changed bool, content []byte, err error) {
	if !runtimeNameRe.MatchString(name) {
		return false, nil, fmt.Errorf("invalid runtime name %q", name)
	}
	file := PodmanRuntimeConf(dir, name)
	old, rerr := os.ReadFile(file)
	if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return false, nil, rerr
	}
	if remove {
		if rerr != nil {
			return false, nil, nil
		}
		return true, nil, os.Remove(file)
	}
	if content, err = RenderPodmanRuntime(name, path); err != nil {
		return false, nil, err
	}
	if rerr == nil && string(old) == string(content) {
		return false, content, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, nil, err
	}
	return true, content, atomicfile.Write(file, content, 0o644)
}

// podmanRuntimePath is the executable Podman uses for name, given the path its service
// reports: that path, or, when it is the first of dirs (the stock search path, of which /info
// shows only the first entry), the first match in dirs. Empty when there is none.
func podmanRuntimePath(reported, name string, dirs []string) string {
	candidates := []string{reported}
	if len(dirs) > 0 && reported == filepath.Join(dirs[0], name) {
		candidates = candidates[:0]
		for _, d := range dirs {
			candidates = append(candidates, filepath.Join(d, name))
		}
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}
