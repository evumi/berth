package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runscHost is a Podman node host whose PATH also has a runsc stub, so the gVisor step finds a
// runsc to register and the second Podman API unit has an absolute path to name.
func runscHost(t *testing.T) *podmanHost {
	h := newPodmanHost(t)
	h.stub("runsc", `case "$1" in --version) echo "runsc version release-20260101.0";; esac`)
	return h
}

func TestPodmanRunscUnit(t *testing.T) {
	h := runscHost(t)
	join := []string{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--engine", "podman"}
	out, c, err := h.run(nil, join...)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	unit := h.unit("berth-podman-runsc.service")
	for _, want := range []string{
		"Requires=podman.socket\n", "After=podman.socket\n",
		"ExecStartPre=/usr/bin/mkdir -p /run/berth\n",
		"ExecStart=" + filepath.Join(h.stubs, "podman") + " --runtime " + filepath.Join(h.stubs, "runsc") + " system service --time=0 unix:///run/berth/podman-runsc.sock\n",
		"Restart=always\n", "RestartSec=2\n", "WantedBy=multi-user.target\n",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("runsc unit lacks %q:\n%s", want, unit)
		}
	}
	if !strings.Contains(c, "systemctl enable --now berth-podman-runsc.service\n") {
		t.Fatalf("unit not enabled:\n%s", c)
	}
	agent := h.unit("berth-agent.service")
	for _, want := range []string{" tailscaled.service berth-podman-runsc.service\n", "berth-dataplane.service berth-podman-runsc.service\n"} {
		if !strings.Contains(agent, want) {
			t.Fatalf("agent unit lacks %q:\n%s", want, agent)
		}
	}
	if strings.Contains(agent, "Requires=") || strings.Contains(agent, "--runsc-socket") {
		t.Fatalf("agent unit must only Want the unit and use the agent's default socket:\n%s", agent)
	}

	// Declining gVisor takes the unit out again and the agent stops naming it.
	out, c, err = h.run(nil, append(join, "--no-gvisor")...)
	if err != nil {
		t.Fatalf("--no-gvisor: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(h.root, "etc/systemd/system/berth-podman-runsc.service")); err == nil {
		t.Fatal("unit still installed after --no-gvisor")
	}
	if !strings.Contains(c, "systemctl disable --now berth-podman-runsc.service\n") {
		t.Fatalf("unit not disabled:\n%s", c)
	}
	if strings.Contains(h.unit("berth-agent.service"), "berth-podman-runsc") {
		t.Fatal("agent unit still names the removed unit")
	}
}

func TestDockerNodeHasNoRunscUnit(t *testing.T) {
	h := runscHost(t)
	h.stub("docker", `echo "docker $*" >>"$CALLS"; case "$1" in container) exit 1;; esac; exit 0`)
	_, c, _ := h.run(nil, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP)
	if strings.Contains(c, "berth-podman-runsc") {
		t.Fatalf("Docker node touched the Podman runsc unit:\n%s", c)
	}
	if _, err := os.Stat(filepath.Join(h.root, "etc/systemd/system/berth-podman-runsc.service")); err == nil {
		t.Fatal("Docker node got a runsc unit")
	}
}

func TestBackendCIDR(t *testing.T) {
	path := filepath.Join(t.TempDir(), "install.sh")
	_ = os.WriteFile(path, render(t, Config{PanelURL: "https://berth.example.com"}), 0o644)
	base := []string{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--check-args"}
	for _, tc := range []struct {
		cidr string
		ok   bool
	}{
		{"10.0.0.0/16", true}, {"fd00::/8", true}, {"off", true},
		{"10.0.0.0", false}, {"10.0.0.0/", false}, {"10.0.0.0/x", false}, {"10.0.0.0/16;id", false},
		{"$(id)", false}, {"-1", false}, {"abc/8", false},
	} {
		for _, sh := range shells() {
			out, err := runShell(sh, path, append(append([]string{}, base...), "--backend-cidr", tc.cidr)...)
			if tc.ok != (err == nil) {
				t.Errorf("%s %q: ok=%v err=%v\n%s", sh, tc.cidr, tc.ok, err, out)
			}
			if tc.ok && !strings.Contains(out, "backend_cidr="+tc.cidr+"\n") {
				t.Errorf("%s %q: not echoed:\n%s", sh, tc.cidr, out)
			}
		}
	}
	if !strings.Contains(string(render(t, Config{PanelURL: "https://berth.example.com"})), "default: the --backend-ip interface's prefix") {
		t.Error("--help does not describe --backend-cidr")
	}
}

func TestBackendCIDRReachesAgentUnit(t *testing.T) {
	h := runscHost(t)
	out, _, err := h.run(nil, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--backend-ip", "10.0.0.5", "--backend-cidr", "10.0.0.0/16")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if u := h.unit("berth-agent.service"); !strings.Contains(u, " --backend-ip 10.0.0.5 --backend-cidr 10.0.0.0/16") {
		t.Fatalf("unit:\n%s", u)
	}
}

// The control-node summary prints where the panel really listens.
func TestControlSummaryListenAddress(t *testing.T) {
	s := controlScript(t)
	for _, want := range []string{
		`*) ip_url="http://$HTTP_HOST:$HTTP_PORT" ;;`,
		`'' | 0.0.0.0 | '[::]' | '::') ;;`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("scripts/install.sh lacks %q", want)
		}
	}
}

func TestUninstallRemovesRunscUnit(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "uninstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"berth-podman-runsc.service", "/run/berth/podman-runsc.sock", `"$ENGINE" = podman`} {
		if !strings.Contains(s, want) {
			t.Fatalf("uninstall.sh lacks %q", want)
		}
	}
}

func runShell(sh, script string, args ...string) (string, error) {
	out, err := exec.Command(sh, append([]string{script}, args...)...).CombinedOutput()
	return string(out), err
}
