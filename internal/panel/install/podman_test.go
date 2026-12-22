package install

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckArgsEngine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "install.sh")
	_ = os.WriteFile(path, render(t, Config{PanelURL: "https://berth.example.com"}), 0o644)
	base := []string{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--check-args"}
	for _, tc := range []struct {
		name string
		args []string
		env  string
		want string // "" = refused
	}{
		{"default", nil, "", "docker"},
		{"flag", []string{"--engine", "podman"}, "", "podman"},
		{"flag=", []string{"--engine=podman"}, "", "podman"},
		{"env", nil, "BERTH_ENGINE=podman", "podman"},
		{"flag over env", []string{"--engine", "docker"}, "BERTH_ENGINE=podman", "docker"},
		{"unknown", []string{"--engine", "crio"}, "", ""},
		{"unknown env", nil, "BERTH_ENGINE=containerd", ""},
		{"injection", []string{"--engine", "podman;id"}, "", ""},
		{"no value", []string{"--engine"}, "", ""},
	} {
		for _, sh := range shells() {
			// --engine last, so "no value" really lacks one.
			cmd := exec.Command(sh, append(append([]string{path}, base...), tc.args...)...)
			cmd.Env = append(os.Environ(), "BERTH_ENGINE=")
			if tc.env != "" {
				cmd.Env = append(cmd.Env, tc.env)
			}
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err == nil {
					t.Errorf("%s %s: accepted:\n%s", sh, tc.name, out)
				}
				continue
			}
			if err != nil || !strings.Contains(string(out), "engine="+tc.want+"\n") {
				t.Errorf("%s %s: %v\n%s", sh, tc.name, err, out)
			}
		}
	}
}

// podmanHost (also used for the Docker default) is a temp root with stub host commands and the rendered installer. The podman
// stub answers the installer's one `info` query with $PODMAN_INFO; every stub logs its call.
type podmanHost struct {
	t                          *testing.T
	root, stubs, calls, script string
}

func newPodmanHost(t *testing.T) *podmanHost {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	dir := t.TempDir()
	h := &podmanHost{t: t, root: filepath.Join(dir, "root"), stubs: filepath.Join(dir, "stubs"), calls: filepath.Join(dir, "calls.log"), script: filepath.Join(dir, "install.sh")}
	bins := filepath.Join(dir, "bins")
	for _, d := range []string{h.root, h.stubs, bins} {
		_ = os.MkdirAll(d, 0o755)
	}
	h.stub("id", `echo 0`)
	h.stub("docker", `echo "docker $*" >>"$CALLS"`)
	h.stub("iptables", `exit 0`)
	h.stub("nft", `echo "nft $*" >>"$CALLS"
case "$*" in "-f -") cat >/dev/null; [ -z "$NFT_FAIL" ] || exit 1;; esac`)
	h.stub("tailscale", `exit 0`)
	h.stub("systemctl", `echo "systemctl $*" >>"$CALLS"
case "$*" in "$SYSTEMCTL_FAIL") exit 1;; esac`)
	h.stub("podman", `echo "podman $*" >>"$CALLS"
case "$*" in
 *"info --format"*) [ "$PODMAN_INFO" != down ] || exit 125; echo "$PODMAN_INFO";;
 "container inspect"*) exit 1;;
esac`)
	if _, err := exec.LookPath("sha256sum"); err != nil {
		if _, err := exec.LookPath("shasum"); err != nil {
			t.Skip("no sha256sum or shasum")
		}
		h.stub("sha256sum", `exec shasum -a 256 "$@"`)
	}
	agent := []byte("#!/bin/sh\necho \"agent $* engine=${BERTH_CONTAINER_ENGINE:-unset} socket=${BERTH_ENGINE_SOCKET:-unset} token=${BERTH_JOIN_TOKEN:-unset}\" >>\"$CALLS\"\n")
	for _, b := range binaries {
		_ = os.WriteFile(filepath.Join(bins, b), agent, 0o755)
	}
	var handler *Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	var err error
	handler, err = New(Config{PanelURL: srv.URL, BinDir: bins, RegistryAddr: func() string { return "100.64.0.1:5000" }})
	if err != nil {
		t.Fatal(err)
	}
	s, err := handler.Script()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(h.script, s, 0o644)
	return h
}

