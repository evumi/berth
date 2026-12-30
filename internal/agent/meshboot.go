package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agent/engine"
)

// At boot the container engine can start before tailscaled has put the mesh address on its
// interface. Publishing a port on that address then fails ("cannot assign requested address"),
// and Docker does not retry a container whose start at boot failed. meshBoot prepares the host
// for the next boot. The agent does it, not the installer, so that nodes get it by updating.

const (
	meshSysctlFile = "/etc/sysctl.d/60-berth-mesh.conf"
	meshSysctlProc = "/proc/sys/net/ipv4/ip_nonlocal_bind"
	meshDockerFile = "/etc/systemd/system/docker.service.d/60-berth-mesh.conf"

	meshSysctlText = `# Written by the Berth agent: containers publish their ports on the node's mesh address, which
# Tailscale may add after the container engine has started.
net.ipv4.ip_nonlocal_bind = 1
`
	// Only an ordering hint: tailscaled reports ready before it has an address. Docker must
	// never wait for the address itself, because a control node's Headscale runs in Docker.
	meshDockerText = `# Written by the Berth agent.
[Unit]
After=tailscaled.service
`
)

type meshBoot struct {
	kind engine.Kind
	root string // prefix of every path (tests)
	// systemctl runs systemctl with these arguments; nil when the host does not run systemd.
	systemctl func(ctx context.Context, args ...string) ([]byte, error)
}

func newMeshBoot(kind engine.Kind) *meshBoot {
	b := &meshBoot{kind: kind}
	if fi, err := os.Stat("/run/systemd/system"); err == nil && fi.IsDir() {
		if path, err := exec.LookPath("systemctl"); err == nil {
			b.systemctl = func(ctx context.Context, args ...string) ([]byte, error) {
				ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				return exec.CommandContext(ctx, path, args...).CombinedOutput()
			}
		}
	}
	return b
}

// ensure writes the settings that are missing. It changes nothing on a host that has them.
func (b *meshBoot) ensure(ctx context.Context) error {
	var errs []error
	if _, err := writeIfChanged(b.root+meshSysctlFile, meshSysctlText); err != nil {
		errs = append(errs, err)
	}
	// The file applies from the next boot; the engine may also restart before that.
	if cur, err := os.ReadFile(b.root + meshSysctlProc); err != nil {
		errs = append(errs, err)
	} else if strings.TrimSpace(string(cur)) != "1" {
		if err := os.WriteFile(b.root+meshSysctlProc, []byte("1\n"), 0o644); err != nil {
			errs = append(errs, err)
		}
	}
	if b.kind != engine.Podman && b.systemctl != nil {
		changed, err := writeIfChanged(b.root+meshDockerFile, meshDockerText)
		if err != nil {
			errs = append(errs, err)
		} else if changed {
			if out, err := b.systemctl(ctx, "daemon-reload"); err != nil {
				errs = append(errs, fmt.Errorf("systemctl daemon-reload: %w: %s", err, bytes.TrimSpace(out)))
			}
		}
	}
	return errors.Join(errs...)
}

func writeIfChanged(path, text string) (changed bool, err error) {
	if cur, err := os.ReadFile(path); err == nil && string(cur) == text {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return false, err
	}
	// The agent may run with a restrictive umask; these files hold no secret.
	if err := os.Chmod(tmp, 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, path)
}
