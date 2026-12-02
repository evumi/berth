package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestAgentHasNoBuilderDependencies ensures heavy build-only stacks stay in berth-builder
// and never creep back into the long-lived berth-agent binary.
func TestAgentHasNoBuilderDependencies(t *testing.T) {
	cmd := exec.Command("go", "list", "-buildvcs=false", "-f", `{{range .Deps}}{{.}}{{"\n"}}{{end}}`, "github.com/evumi/berth/cmd/berth-agent")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, out)
	}
	forbidden := []string{
		"github.com/evumi/berth/internal/agent/build",
		"github.com/evumi/berth/internal/gitsrc",
		"github.com/moby/buildkit",
		"github.com/railwayapp/railpack",
		"github.com/go-git/go-git",
		"github.com/containerd/containerd",
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		for _, bad := range forbidden {
			if line == bad || strings.HasPrefix(line, bad+"/") {
				t.Errorf("berth-agent unexpectedly depends on %s", line)
			}
		}
	}
}