func (h *podmanHost) stub(name, body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// run executes the installer; env entries are KEY=value and override the defaults.
func (h *podmanHost) run(env []string, args ...string) (out, calls string, err error) {
	_ = os.Remove(h.calls)
	cmd := exec.Command("sh", append([]string{h.script}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+h.stubs+":"+os.Getenv("PATH"), "BERTH_INSTALL_ROOT="+h.root, "CALLS="+h.calls,
		"PODMAN_INFO=6.1.3 false v2", "SYSTEMCTL_FAIL=", "BERTH_ENGINE=", "BERTH_ENGINE_SOCKET=unix:///elsewhere.sock")
	cmd.Env = append(cmd.Env, env...)
	b, err := cmd.CombinedOutput()
	c, _ := os.ReadFile(h.calls)
	return string(b), string(c), err
}

func (h *podmanHost) unit(name string) string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, "etc/systemd/system", name))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

// TestPodmanInstallFlow: --engine podman never calls Docker, checks and enables Podman's units,
// trusts the registry in /etc/containers/certs.d and writes units ordered after podman.socket.
func TestPodmanInstallFlow(t *testing.T) {
	h := newPodmanHost(t)
	join := []string{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP}
	out, c, err := h.run(nil, append(join, "--engine", "podman", "--ingress")...)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	dataDir := h.root + "/var/lib/berth/agent"
	for _, want := range []string{
		"systemctl enable --now podman.socket\n",
		"podman --url unix:///run/podman/podman.sock info --format",
		"systemctl enable podman-restart.service\n",
		"agent trust-registry --data-dir " + dataDir + " --server 100.64.0.1:5000 --certs-dir " + h.root + "/etc/containers/certs.d engine=podman socket=unset",
		// The stub agent says Podman already finds runsc: nothing is registered or restarted.
		"agent setup-runtime --check --name runsc engine=podman socket=unset",
		"podman run -d --name berth-traefik --restart unless-stopped --network host --label berth.system=traefik -v " + dataDir + "/traefik/dynamic:" + dataDir + "/traefik/dynamic:ro,z docker.io/library/" + DefaultTraefikImage,
		"systemctl enable berth-agent.service", "systemctl restart berth-agent.service",
	} {
		if !strings.Contains(c, want) {
			t.Fatalf("missing call %q in:\n%s", want, c)
		}
	}
	for _, bad := range []string{"docker ", "docker.service", "systemctl restart podman", "127.0.0.11", "/etc/docker"} {
		if strings.Contains(c, bad) {
			t.Fatalf("Podman install made a call with %q:\n%s", bad, c)
		}
	}
	unit, dp := h.unit("berth-agent.service"), h.unit("berth-dataplane.service")
	for _, want := range []string{
		"ExecStart=/usr/local/bin/berth-agent run --panel " + goodPanel + " --data-dir " + dataDir + " --container-engine podman --traefik-api",
		"After=network-online.target podman.socket tailscaled.service\n",
		"Wants=network-online.target podman.socket berth-dataplane.service\n",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("agent unit lacks %q:\n%s", want, unit)
		}
	}
	if !strings.Contains(dp, "After=network-online.target podman.socket\n") || strings.Contains(unit+dp, "docker") {
		t.Fatalf("units:\n%s\n%s", unit, dp)
	}

	// The installed node keeps its engine: no silent switch back to Docker, and --gvisor-only
	// follows the unit without being told.
	if out, c, err := h.run(nil, join...); err == nil || !strings.Contains(out, "cannot switch engines in place") || strings.Contains(c, "docker ") || strings.Contains(c, "agent ") {
		t.Fatalf("reinstall with Docker over a Podman node: %v\n%s\n%s", err, out, c)
	}
	out, c, err = h.run(nil, "--gvisor-only")
	if err != nil || !strings.Contains(out, "gVisor is active") || !strings.Contains(c, "agent setup-runtime --check --name runsc engine=podman") || strings.Contains(c, "docker ") {
		t.Fatalf("--gvisor-only on a Podman node: %v\n%s\n%s", err, out, c)
	}
	if out, _, err := h.run(nil, "--gvisor-only", "--engine", "docker"); err == nil || !strings.Contains(out, "cannot switch engines in place") {
		t.Fatalf("--gvisor-only --engine docker on a Podman node: %v\n%s", err, out)
	}
}

