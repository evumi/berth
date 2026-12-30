package install

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"
)

// fakeContainer has the fields of a container that uninstall.sh reads, under the names the
// engine's inspect templates use.
type fakeContainer struct {
	Id, Name string
	Config   struct {
		Image  string
		Labels map[string]string
	}
	Mounts []string
	Nodes  string // what `headscale nodes list` prints in it ("": the command fails)
	Stuck  bool   // cannot be removed
}

// TestMain doubles as the docker command of uninstallHost: its stub runs the test binary again.
func TestMain(m *testing.M) {
	if state := os.Getenv("BERTH_FAKE_DOCKER"); state != "" {
		if err := fakeDocker(state, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeDocker(state string, args []string) error {
	b, err := os.ReadFile(state)
	if err != nil {
		return err // down
	}
	var all []*fakeContainer
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	find := func(ref string) (*fakeContainer, error) {
		for _, c := range all {
			if c.Id == ref || c.Name == "/"+ref {
				return c, nil
			}
		}
		return nil, fmt.Errorf("no such container: %s", ref)
	}
	last := args[len(args)-1]
	switch {
	case args[0] == "ps":
		kind, value, _ := strings.Cut(last, "=")
		for _, c := range all {
			_, labelled := c.Config.Labels[value]
			if (kind == "label" && labelled) || (kind == "volume" && slices.Contains(c.Mounts, value)) {
				fmt.Println(c.Id)
			}
		}
	case args[0] == "container" && args[1] == "inspect":
		c, err := find(last)
		if err != nil || args[2] != "-f" {
			return err
		}
		tmpl, err := template.New("").Parse(args[3])
		if err != nil {
			return err
		}
		if err := tmpl.Execute(os.Stdout, c); err != nil {
			return err
		}
		fmt.Println()
	case args[0] == "exec":
		c, err := find(args[1])
		if err != nil {
			return err
		}
		if c.Nodes == "" || strings.Join(args[2:], " ") != "headscale nodes list --output json" {
			return fmt.Errorf("container %s is not running", args[1])
		}
		fmt.Println(c.Nodes)
	case args[0] == "rm":
		c, err := find(last)
		if err != nil {
			return err
		}
		if c.Stuck {
			return fmt.Errorf("cannot remove %s", last)
		}
		b, err := json.Marshal(slices.DeleteFunc(all, func(o *fakeContainer) bool { return o == c }))
		if err != nil {
			return err
		}
		return os.WriteFile(state, b, 0o644)
	}
	return nil
}

// uninstallHost is a control node in a temp directory: uninstall.sh with its absolute paths
// moved there, and only stubs and the system's basic tools in PATH.
type uninstallHost struct {
	t                          *testing.T
	root, stubs, calls, script string
	state                      string
}

func newUninstallHost(t *testing.T, containers ...*fakeContainer) *uninstallHost {
	t.Helper()
	// Not t.TempDir: the script refuses a path with the characters a test's name can have.
	dir, err := os.MkdirTemp("", "uninstall")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := &uninstallHost{t: t, root: filepath.Join(dir, "root"), stubs: filepath.Join(dir, "stubs"),
		calls: filepath.Join(dir, "calls.log"), script: filepath.Join(dir, "uninstall.sh"), state: filepath.Join(dir, "docker.json")}
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "uninstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var moves []string
	for _, p := range []string{"/etc/", "/opt/berth", "/usr/local/", "/usr/share/", "/var/lib/berth", "/run/berth", "/run/systemd", "/sys/fs/"} {
		moves = append(moves, p, h.root+p)
	}
	// The temp directory may be under /tmp, which the script refuses as a data directory.
	s := strings.NewReplacer(append(moves, " | /tmp/*)", ")")...).Replace(string(b))
	h.file("../uninstall.sh", s)
	for _, d := range []string{"run/systemd/system", "etc/systemd/system"} {
		h.mkdir(d)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h.stub("docker", `echo "docker $*" >>"$CALLS"
BERTH_FAKE_DOCKER="$STATE" exec '`+exe+`' "$@"`)
	h.stub("uname", `echo Linux`)
	h.stub("id", `[ "$1" = -u ] && echo 0`)
	h.stub("systemctl", `echo "systemctl $*" >>"$CALLS"
case "$1 $3" in "is-active $ACTIVE") exit 0;; is-*) exit 1;; esac`)
	for _, c := range []string{"podman", "iptables", "ip6tables", "ip", "tailscale", "openssl", "getent", "userdel", "deluser", "apt-get"} {
		h.stub(c, `echo "`+c+` $*" >>"$CALLS"; exit 1`)
	}
	for _, f := range []string{
		"var/lib/berth/panel/berth.db", "var/lib/berth/panel/master.key",
		"var/lib/berth/headscale/db.sqlite", "var/lib/berth/headscale/noise_private.key",
		"var/lib/berth/headscale-backups/20260101-000000/db.sqlite", "var/lib/berth/headscale-ops/op.json",
		"etc/berth/headscale/config.yaml", "etc/berth/panel.env",
	} {
		h.file(f, "x\n")
	}
	h.setContainers(containers)
	return h
}

func (h *uninstallHost) mkdir(path string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Join(h.root, path), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *uninstallHost) file(path, content string) {
	h.t.Helper()
	h.mkdir(filepath.Dir(path))
	if err := os.WriteFile(filepath.Join(h.root, path), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *uninstallHost) stub(name, body string) {
	h.t.Helper()
	if err := os.MkdirAll(h.stubs, 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *uninstallHost) run(active string, args ...string) (out, calls string) {
	h.t.Helper()
	cmd := exec.Command("bash", append([]string{h.script}, args...)...)
	cmd.Env = []string{"PATH=" + h.stubs + ":/usr/bin:/bin", "CALLS=" + h.calls, "STATE=" + h.state, "ACTIVE=" + active}
	b, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("uninstall.sh: %v\n%s", err, b)
	}
	c, _ := os.ReadFile(h.calls)
	return string(b), string(c)
}

func (h *uninstallHost) exists(path string) bool {
	_, err := os.Lstat(filepath.Join(h.root, path))
	return err == nil
}

// left are the names of the containers that still exist.
func (h *uninstallHost) left() []string {
	h.t.Helper()
	b, err := os.ReadFile(h.state)
	if err != nil {
		h.t.Fatal(err)
	}
	var all []*fakeContainer
	if err := json.Unmarshal(b, &all); err != nil {
		h.t.Fatal(err)
	}
	names := []string{}
	for _, c := range all {
		names = append(names, strings.TrimPrefix(c.Name, "/"))
	}
	return names
}

func fakeHeadscale(name, image string, labels ...string) *fakeContainer {
	c := &fakeContainer{Name: "/" + name}
	c.Config.Image = image
	for _, l := range labels {
		if c.Config.Labels == nil {
			c.Config.Labels = map[string]string{}
		}
		k, v, _ := strings.Cut(l, "=")
		c.Config.Labels[k] = v
	}
	return c
}

const (
	hsImage   = "headscale/headscale:0.29.9@sha256:0123"
	hsImageID = "sha256:89c0e4af252427fbc5b36c06dd0cdfe7c0eec660005fd3a80fe3331d78f5568b"
)

var headscaleDirs = []string{"var/lib/berth/headscale", "var/lib/berth/headscale-backups", "var/lib/berth/headscale-ops", "etc/berth/headscale"}

func TestUninstallHeadscale(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		env        string // panel.env
		containers []*fakeContainer
		mounted    bool // the first container uses Berth's directories
		left       []string
		keepDirs   bool
	}{
		{name: "by image", containers: []*fakeContainer{fakeHeadscale("berth-headscale", hsImage)}},
		{name: "moved by a panel move", containers: []*fakeContainer{fakeHeadscale("berth-headscale", hsImageID, "berth.panel-move=pmv_1")}},
		{name: "managed, with the version before it", containers: []*fakeContainer{
			fakeHeadscale("berth-headscale", hsImageID, "berth.headscale=managed"), fakeHeadscale("berth-headscale-prev", "headscale/headscale:0.29.7")}},
		{name: "label without a value", containers: []*fakeContainer{fakeHeadscale("berth-headscale", hsImageID, "berth.headscale")}},
		{name: "none", keepDirs: false},
		{name: "unknown image", containers: []*fakeContainer{fakeHeadscale("berth-headscale", hsImageID)},
			left: []string{"berth-headscale"}, keepDirs: true},
		{name: "unknown old version", containers: []*fakeContainer{fakeHeadscale("berth-headscale", hsImage), fakeHeadscale("berth-headscale-prev", hsImageID)},
			left: []string{"berth-headscale-prev"}, keepDirs: true},
		{name: "custom name", env: "BERTH_HEADSCALE_CONTAINER=\"mesh.hs\"\n", mounted: true,
			containers: []*fakeContainer{fakeHeadscale("mesh.hs", hsImage), fakeHeadscale("mesh.hs-prev", hsImageID, "berth.panel-move=pmv_1")}},
		{name: "custom name by flag", env: "BERTH_PANEL_EXTRA_ARGS=--mesh --headscale-container mesh\n", mounted: true,
			containers: []*fakeContainer{fakeHeadscale("mesh", hsImage)}},
		{name: "custom name, not Berth's directories", env: "BERTH_HEADSCALE_CONTAINER=mesh\n",
			containers: []*fakeContainer{fakeHeadscale("mesh", hsImage)}, left: []string{"mesh"}, keepDirs: true},
		{name: "malformed name is never run", env: "BERTH_HEADSCALE_CONTAINER=$(touch owned)\n",
			containers: []*fakeContainer{fakeHeadscale("berth-headscale", hsImage)}},
		{name: "unknown container on the data", mounted: true,
			containers: []*fakeContainer{fakeHeadscale("other", "registry.example.com/hs:1")}, left: []string{"other"}, keepDirs: true},
		{name: "cannot be removed", containers: []*fakeContainer{func() *fakeContainer {
			c := fakeHeadscale("berth-headscale", hsImage)
			c.Stuck = true
			return c
		}()}, left: []string{"berth-headscale"}, keepDirs: true},
		{name: "another container with a similar name", containers: []*fakeContainer{fakeHeadscale("berth-headscale-ui", "example/ui:1")},
			left: []string{"berth-headscale-ui"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newUninstallHost(t)
			if tc.mounted {
				tc.containers[0].Mounts = []string{filepath.Join(h.root, "etc/berth/headscale"), filepath.Join(h.root, "var/lib/berth/headscale")}
			}
			h.setContainers(tc.containers)
			h.file("etc/berth/panel.env", tc.env)
			before := h.left()

			// Neither a dry run nor --keep-data touches Headscale.
			h.run("", "--purge")
			out, _ := h.run("", "--keep-data", "--yes")
			if got := h.left(); !slices.Equal(got, before) {
				t.Fatalf("containers after --keep-data: %q, want %q\n%s", got, before, out)
			}
			for _, d := range headscaleDirs {
				if !h.exists(d) {
					t.Fatalf("--keep-data removed %s\n%s", d, out)
				}
			}

			out, _ = h.run("", "--purge", "--yes")
			if got := h.left(); !slices.Equal(got, append([]string{}, tc.left...)) {
				t.Fatalf("containers left: %q, want %q\n%s", got, tc.left, out)
			}
			for _, d := range headscaleDirs {
				if h.exists(d) != tc.keepDirs {
					t.Errorf("%s: exists %v, want %v\n%s", d, !tc.keepDirs, tc.keepDirs, out)
				}
				if tc.keepDirs && !strings.Contains(out, "kept: "+filepath.Join(h.root, d)+" (a Headscale container") {
					t.Errorf("nothing said about keeping %s:\n%s", d, out)
				}
			}
			if h.exists("etc/berth/panel.env") || h.exists("var/lib/berth/panel") {
				t.Errorf("the rest was not purged:\n%s", out)
			}
			if !tc.keepDirs && h.exists("etc/berth") {
				t.Errorf("/etc/berth is left:\n%s", out)
			}
		})
	}
}

func (h *uninstallHost) setContainers(cs []*fakeContainer) {
	h.t.Helper()
	for i, c := range cs {
		c.Id = fmt.Sprintf("%064d", i+1)
	}
	b, err := json.Marshal(cs)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.state, b, 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// Berth keeps Headscale's files in the default directory whatever --data-dir says.
func TestUninstallHeadscaleWithAnotherDataDir(t *testing.T) {
	t.Parallel()
	h := newUninstallHost(t)
	c := fakeHeadscale("mesh", hsImage)
	c.Mounts = []string{filepath.Join(h.root, "var/lib/berth/headscale")}
	h.setContainers([]*fakeContainer{c})
	h.file("srv/berth/headscale-backups/20260101-000000/db.sqlite", "x")
	out, _ := h.run("", "--purge", "--yes", "--data-dir", filepath.Join(h.root, "srv/berth"))
	for _, d := range append([]string{"srv/berth/headscale-backups"}, headscaleDirs...) {
		if h.exists(d) {
			t.Errorf("%s is left\n%s", d, out)
		}
	}
	if got := h.left(); len(got) != 0 {
		t.Errorf("containers left: %q\n%s", got, out)
	}
}

func TestUninstallRemovesTheHostsLineOfAMove(t *testing.T) {
	t.Parallel()
	const own, moved = "127.0.0.1 localhost\n127.0.0.1 mesh.example.com\n", "127.0.0.1 mesh.example.com # berth panel move pmv_1: the panel calls Headscale by this name\n"
	for mode, want := range map[string]string{"--purge": own, "--keep-data": own + moved} {
		h := newUninstallHost(t)
		// BSD sed wants a suffix after -i; the script runs on Linux only.
		h.stub("sed", `[ "$1" = -i ] || exec /usr/bin/sed "$@"; /usr/bin/sed "$2" "$3" >"$3.new" && mv "$3.new" "$3"`)
		h.file("etc/hosts", own+moved)
		out, _ := h.run("", mode, "--yes")
		if b, _ := os.ReadFile(filepath.Join(h.root, "etc/hosts")); string(b) != want {
			t.Errorf("%s: %q\n%s", mode, b, out)
		}
	}
}

// An engine that does not answer may still hold a Headscale container.
func TestUninstallKeepsHeadscaleDataWithoutTheEngine(t *testing.T) {
	t.Parallel()
	h := newUninstallHost(t)
	if err := os.Remove(h.state); err != nil {
		t.Fatal(err)
	}
	out, _ := h.run("", "--purge", "--yes")
	for _, d := range headscaleDirs {
		if !h.exists(d) {
			t.Errorf("%s was removed\n%s", d, out)
		}
	}
}

func TestUninstallHeadscaleOperation(t *testing.T) {
	t.Parallel()
	const stop = "systemctl stop berth-headscale-op.service\n"
	h := newUninstallHost(t, fakeHeadscale("berth-headscale", hsImage))
	if out, calls := h.run("berth-headscale-op.service", "--yes"); strings.Contains(calls, stop) || !strings.Contains(out, "left running: berth-headscale-op.service") {
		t.Fatalf("--keep-data stopped a running operation:\n%s", out)
	}
	_, calls := h.run("berth-headscale-op.service", "--purge", "--yes")
	i, j := strings.Index(calls, stop), strings.Index(calls, "docker rm -f -- berth-headscale\n")
	if i < 0 || j < i {
		t.Fatalf("the operation was not stopped before its container was removed:\n%s", calls)
	}
}

func TestUninstallWarnsAboutTheMesh(t *testing.T) {
	t.Parallel()
	const others = "lose the mesh's control plane for good"
	node := func(n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat("\n\t{\n\t\t\"id\": 1,\n\t\t\"machine_key\": \"mkey:0\"\n\t},", n), ",") + "\n]"
	}
	for _, tc := range []struct {
		name, nodes string
		want        string // "" = no warning
	}{
		{"three nodes", node(3), "3 nodes are registered"},
		{"only this machine", node(1), ""},
		{"no node", "[]", ""},
		{"no node, null", "null", ""},
		{"stopped", "", "If other nodes still use it"},
		{"unreadable", "oops", "If other nodes still use it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := fakeHeadscale("berth-headscale", hsImage)
			c.Nodes = tc.nodes
			h := newUninstallHost(t, c)
			if out, _ := h.run(""); strings.Contains(out, others) {
				t.Fatalf("--keep-data warned:\n%s", out)
			}
			for _, args := range [][]string{{"--purge"}, {"--purge", "--yes"}} {
				out, _ := h.run("", args...)
				at := strings.Index(out, others)
				if (at >= 0) != (tc.want != "") || !strings.Contains(out, tc.want) {
					t.Fatalf("%q: want %q:\n%s", args, tc.want, out)
				}
				if at > strings.Index(out, "==> systemd units") {
					t.Fatalf("the warning comes after the first change:\n%s", out)
				}
			}
		})
	}
	h := newUninstallHost(t)
	if out, _ := h.run("", "--purge"); strings.Contains(out, others) {
		t.Fatalf("a machine without Headscale warned:\n%s", out)
	}
}
