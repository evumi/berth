package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/updates"
)

// The control-node installer (scripts/install.sh) is a standalone script attached to every
// release. It carries copies of values and code that live here; these tests keep them equal.

var controlScriptPath = filepath.Join("..", "..", "..", "scripts", "install.sh")

func controlScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(controlScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestControlInstallerSharesGVisor(t *testing.T) {
	if strings.Contains(gvisorScript, "[[") || strings.Contains(gvisorScript, "]]") {
		t.Fatal("gvisor.sh must not contain template delimiters")
	}
	if !strings.Contains(controlScript(t), gvisorScript) {
		t.Fatal("scripts/install.sh does not carry an exact copy of internal/panel/install/gvisor.sh (copy it between the BEGIN/END gvisor markers)")
	}
	if !strings.Contains(string(render(t, Config{PanelURL: "https://berth.example.com"})), gvisorScript) {
		t.Fatal("the node installer does not include gvisor.sh")
	}
}

func TestControlInstallerPins(t *testing.T) {
	s := controlScript(t)
	for _, want := range []string{
		"RELEASE_PUBKEY='" + updates.ReleasePublicKey + "'",
		"TRAEFIK_IMAGE='" + DefaultTraefikImage + "'",
		"--providers.providersThrottleDuration=200ms",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("scripts/install.sh lacks %q", want)
		}
	}
	if !strings.HasSuffix(s, "\nmain \"$@\"\n") {
		t.Fatal("scripts/install.sh must end with the single main call (a truncated download does nothing)")
	}
	pullIdx := strings.Index(s, `docker pull --quiet "$TRAEFIK_IMAGE"`)
	rmIdx := strings.Index(s, `docker rm -f "$TRAEFIK_NAME"`)
	if pullIdx < 0 || rmIdx < 0 || pullIdx > rmIdx {
		t.Fatalf("scripts/install.sh must pull $TRAEFIK_IMAGE before removing $TRAEFIK_NAME (pull=%d rm=%d)", pullIdx, rmIdx)
	}
}

func TestControlInstallerSyntax(t *testing.T) {
	for _, sh := range shells() {
		if out, err := exec.Command(sh, "-n", controlScriptPath).CombinedOutput(); err != nil {
			t.Fatalf("%s -n: %v\n%s", sh, err, out)
		}
		out, err := exec.Command(sh, controlScriptPath, "--help").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--from-dir") {
			t.Fatalf("%s --help: %v\n%s", sh, err, out)
		}
		// Refused while validating, before any host check.
		for _, bad := range [][]string{{"--domain", "x;id.com"}, {"--http", "$(id):1"}, {"--data-dir", "/etc"}, {"--version", "v1;id"}, {"--purge"}} {
			out, err := exec.Command(sh, append([]string{controlScriptPath}, bad...)...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), bad[0]) {
				t.Fatalf("%s accepted %q:\n%s", sh, bad, out)
			}
		}
	}
}
