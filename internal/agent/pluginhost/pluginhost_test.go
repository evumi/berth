package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestDownloadBinary(t *testing.T) {
	payload := []byte("berth-otel-fake-binary-bytes")
	wantSHA := sha256Hex(payload)

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			hits.Add(1)
			_, _ = w.Write(payload)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/large":
			_, _ = w.Write(make([]byte, 2048))
		case "/tampered":
			_, _ = w.Write([]byte("wrong-content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "otel-runtime", "berth-otel")

	// Valid download installs with 0555 and matches digest.
	if err := DownloadBinary(context.Background(), srv.Client(), srv.URL+"/ok", dest, wantSHA, 1024); err != nil {
		t.Fatalf("DownloadBinary failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	st, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o555 {
		t.Fatalf("mode = %o, want 0555", st.Mode().Perm())
	}

	// Second call is a verified cache hit (no HTTP request).
	if err := DownloadBinary(context.Background(), srv.Client(), srv.URL+"/ok", dest, wantSHA, 1024); err != nil {
		t.Fatalf("cached DownloadBinary failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("cached call re-downloaded binary: hits=%d", hits.Load())
	}

	// Redirects are refused (CheckRedirect disabled).
	if err := DownloadBinary(context.Background(), srv.Client(), srv.URL+"/redirect", filepath.Join(dir, "r"), wantSHA, 1024); err == nil {
		t.Fatal("expected redirect to fail")
	}

	// Size cap enforced.
	largeSHA := sha256Hex(make([]byte, 2048))
	if err := DownloadBinary(context.Background(), srv.Client(), srv.URL+"/large", filepath.Join(dir, "l"), largeSHA, 1024); err == nil {
		t.Fatal("expected oversized binary to fail")
	}

	// Checksum mismatch rejected and leaves no destination file.
	badDest := filepath.Join(dir, "tampered")
	if err := DownloadBinary(context.Background(), srv.Client(), srv.URL+"/tampered", badDest, wantSHA, 1024); err == nil {
		t.Fatal("expected checksum mismatch to fail")
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatalf("tampered file should not exist: err=%v", err)
	}

	// Bad URLs & bad SHA-256 rejected before any network call.
	for _, tc := range []struct {
		name, url, sha string
	}{
		{"bad sha", srv.URL + "/ok", "not-a-sha"},
		{"query url", srv.URL + "/ok?foo=1", wantSHA},
		{"userinfo url", "https://user:pass@example.com/bin", wantSHA},
		{"file scheme", "file:///etc/passwd", wantSHA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := DownloadBinary(context.Background(), srv.Client(), tc.url, filepath.Join(dir, "x"), tc.sha, 1024); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestIsolatedSpecDefaultsAndEgressFD(t *testing.T) {
	f1, err := os.CreateTemp(t.TempDir(), "listen-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f1.Close()
	f2, err := os.CreateTemp(t.TempDir(), "egress-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()

	spec, err := (IsolatedSpec{
		Name:       "otel",
		Root:       t.TempDir(),
		ListenFile: f1,
		EgressFile: f2,
	}).normalized()
	if err != nil {
		t.Fatal(err)
	}
	if spec.Binary != "/berth-otel" {
		t.Fatalf("Binary = %q, want /berth-otel", spec.Binary)
	}
	if want := []string{"serve", "--listen-fd", "3", "--egress-fd", "4"}; !reflect.DeepEqual(spec.commandArgs(), want) {
		t.Fatalf("args = %v, want %v", spec.commandArgs(), want)
	}
	if len(spec.extraFiles()) != 2 {
		t.Fatalf("extraFiles len = %d, want 2", len(spec.extraFiles()))
	}
	if want := []string{"GOMAXPROCS=1", "GOMEMLIMIT=128MiB", "GODEBUG=madvdontneed=1"}; !reflect.DeepEqual(spec.commandEnv(), want) {
		t.Fatalf("env = %v, want %v", spec.commandEnv(), want)
	}

	// Listen-only spec omits --egress-fd.
	specOnly, err := (IsolatedSpec{
		Name:          "moe",
		Root:          t.TempDir(),
		ListenFile:    f1,
		CPULimit:      2,
		MemoryLimitMB: 256,
	}).normalized()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"serve", "--listen-fd", "3"}; !reflect.DeepEqual(specOnly.commandArgs(), want) {
		t.Fatalf("args = %v, want %v", specOnly.commandArgs(), want)
	}
	if len(specOnly.extraFiles()) != 1 {
		t.Fatalf("extraFiles len = %d, want 1", len(specOnly.extraFiles()))
	}

	// Non-Linux (or non-root Linux) StartIsolated returns a clear error.
	if runtime.GOOS != "linux" {
		if _, err := StartIsolated(spec); err == nil || !strings.Contains(err.Error(), "Linux") {
			t.Fatalf("expected Linux error on %s, got %v", runtime.GOOS, err)
		}
	}
}

func TestListenUnixAndProcessRSS(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "otel.sock")
	ln, f, err := ListenUnix(sock)
	if err != nil {
		t.Fatalf("ListenUnix failed: %v", err)
	}
	defer ln.Close()
	defer f.Close()

	st, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, want 0600", st.Mode().Perm())
	}

	if got := ProcessRSS(0); got != 0 {
		t.Fatalf("ProcessRSS(0) = %d, want 0", got)
	}
	if got := ProcessRSS(-1); got != 0 {
		t.Fatalf("ProcessRSS(-1) = %d, want 0", got)
	}
	if runtime.GOOS == "linux" {
		if got := ProcessRSS(os.Getpid()); got == 0 {
			t.Fatal("ProcessRSS(self) = 0 on Linux")
		}
	}
}