// TestDockerStaysDefault: without --engine the installer behaves as before the Podman option:
// Docker's CLI, certs.d and unit ordering, and nothing of Podman's is called or enabled.
func TestDockerStaysDefault(t *testing.T) {
	h := newPodmanHost(t)
	h.stub("docker", `echo "docker $*" >>"$CALLS"; case "$1" in container) exit 1;; esac; exit 0`)
	out, c, err := h.run(nil, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--ingress")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	dataDir := h.root + "/var/lib/berth/agent"
	for _, want := range []string{
		"docker info\n",
		"agent trust-registry --data-dir " + dataDir + " --server 100.64.0.1:5000 --certs-dir " + h.root + "/etc/docker/certs.d engine=docker",
		"agent setup-runtime --check --name runsc engine=docker",
		"docker exec  nslookup -timeout=2 berth-dns-target 127.0.0.11\n",
		"docker run -d --name berth-traefik --restart unless-stopped --network host --label berth.system=traefik -v " + dataDir + "/traefik/dynamic:" + dataDir + "/traefik/dynamic:ro " + DefaultTraefikImage,
	} {
		if !strings.Contains(c, want) {
			t.Fatalf("missing call %q in:\n%s", want, c)
		}
	}
	if strings.Contains(c, "podman") || strings.Contains(c, "/etc/containers") {
		t.Fatalf("Docker install touched Podman:\n%s", c)
	}
	unit, dp := h.unit("berth-agent.service"), h.unit("berth-dataplane.service")
	for _, want := range []string{
		"ExecStart=/usr/local/bin/berth-agent run --panel " + goodPanel + " --data-dir " + dataDir + " --traefik-api http://127.0.0.1:8082 --traefik-metrics http://127.0.0.1:8083/metrics --edge 127.0.0.1:8090\n",
		"After=network-online.target docker.service tailscaled.service\n",
		"Wants=network-online.target docker.service berth-dataplane.service\n",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("agent unit lacks %q:\n%s", want, unit)
		}
	}
	if !strings.Contains(dp, "After=network-online.target docker.service\n") || strings.Contains(unit+dp, "podman") {
		t.Fatalf("units:\n%s\n%s", unit, dp)
	}
	// A Docker node cannot be flipped to Podman by rerunning the installer either.
	if out, c, err := h.run(nil, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--engine", "podman"); err == nil || !strings.Contains(out, "cannot switch engines in place") || strings.Contains(c, "podman") {
		t.Fatalf("reinstall with Podman over a Docker node: %v\n%s\n%s", err, out, c)
	}
}

