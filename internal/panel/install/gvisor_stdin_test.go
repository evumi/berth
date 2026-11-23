package install

import (
	"strings"
	"testing"
)

// runsc chowns its stdio; under SELinux that is denied on an inherited sshd pipe, so the
// probe must not inherit the caller's stdin (both copies of the script).
func TestGVisorProbeDetachesStdin(t *testing.T) {
	for name, body := range map[string]string{"gvisor.sh": gvisorScript, "scripts/install.sh": controlScript(t)} {
		found := false
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, "\"$gv_bin\"") && strings.Contains(line, "'do' /bin/true") {
				found = true
				if !strings.Contains(line, "</dev/null") {
					t.Errorf("%s: runsc probe inherits stdin: %s", name, line)
				}
			}
		}
		if !found {
			t.Errorf("%s: runsc probe line not found", name)
		}
	}
}
