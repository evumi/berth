package install

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPanelURLMustBeHTTPS: an http panel URL on a non-loopback host disables the installer
// (the panel itself still starts) unless InsecureHTTP is set, and then the script warns.
func TestPanelURLMustBeHTTPS(t *testing.T) {
	for _, u := range []string{"http://berth.example.com", "http://10.0.0.2:7000", "http://0.0.0.0:7000", "http://:7000"} {
		h, err := New(Config{PanelURL: u})
		if err != nil {
			t.Fatalf("%s: New failed (the panel would not start): %v", u, err)
		}
		if h.Disabled() == "" {
			t.Fatalf("%s: installer served over http", u)
		}
		if _, err := h.Script(); err == nil {
			t.Fatalf("%s: script rendered", u)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "--insecure-http") {
			t.Fatalf("%s: %d %s", u, rec.Code, rec.Body.String())
		}
	}
	for _, u := range []string{"https://berth.example.com", "http://127.0.0.1:7000", "http://localhost:7000", "http://[::1]:7000"} {
		if s := render(t, Config{PanelURL: u}); !bytes.Contains(s, []byte("INSECURE='0'")) {
			t.Fatalf("%s: INSECURE not 0", u)
		}
	}
	s := render(t, Config{PanelURL: "http://10.0.0.2:7000", InsecureHTTP: true})
	if !bytes.Contains(s, []byte("INSECURE='1'")) {
		t.Fatal("INSECURE not 1")
	}
	path := filepath.Join(t.TempDir(), "install.sh")
	_ = os.WriteFile(path, s, 0o644)
	for _, sh := range shells() {
		out, err := exec.Command(sh, path, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--check-args").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "WARNING: the panel serves this installer over plain http") {
			t.Fatalf("%s: %v\n%s", sh, err, out)
		}
	}
}

// TestDataDirRejections: the data directory is created and chmod 0700, so system
// directories, relative paths and anything with .. are refused.
func TestDataDirRejections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "install.sh")
	_ = os.WriteFile(path, render(t, Config{PanelURL: "https://berth.example.com"}), 0o644)
	check := func(sh, dir string) (string, error) {
		out, err := exec.Command(sh, path, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--data-dir="+dir, "--check-args").CombinedOutput()
		return string(out), err
	}
	bad := []string{
		"/", "/etc", "/usr", "/bin", "/var", "/home", "/root", "/sbin", "/boot", "/lib", "/opt", "/proc", "/sys", "/dev",
		"/tmp", "/run", "/srv", "/var/lib", "/var/log", "/usr/local", "/usr/local/bin", "/usr/bin", "/etc/berth", "/etc/systemd/system",
		"/bin/x", "/proc/self", "/sys/x", "/dev/shm",
		"relative", "./x", "var/lib/berth", "/var/../etc", "/var/lib/berth/..", "/x/../../etc",
		"/var/", "/etc/", "//etc", "/var//lib", "/var/./lib", "/var/lib/.", "",
	}
	ok := []string{"/var/lib/berth/agent", "/srv/berth", "/home/berth/agent", "/opt/berth", "/data/berth-agent", "/var/lib/berth.v2"}
	for _, sh := range shells() {
		for _, d := range bad {
			if out, err := check(sh, d); err == nil {
				t.Errorf("%s accepted --data-dir %q:\n%s", sh, d, out)
			}
		}
		for _, d := range ok {
			if out, err := check(sh, d); err != nil || !strings.Contains(out, "data_dir="+d+"\n") {
				t.Errorf("%s refused --data-dir %q: %v\n%s", sh, d, err, out)
			}
		}
	}
}

