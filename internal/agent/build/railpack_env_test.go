package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/redact"
)

func TestCheckRailpackEnv(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "railpack.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		env map[string]string
		ok  bool
	}{
		{map[string]string{"RAILPACK_CONFIG_FILE": "railpack.json"}, true},
		{map[string]string{"RAILPACK_CONFIG_FILE": "conf/missing.json"}, true}, // Railpack reports it
		{map[string]string{"RAILPACK_BUILD_CMD": "cd .. && make"}, true},       // runs in the container
		{map[string]string{"RAILPACK_CONFIG_FILE": "/etc/hostname"}, false},
		{map[string]string{"RAILPACK_CONFIG_FILE": "../../../../etc/hostname"}, false},
		{map[string]string{"RAILPACK_CONFIG_FILE": "a/../../x"}, false},
		{map[string]string{"RAILPACK_CONFIG_FILE": "out/x.json"}, false},
		{map[string]string{"RAILPACK_SHELL_SCRIPT": "../start.sh"}, false},
		{map[string]string{"RAILPACK_STATIC_FILE_ROOT": "/"}, false},
		{map[string]string{"RAILPACK_SOMETHING_PATH": "/var/lib"}, false},
	}
	for _, tt := range tests {
		err := checkRailpackEnv(root, tt.env)
		if (err == nil) != tt.ok {
			t.Errorf("%v: err = %v, want ok=%v", tt.env, err, tt.ok)
		}
		if err != nil && strings.Contains(err.Error(), outside) {
			t.Errorf("error reveals the resolved path: %v", err)
		}
	}
}

// The check runs before mise is installed or Railpack reads anything.
func TestPlanRailpackRefusesConfigOutsideSource(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"RAILPACK_CONFIG_FILE": "../../../../../../../../etc/hostname"}
	err = planRailpack(context.Background(), root, t.TempDir(), env, newLineWriter(NewRedactor(nil), nil))
	if err == nil || !strings.Contains(err.Error(), "RAILPACK_CONFIG_FILE") {
		t.Fatalf("err = %v", err)
	}
}

func TestSummarizeBoundsRailpackMessages(t *testing.T) {
	long := "error reading package.json: " + strings.Repeat("x", 5000)
	if got := summarize(nil, long); len(got) > maxRailpackMsgLen+3 {
		t.Errorf("len %d", len(got))
	}
	if got := summarize(nil, "parse failed\nroot:x:0:0:root:/root:/bin/bash\n"); strings.Contains(got, "root:x") {
		t.Errorf("multi-line content kept: %q", got)
	}
	if got := summarize(nil, "a\x1b[31mb"); strings.ContainsRune(got, 0x1b) {
		t.Errorf("control bytes kept: %q", got)
	}
}

// A value past the length limit or the first line used to be cut first and then no longer
// matched, so its prefix reached the build log and the error.
func TestSummarizeRedactsBeforeCutting(t *testing.T) {
	const secret = "sk_live_0123456789abcdefghijklmnop"
	red := NewRedactor([]string{secret, "line-one-of-key\nline-two-of-key", "tab\tinside-value"})
	cases := []struct{ name, msg string }{
		{"across the length limit", "bad config: " + strings.Repeat("x", maxRailpackMsgLen-30) + "token=" + secret},
		{"at the length limit", strings.Repeat("y", maxRailpackMsgLen-len(secret)/2) + secret},
		{"split by a control byte", "token=sk_live_0123\x1b456789abcdefghijklmnop"},
		{"multi-line value", "key: line-one-of-key\nline-two-of-key\nmore"},
		{"value with a control byte", "v=tab\tinside-value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := summarize(red, c.msg)
			if len(got) > maxRailpackMsgLen+len("...") {
				t.Fatalf("len %d", len(got))
			}
			for _, leak := range []string{secret[:8], "line-one", "inside-value"} {
				if strings.Contains(got, leak) {
					t.Fatalf("%q leaks %q", got, leak)
				}
			}
			if strings.HasSuffix(got, "*...") && !strings.HasSuffix(got, "***...") {
				t.Fatalf("%q cuts inside a mask", got)
			}
		})
	}
	// The cut never splits "***": a mask is whole before the cut, or the cut moves before it.
	for pad := maxRailpackMsgLen - 4; pad <= maxRailpackMsgLen; pad++ {
		got := summarize(red, strings.Repeat("z", pad)+secret+" tail")
		want := strings.Repeat("z", min(pad, maxRailpackMsgLen)) + "..."
		if pad+len(redact.Mask) <= maxRailpackMsgLen {
			want = strings.Repeat("z", pad) + string(redact.Mask) + " tail"[:maxRailpackMsgLen-pad-len(redact.Mask)] + "..."
		}
		if got != want {
			t.Fatalf("pad %d: %q, want %q", pad, got[max(0, len(got)-12):], want[max(0, len(want)-12):])
		}
	}
}