// TestPodmanPrerequisites: a host that cannot run the Podman backend is refused before anything
// is installed, and Docker is never used instead.
func TestPodmanPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     []string
		missing string // stub to remove
		want    string
	}{
		{"no podman", nil, "podman", "Podman is not installed"},
		{"no iptables", nil, "iptables", "iptables command is required"},
		{"no nft", nil, "nft", "nft command is required"},
		{"kernel without fib", []string{"NFT_FAIL=1"}, "", "lacks the nftables fib expression"},
		{"no socket unit", []string{"SYSTEMCTL_FAIL=enable --now podman.socket"}, "", "could not enable podman.socket"},
		{"socket silent", []string{"PODMAN_INFO=down"}, "", "does not answer on /run/podman/podman.sock"},
		{"too old", []string{"PODMAN_INFO=5.8.10 false v2"}, "", "Podman 5.8.10 is too old"},
		{"major too old", []string{"PODMAN_INFO=4.9.4 false v2"}, "", "Podman 4.9.4 is too old"},
		{"garbage version", []string{"PODMAN_INFO=unknown false v2"}, "", "cannot read the Podman version"},
		{"rootless", []string{"PODMAN_INFO=6.1.3 true v2"}, "", "rootless"},
		{"cgroup v1", []string{"PODMAN_INFO=6.1.3 false v1"}, "", "cgroup v2"},
		{"no restart unit", []string{"SYSTEMCTL_FAIL=enable podman-restart.service"}, "", "could not enable podman-restart.service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPodmanHost(t)
			if tc.missing != "" {
				_ = os.Remove(filepath.Join(h.stubs, tc.missing))
				if p, err := exec.LookPath(tc.missing); err == nil {
					t.Skipf("a real %s is on PATH (%s)", tc.missing, p)
				}
			}
			out, c, err := h.run(tc.env, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--engine", "podman")
			if err == nil || !strings.Contains(out, "--engine podman: ") || !strings.Contains(out, tc.want) {
				t.Fatalf("want refusal with %q, got %v:\n%s", tc.want, err, out)
			}
			if strings.Contains(c, "docker ") || strings.Contains(c, "agent ") {
				t.Fatalf("refused host was touched:\n%s", c)
			}
			if _, err := os.Stat(filepath.Join(h.root, "usr/local/bin/berth-agent")); err == nil {
				t.Fatal("agent installed on a refused host")
			}
		})
	}
	// Accepted versions, including pre-releases of the minimum.
	for _, v := range []string{"6.0.0", "6.0.0-rc1", "6.2.0", "10.0.0"} {
		h := newPodmanHost(t)
		if out, _, err := h.run([]string{"PODMAN_INFO=" + v + " false v2"}, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--engine", "podman", "--no-gvisor"); err != nil {
			t.Fatalf("Podman %s refused: %v\n%s", v, err, out)
		}
	}
}

