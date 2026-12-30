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

// tailscaleCheck is the part of the rendered script from the variables to the last function, with
// die and warn as the script has them.
func tailscaleCheck(t *testing.T, headscale func() string) string {
	t.Helper()
	script := string(render(t, Config{PanelURL: "https://panel.example.com", Mesh: true, HeadscaleVersion: headscale}))
	const call = "if [ \"$MESH\" = 1 ]; then\n\tcheck_tailscale\nfi\n"
	vars, fns, end := strings.Index(script, "TS_PINNED='"), strings.Index(script, "# warn_tailscale names"), strings.Index(script, call)
	if vars < 0 || fns < vars || end < fns {
		t.Fatal("the Tailscale check is not in the script")
	}
	if download := strings.Index(script, "\ndownload_agent\n"); download < end {
		t.Fatal("the Tailscale check runs after the first change")
	}
	assign, _, _ := strings.Cut(script[vars:], "\nif ")
	return "set -eu\ndie() { echo \"refused: $*\"; exit 1; }\n" + assign + "\n" + script[fns:end]
}

func TestTailscaleCheckKnowsHeadscale(t *testing.T) {
	for _, tc := range []struct {
		headscale, tailscale string
		want                 string // "", "warning" or "refused"
	}{
		{"0.29.7", "1.106.0", "refused"},
		{"0.29.6", "1.110.2-t0a1b2c3", "refused"},
		{"v0.29.7", "2.0.1", "refused"},
		{"0.9.12", "1.106.6", "refused"},
		{"0.29.7", core.TailscaleVersion, ""},
		{"0.29.7", "1.98.2", ""},
		{"0.29.7", "", ""},
		{"0.29.7", "unknown", ""},
		{"0.29.8", "1.106.6", ""},
		{core.HeadscaleVersion, "1.106.6", ""},
		{"0.29.10", "1.106.6", ""},
		{"0.100.0", "1.106.6", ""},
		{"", "1.106.6", "warning"},
		{"", core.TailscaleVersion, ""},
		{"dev", "1.106.6", "warning"},
		{"0.29.7'; echo owned; '", "1.106.6", "warning"},
		{"$(echo owned)", "1.106.6", "warning"},
	} {
		check := tailscaleCheck(t, func() string { return tc.headscale })
		if strings.Contains(check, "owned") {
			t.Fatalf("%q reached the script:\n%s", tc.headscale, check)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte("#!/bin/sh\necho '"+tc.tailscale+"'\necho '  tailscale commit: 1.200.0'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, sh := range shells() {
			cmd := exec.Command(sh)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			cmd.Stdin = strings.NewReader(check + "check_tailscale\necho went-on\n")
			b, err := cmd.CombinedOutput()
			out := string(b)
			got := ""
			switch {
			case strings.Contains(out, "refused"):
				got = "refused"
			case strings.Contains(out, "warning"):
				got = "warning"
			}
			if got != tc.want || (err != nil) != (tc.want == "refused") || strings.Contains(out, "went-on") == (tc.want == "refused") {
				t.Errorf("%s: Headscale %q, Tailscale %q: %q (%v), want %q\n%s", sh, tc.headscale, tc.tailscale, got, err, tc.want, out)
			}
			if tc.want == "refused" && !strings.Contains(out, "apt-get install --allow-downgrades --allow-change-held-packages tailscale="+core.TailscaleVersion+")") {
				t.Errorf("no downgrade command: %s", out)
			}
		}
	}
	// Without the callback the script is the one it was.
	if !strings.Contains(tailscaleCheck(t, nil), "HEADSCALE_VERSION=''\n") {
		t.Error("a nil HeadscaleVersion is not unknown")
	}
}

func TestShellVersionBefore(t *testing.T) {
	check := tailscaleCheck(t, nil)
	for _, tc := range []struct{ a, b, want string }{
		{"0.29.7", "0.29.8", "0"},
		{"0.29.8", "0.29.8", "1"},
		{"0.29.10", "0.29.8", "1"},
		{"0.29.8", "0.29.10", "0"},
		{"0.9.9", "0.29.8", "0"},
		{"0.100.0", "0.29.8", "1"},
		{"1.0.0", "0.29.8", "1"},
		{"1.104.7", "1.106.0", "0"},
		{"1.98.2", "1.106.0", "0"},
		{"1.106", "1.106.0", "1"},
		{"1.105", "1.106.0", "0"},
		{"v1.104.7-t0a1b2c3-g9", "1.106.0", "0"},
		{"1.106.0-pre9", "1.106.0", "1"},
		{"1.106.1+build.3", "1.106.2", "0"},
		{"1.08.0", "1.9.0", "0"},
		{"  1.104.7", "1.106.0", "0"},
		{"", "1.106.0", "2"},
		{"dev", "1.106.0", "2"},
		{"12", "1.106.0", "2"},
		{"1.106.0", "x", "2"},
		{"* 1.2", "1.106.0", "2"},
	} {
		for _, sh := range shells() {
			cmd := exec.Command(sh, "-s", tc.a, tc.b)
			cmd.Stdin = strings.NewReader(check + "R=0\nversion_before \"$1\" \"$2\" || R=$?\necho \"r=$R\"\n")
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != "r="+tc.want+"\n" {
				t.Errorf("%s: version_before %q %q: %v %s, want %s", sh, tc.a, tc.b, err, out, tc.want)
			}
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
