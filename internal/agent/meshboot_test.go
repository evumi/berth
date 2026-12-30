package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/engine"
)

func TestMeshBoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    engine.Kind
		systemd bool
		dropIn  bool
	}{
		{"docker", engine.Docker, true, true},
		{"podman", engine.Podman, true, false}, // no daemon to order
		{"no systemd", engine.Docker, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			proc := filepath.Join(root, meshSysctlProc)
			if err := os.MkdirAll(filepath.Dir(proc), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(proc, []byte("0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var calls []string
			b := &meshBoot{kind: tc.kind, root: root}
			if tc.systemd {
				b.systemctl = func(_ context.Context, args ...string) ([]byte, error) {
					calls = append(calls, strings.Join(args, " "))
					return nil, nil
				}
			}
			// Twice: the second run finds everything in place and reloads nothing.
			for range 2 {
				if err := b.ensure(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if v, _ := os.ReadFile(proc); strings.TrimSpace(string(v)) != "1" {
				t.Fatalf("running value %q", v)
			}
			if f, err := os.ReadFile(filepath.Join(root, meshSysctlFile)); err != nil || !strings.Contains(string(f), "\nnet.ipv4.ip_nonlocal_bind = 1\n") {
				t.Fatalf("sysctl file %q %v", f, err)
			}
			f, err := os.ReadFile(filepath.Join(root, meshDockerFile))
			if (err == nil) != tc.dropIn {
				t.Fatalf("docker drop-in: %v, want present=%v", err, tc.dropIn)
			}
			want := ""
			if tc.dropIn {
				want = "daemon-reload"
				// Anything stronger can keep Docker, and the Headscale in it, from starting.
				if !strings.Contains(string(f), "\nAfter=tailscaled.service\n") || strings.Contains(string(f), "Requires") || strings.Contains(string(f), "ExecStartPre") {
					t.Fatalf("drop-in:\n%s", f)
				}
			}
			if got := strings.Join(calls, ","); got != want {
				t.Fatalf("systemctl calls %q, want %q", got, want)
			}
		})
	}
}

// The uninstaller removes what the agent wrote.
func TestMeshBootFilesUninstalled(t *testing.T) {
	b, err := os.ReadFile("../../scripts/uninstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{meshSysctlFile, strings.TrimPrefix(meshDockerFile, "/etc/systemd/system")} {
		if !strings.Contains(string(b), f) {
			t.Errorf("uninstall.sh does not remove %s", f)
		}
	}
}