// gvisorPodman runs gvisor.sh functions with GV_ENGINE=podman against stubs. The agent stub
// reports runsc as loaded once $STATE/loaded exists; `systemctl restart podman.service`
// creates it when a drop-in is registered and removes it otherwise.
func gvisorPodman(t *testing.T, body string, env ...string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	for name, stub := range map[string]string{
		"agent": `echo "agent $* engine=${BERTH_CONTAINER_ENGINE:-unset}" >>"$CALLS"
case "$*" in
 *--check*) [ -e "$STATE/loaded" ] || exit 3;;
 *--remove*) rm -f "$STATE/registered";;
 *--path*) : >"$STATE/registered"; echo "changed: restart podman.service to load the runtime";;
esac`,
		"systemctl": `echo "systemctl $*" >>"$CALLS"
if [ "$*" = "restart podman.service" ]; then
 if [ -e "$STATE/registered" ]; then : >"$STATE/loaded"; else rm -f "$STATE/loaded"; fi
fi`,
		"podman": `echo "podman $*" >>"$CALLS"`,
		"docker": `echo "docker $*" >>"$CALLS"`,
		"runsc":  `case "$1" in --version) echo "runsc version release-20260101.0";; esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+stub+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := gvisorScript + `
GV_ENGINE=podman
BERTH_CONTAINER_ENGINE=podman
export BERTH_CONTAINER_ENGINE
GV_AGENT="$STATE/agent"
ROOT="$STATE/root"
TMP="$STATE"
YES=0
step() { :; }
info() { echo "info: $*"; }
warn() { echo "warn: $*"; }
gv_confirm() { echo confirm >>"$CALLS"; return 1; }
` + body
	path := filepath.Join(dir, "run.sh")
	_ = os.WriteFile(path, []byte(script), 0o600)
	cmd := exec.Command("sh", path)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+calls, "STATE="+dir)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, _ := os.ReadFile(calls)
	return string(out) + string(b)
}

// TestGVisorPodman: on Podman the runtime is registered through the agent's drop-in and loaded
// by restarting podman.service, never by touching Docker or asking about running containers.
func TestGVisorPodman(t *testing.T) {
	never := []string{"docker ", "docker.service", "LiveRestore", "confirm", "daemon.json", "127.0.0.11"}
	for _, tc := range []struct {
		name  string
		body  string
		state string // extra state file
		want  []string
		not   []string
	}{
		{
			name: "register",
			body: "gv_smoke() { return 0; }\ngvisor_setup\necho \"ready=$GV_READY new=$GV_NEW\"\n",
			want: []string{
				"agent setup-runtime --name runsc --path ", "/runsc engine=podman",
				"info: /etc/containers/containers.conf.d: changed",
				"systemctl restart podman.service",
				"podman --url unix:///run/podman/podman.sock info",
				"Podman runs containers with runsc", "ready=1 new=1",
			},
		},
		{
			name:  "already loaded",
			body:  "gv_smoke() { return 0; }\ngvisor_setup\necho \"ready=$GV_READY new=$GV_NEW\"\n",
			state: "loaded",
			// The runsc API unit is new here, so the agent restarts to pick it up.
			want: []string{"Podman already has the runsc runtime", "ready=1 new=1", "systemctl enable --now berth-podman-runsc.service"},
			not:  []string{"systemctl restart", "--path"},
		},
		{
			name: "probe fails",
			body: "gv_smoke() { return 1; }\ngvisor_setup\necho \"ready=$GV_READY new=$GV_NEW\"\n",
			want: []string{"agent setup-runtime --remove --name runsc engine=podman", "ready=0 new=1"},
		},
		{
			name: "smoke",
			body: "gv_smoke\necho \"smoke=$?\"\n",
			want: []string{
				"podman image inspect docker.io/library/busybox:1.37",
				"podman create --runtime=runsc --network ", "--network-alias berth-dns-target",
				"--security-opt no-new-privileges --security-opt label=disable docker.io/library/busybox:1.37 httpd",
				"--security-opt no-new-privileges --security-opt label=disable docker.io/library/busybox:1.37 sleep 60",
				" nslookup -timeout=2 berth-dns-target\n",
				" wget -q -T 5 -O /dev/null http://berth-dns-target:8080/hostname\n",
				"smoke=0",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var env []string
			if tc.state != "" {
				env = append(env, "PRESET="+tc.state)
			}
			log := gvisorPodman(t, `[ -z "${PRESET:-}" ] || : >"$STATE/$PRESET"`+"\n"+tc.body, env...)
			for _, want := range tc.want {
				if !strings.Contains(log, want) {
					t.Fatalf("missing %q in:\n%s", want, log)
				}
			}
			for _, bad := range append(never, tc.not...) {
				if strings.Contains(log, bad) {
					t.Fatalf("unexpected %q in:\n%s", bad, log)
				}
			}
		})
	}
}

// Running the installer again on an ingress node (a repair, an upgrade) replaces Traefik only once
// the new image is here: a registry that does not answer must not take the node's sites down.
func TestFailedTraefikPullKeepsTheRunningOne(t *testing.T) {
	h := newPodmanHost(t)
	h.stub("docker", `echo "docker $*" >>"$CALLS"; case "$1 $2" in "image inspect") exit 1;; pull*) exit 1;; esac; exit 0`)
	join := []string{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--ingress"}
	out, c, err := h.run(nil, join...)
	if err == nil || !strings.Contains(out, "could not pull") {
		t.Fatalf("a failed pull was not reported: %v\n%s", err, out)
	}
	if !strings.Contains(c, "docker pull "+DefaultTraefikImage) || strings.Contains(c, "rm -f berth-traefik") {
		t.Fatalf("calls:\n%s", c)
	}
	h.stub("docker", `echo "docker $*" >>"$CALLS"; case "$1 $2" in "image inspect") exit 1;; esac; exit 0`)
	if out, c, err = h.run(nil, join...); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if pull, rm := strings.Index(c, "docker pull "), strings.Index(c, "docker rm -f berth-traefik"); pull < 0 || rm < pull {
		t.Fatalf("calls:\n%s", c)
	}
}
