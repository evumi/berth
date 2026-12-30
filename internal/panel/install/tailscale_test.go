package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The installer warns about a client that an old Headscale would cut off from older nodes, and
// says nothing about the pinned line or output it cannot read.
func TestTailscaleVersionWarning(t *testing.T) {
	h, err := New(Config{PanelURL: "https://panel.example.com", Mesh: true})
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.Script()
	if err != nil {
		t.Fatal(err)
	}
	script := string(s)
	if !strings.Contains(script, "TS_PINNED='"+core.TailscaleVersion+"'\n") {
		t.Fatal("the pinned Tailscale version is not in the script")
	}
	start := strings.Index(script, "warn_tailscale() {")
	if start < 0 {
		t.Fatal("no warn_tailscale in the script")
	}
	end := strings.Index(script[start:], "\n}\n")
	fn := script[start : start+end+3]
	for _, tc := range []struct {
		version string
		warn    bool
	}{
		{core.TailscaleVersion, false},
		{"1.98.2", false},
		{"1.106.6", true},
		{"1.110.0", true},
		{"2.0.1", true},
		{"unknown", false},
		{"", false},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte("#!/bin/sh\necho '"+tc.version+"'\necho '  tailscale commit: 1.200.0'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh")
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader("set -eu\nTS_PINNED=x\n" + fn + "warn_tailscale\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%q: %v\n%s", tc.version, err, out)
		}
		if got := strings.Contains(string(out), "warning"); got != tc.warn {
			t.Errorf("%q: warned %v, want %v: %s", tc.version, got, tc.warn, out)
		}
	}
}

// The golden image script cannot read the Go constant, and the guides repeat it.
func TestTailscaleVersionCopies(t *testing.T) {
	for file, want := range map[string]string{
		"scripts/golden-image/prepare-berth-node.sh": `TAILSCALE_VERSION="${TAILSCALE_VERSION:-` + core.TailscaleVersion + `}"`,
		"docs/DEPLOYMENT.md":                         "TAILSCALE_VERSION=" + core.TailscaleVersion + " sh",
		"docs/DEPLOYMENT.zh-CN.md":                   "TAILSCALE_VERSION=" + core.TailscaleVersion + " sh",
	} {
		b, err := os.ReadFile(filepath.Join("../../..", file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s does not carry %s", file, want)
		}
	}
}