// Railpack's Rust provider reads <member>/Cargo.toml on the host for every workspace member;
// a member outside the source would leak that file into the plan and the build log.
func TestPlanRailpackRefusesCargoMemberOutsideSource(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(base, "src")
	out := filepath.Join(base, "outside", "secretproj")
	for _, d := range []string{filepath.Join(app, "src"), filepath.Join(out, "src")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(app, "Cargo.toml"), "[package]\nname=\"app\"\nversion=\"0.1.0\"\n[workspace]\nmembers=[\"../outside/secretproj\"]\n")
	write(filepath.Join(app, "src", "lib.rs"), "")
	write(filepath.Join(out, "Cargo.toml"), "[package]\nname=\"HOSTSECRETNAME\"\nversion=\"0.1.0\"\n")
	write(filepath.Join(out, "src", "main.rs"), "fn main(){}")
	plan := t.TempDir()
	var lines []string
	lw := newLineWriter(NewRedactor(nil), func(b []byte) { lines = append(lines, string(b)) })
	err = planRailpack(context.Background(), app, plan, map[string]string{"RUST_VERSION_X": "1"}, lw)
	lw.Flush()
	b, _ := os.ReadFile(filepath.Join(plan, railpackPlanFile))
	if strings.Contains(string(b), "HOSTSECRETNAME") || strings.Contains(strings.Join(lines, ""), "HOSTSECRETNAME") {
		t.Fatal("planner read a Cargo.toml outside the source dir")
	}
	if err == nil || !strings.Contains(err.Error(), "workspace.members") {
		t.Fatalf("err = %v, want a workspace.members refusal", err)
	}
}

func TestCheckRailpackSourceCargo(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "Cargo.toml"), []byte("[package]\nname=\"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "crates", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, root, member string
		ok                 bool
	}{
		{"no manifest", "", "", true},
		{"members inside", "[workspace]\nmembers=[\"crates/a\", \"crates/*\"]\ndefault-members=[\"crates/a\"]\n", "", true},
		{"path dep inside", "[package]\nname=\"a\"\n[dependencies]\nx={path=\"crates/a\"}\n[package.metadata.tool]\npath=\"/anything\"\n", "", true},
		{"member ..", "[workspace]\nmembers=[\"../x\"]\n", "", false},
		{"member absolute", "[workspace]\nmembers=[\"/etc\"]\n", "", false},
		{"default member ..", "[workspace]\ndefault-members=[\"crates/../../x\"]\n", "", false},
		{"glob member ..", "[workspace]\nmembers=[\"../*\"]\n", "", false},
		{"member through symlink", "[workspace]\nmembers=[\"out\"]\n", "", false},
		{"path dependency ..", "[dependencies]\nx={path=\"../x\"}\n", "", false},
		{"target path dependency", "[target.'cfg(unix)'.dependencies]\nx={path=\"/x\"}\n", "", false},
		{"workspace dependency via symlink", "[workspace.dependencies]\nx={path=\"out\"}\n", "", false},
		{"patch", "[patch.crates-io]\nx={path=\"../x\"}\n", "", false},
		{"bin path", "[[bin]]\nname=\"b\"\npath=\"../main.rs\"\n", "", false},
		{"package.workspace", "[package]\nname=\"a\"\nworkspace=\"..\"\n", "", false},
		{"member manifest path dep", "[workspace]\nmembers=[\"crates/a\"]\n", "[package]\nname=\"a\"\n[dependencies]\ny={path=\"../../../y\"}\n", false},
		{"member manifest path dep inside", "[workspace]\nmembers=[\"crates/a\"]\n", "[package]\nname=\"a\"\n[dependencies]\ny={path=\"../b\"}\n", true},
	}
	for _, tt := range tests {
		for p, c := range map[string]string{filepath.Join(root, "Cargo.toml"): tt.root, filepath.Join(root, "crates", "a", "Cargo.toml"): tt.member} {
			os.Remove(p)
			if c != "" {
				if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		err := checkRailpackSource(root)
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, want ok=%v", tt.name, err, tt.ok)
		}
		if err != nil && strings.Contains(err.Error(), outside) {
			t.Errorf("%s: error reveals the resolved path: %v", tt.name, err)
		}
	}
}
