package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildAgent compiles the current package into a temp binary, so the test below exercises the
// real CLI wiring (flag names, exit codes, printed messages) exactly as install.sh would call
// it — not just the internal setupRuntime function.
func buildAgent(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "berth-agent")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=auto")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func TestSetupRuntimeCLI(t *testing.T) {
	bin := buildAgent(t)
	daemonJSON := filepath.Join(t.TempDir(), "daemon.json")

	run := func(args ...string) (stdout string, exitCode int) {
		cmd := exec.Command(bin, args...)
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		if err == nil {
			return buf.String(), 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return buf.String(), ee.ExitCode()
		}
		t.Fatalf("run %v: %v", args, err)
		return "", -1
	}

	if out, code := run("setup-runtime", "--name", "runsc", "--path", "/usr/local/bin/runsc", "--daemon-json", daemonJSON); code != 0 || !strings.Contains(out, "changed") {
		t.Fatalf("first apply: code=%d out=%q", code, out)
	}
	if b, err := os.ReadFile(daemonJSON); err != nil || !strings.Contains(string(b), "--network=host") {
		t.Fatalf("daemon.json missing runsc DNS compatibility: %q, %v", b, err)
	}

	if out, code := run("setup-runtime", "--name", "runsc", "--path", "/usr/local/bin/runsc", "--daemon-json", daemonJSON); code != 0 || !strings.Contains(out, "unchanged") {
		t.Fatalf("second apply (same entry): code=%d out=%q", code, out)
	}
	if err := os.WriteFile(daemonJSON, []byte(`{"runtimes":{"runsc":{"path":"/usr/local/bin/runsc","runtimeArgs":["--debug","--network=sandbox"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := run("setup-runtime", "--name", "runsc", "--path", "/usr/local/bin/runsc", "--daemon-json", daemonJSON); code != 0 || !strings.Contains(out, "changed") {
		t.Fatalf("migrate existing runsc: code=%d out=%q", code, out)
	}
	if b, err := os.ReadFile(daemonJSON); err != nil || !strings.Contains(string(b), "--network=host") || !strings.Contains(string(b), "--debug") || strings.Contains(string(b), "--network=sandbox") {
		t.Fatalf("migration lost custom args or retained netstack: %q, %v", b, err)
	}

	if out, code := run("setup-runtime", "--name", "runsc", "--path", "/usr/local/bin/runsc2", "--daemon-json", daemonJSON); code != 0 || !strings.Contains(out, "changed") {
		t.Fatalf("apply with a different path: code=%d out=%q", code, out)
	}
	if _, err := os.Stat(daemonJSON + ".bak"); err != nil {
		t.Fatalf("backup not written by the CLI: %v", err)
	}

	if out, code := run("setup-runtime", "--name", "runsc", "--remove", "--daemon-json", daemonJSON); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("remove: code=%d out=%q", code, out)
	}
	if out, code := run("setup-runtime", "--name", "runsc", "--remove", "--daemon-json", daemonJSON); code != 0 || !strings.Contains(out, "unchanged") {
		t.Fatalf("remove again (already gone): code=%d out=%q", code, out)
	}

	out, code := run("setup-runtime", "--name", "runsc", "--path", "/usr/local/bin/runsc", "--daemon-json", daemonJSON, "--dry-run")
	if code != 0 || !strings.Contains(out, `"runsc"`) {
		t.Fatalf("dry-run: code=%d out=%q", code, out)
	}
	if b, err := os.ReadFile(daemonJSON); err != nil || strings.Contains(string(b), "runsc") {
		t.Fatalf("dry-run must not write the file; content=%q err=%v", b, err)
	}

	if err := os.WriteFile(daemonJSON, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, code := run("setup-runtime", "--name", "runsc", "--path", "/usr/local/bin/runsc", "--daemon-json", daemonJSON); code != 2 {
		t.Fatalf("invalid JSON should exit 2, got %d", code)
	}
	if b, err := os.ReadFile(daemonJSON); err != nil || string(b) != "{not json" {
		t.Fatalf("invalid-JSON file must be untouched; got %q, err=%v", b, err)
	}

	if _, code := run("setup-runtime", "--name", "Bad_Name", "--path", "/usr/local/bin/runsc", "--daemon-json", daemonJSON); code == 0 {
		t.Fatal("an invalid --name should fail")
	}
	if _, code := run("setup-runtime", "--name", "runsc", "--path", "relative/path", "--daemon-json", daemonJSON); code == 0 {
		t.Fatal("a relative --path should fail")
	}
	if _, code := run("setup-runtime", "--path", "/usr/local/bin/runsc"); code == 0 {
		t.Fatal("a missing --name should fail")
	}
	if _, code := run("setup-runtime", "--name", "runsc"); code == 0 {
		t.Fatal("a missing --path (without --remove or --check) should fail")
	}
}