// TestTruncatedScriptDoesNothing: any prefix of the script (a download cut short) runs no
// command and writes no file.
func TestTruncatedScriptDoesNothing(t *testing.T) {
	dir := t.TempDir()
	bins := filepath.Join(dir, "bins")
	_ = os.MkdirAll(bins, 0o755)
	for _, b := range binaries {
		_ = os.WriteFile(filepath.Join(bins, b), []byte("#!/bin/sh\necho \"agent $*\" >>\"$CALLS\"\n"), 0o755)
	}
	full := render(t, Config{PanelURL: "https://berth.example.com", BinDir: bins})
	if !bytes.HasSuffix(full, []byte("\nmain \"$@\"\n")) {
		t.Fatal("the script does not end by calling main")
	}
	stubs := filepath.Join(dir, "stubs")
	_ = os.MkdirAll(stubs, 0o755)
	for _, name := range []string{"id", "docker", "systemctl", "tailscale", "curl", "mktemp", "mkdir", "chmod", "cp", "mv", "sha256sum"} {
		_ = os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\necho \""+name+" $*\" >>\"$CALLS\"\n"), 0o755)
	}
	// len(full)-1 only drops the final newline: the call is complete, so it is not a truncation.
	cuts := []int{len(full) - 2, len(full) - len("main \"$@\"\n"), len(full) - len("\nmain \"$@\"\n") - 1}
	for i := 1; i < len(full)-2; i += 37 {
		cuts = append(cuts, i)
	}
	// Hundreds of shell runs: spread them over workers, each with its own root and call log.
	workers := runtime.GOMAXPROCS(0)
	var wg sync.WaitGroup
	for w := range workers {
		wd := filepath.Join(dir, fmt.Sprintf("w%d", w))
		root, logf, sp := filepath.Join(wd, "root"), filepath.Join(wd, "calls.log"), filepath.Join(wd, "install.sh")
		_ = os.MkdirAll(root, 0o755)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, sh := range shells() {
				for j := w; j < len(cuts); j += workers {
					n := cuts[j]
					_ = os.WriteFile(sp, full[:n], 0o644)
					cmd := exec.Command(sh, sp, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP)
					cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"), "BERTH_INSTALL_ROOT="+root, "CALLS="+logf)
					out, _ := cmd.CombinedOutput()
					if calls, err := os.ReadFile(logf); err == nil && len(calls) > 0 {
						t.Errorf("%s: prefix of %d/%d bytes ran commands:\n%s\noutput:\n%s", sh, n, len(full), calls, out)
						return
					}
					if entries, _ := os.ReadDir(root); len(entries) > 0 {
						t.Errorf("%s: prefix of %d bytes wrote files", sh, n)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

// TestScriptBakesChecksum: the served script carries the SHA-256 of each binary on disk, and
// follows a replaced binary.
func TestScriptBakesChecksum(t *testing.T) {
	bins := t.TempDir()
	amd := []byte("agent amd64 v1")
	_ = os.WriteFile(filepath.Join(bins, "berth-agent-linux-amd64"), amd, 0o755)
	h, err := New(Config{PanelURL: "https://berth.example.com", BinDir: bins})
	if err != nil {
		t.Fatal(err)
	}
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	s, err := h.Script()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(s, []byte("AGENT_SHA256_AMD64='"+sum(amd)+"'")) || !bytes.Contains(s, []byte("AGENT_SHA256_ARM64=''")) {
		t.Fatalf("checksums not baked:\n%s", s[:600])
	}
	if bytes.Contains(s, []byte(".sha256\"")) {
		t.Fatal("the script still fetches a checksum file")
	}
	v2 := []byte("agent amd64 v2, a different size")
	p := filepath.Join(bins, "berth-agent-linux-amd64")
	_ = os.WriteFile(p, v2, 0o755)
	_ = os.Chtimes(p, time.Now().Add(time.Minute), time.Now().Add(time.Minute))
	s, _ = h.Script()
	if !bytes.Contains(s, []byte("AGENT_SHA256_AMD64='"+sum(v2)+"'")) {
		t.Fatal("checksum did not follow the replaced binary")
	}
}
