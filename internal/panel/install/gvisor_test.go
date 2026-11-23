package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGVisorBridgeProbe(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{{"ok", 0}, {"dns", 1}, {"http", 1}, {"pull", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			stub := `#!/bin/sh
printf '%s\n' "$*" >>"$CALLS"
case "$1 $2" in
 'image inspect') [ "$FAIL" != pull ]; exit $?;;
 'pull busybox:1.37') exit 1;;
 'network create') echo owned-network;;
esac
if [ "$1" = create ]; then
 case "$*" in *httpd*) echo owned-server;; *) echo owned-client;; esac
fi
if [ "$1" = exec ]; then
 case "$3" in nslookup) [ "$FAIL" != dns ]; exit $?;; wget) [ "$FAIL" != http ]; exit $?;; esac
fi
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(stub), 0755); err != nil {
				t.Fatal(err)
			}
			script := gvisorScript + "\nTMP=\"$PROBE_TMP\"\ntrap 'echo parent-cleanup' 0\ngv_smoke\nexit $?\n"
			path := filepath.Join(dir, "probe.sh")
			if err := os.WriteFile(path, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", path)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+calls, "PROBE_TMP="+dir, "FAIL="+tc.name)
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				if e, ok := err.(*exec.ExitError); ok {
					code = e.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if code != tc.code || !strings.Contains(string(out), "parent-cleanup") {
				t.Fatalf("exit=%d want=%d output=%s", code, tc.code, out)
			}
			b, _ := os.ReadFile(calls)
			log := string(b)
			if tc.name == "pull" {
				if strings.Contains(log, "network create") {
					t.Fatal("created resources without image")
				}
				return
			}
			for _, want := range []string{"--runtime=runsc --network owned-network", "nslookup -timeout=2 berth-dns-target 127.0.0.11", "rm -f owned-client", "rm -f owned-server", "network rm owned-network"} {
				if !strings.Contains(log, want) {
					t.Fatalf("missing %q in %s", want, log)
				}
			}
			if strings.Contains(log, "label=disable") {
				t.Fatalf("Docker probe containers must not carry the Podman SELinux option: %s", log)
			}
			if tc.name != "dns" && !strings.Contains(log, "wget -q -T 5 -O /dev/null http://berth-dns-target:8080/hostname") {
				t.Fatal("HTTP not tested")
			}
			if entries, _ := filepath.Glob(filepath.Join(dir, "gvisor-probe.*")); len(entries) != 0 {
				t.Fatalf("probe dirs left: %v", entries)
			}
		})
	}
}

func TestGVisorFailedProbeRespectsRunningApps(t *testing.T) {
	for _, reload := range []bool{true, false} {
		t.Run(map[bool]string{true: "reload", false: "restart-declined"}[reload], func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			scripts := map[string]string{
				"agent":     `echo "agent $*" >>"$CALLS"`,
				"systemctl": `echo "systemctl $*" >>"$CALLS"; if [ "$1" = reload ]; then [ "$RELOAD" = yes ]; fi`,
				"docker": `echo "docker $*" >>"$CALLS"
case "$1" in
 ps) echo running-user-container;;
 info) case "$*" in *LiveRestore*) echo false;; *) echo absent;; esac;;
esac`,
			}
			for name, body := range scripts {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			body := gvisorScript + `
GV_AGENT="$STUB_AGENT"
info() { :; }
warn() { :; }
gv_smoke() { return 1; }
gv_confirm() { echo confirm >>"$CALLS"; return 1; }
gv_verify
`
			path := filepath.Join(dir, "run.sh")
			_ = os.WriteFile(path, []byte(body), 0600)
			mode := "no"
			if reload {
				mode = "yes"
			}
			cmd := exec.Command("sh", path)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+calls, "STUB_AGENT="+filepath.Join(dir, "agent"), "RELOAD="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			b, _ := os.ReadFile(calls)
			log := string(b)
			if strings.Contains(log, "systemctl restart") {
				t.Fatalf("restarted running applications: %s", log)
			}
			if !strings.Contains(log, "systemctl reload docker.service") || !strings.Contains(log, "--remove --name runsc") {
				t.Fatalf("no safe removal: %s", log)
			}
			if strings.Contains(log, "confirm") == reload {
				t.Fatalf("unexpected confirmation flow: %s", log)
			}
		})
	}
}
