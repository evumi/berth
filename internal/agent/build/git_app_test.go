package build

import (
	"context"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/workerbundle"
)

func tanstackFixture(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	root := "testdata/tanstack"
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// Opt-in because this executes the trusted fixture and downloads its pinned dependencies.
// BERTH_TEST_BUN=1 (bun on PATH, as in CI) or BERTH_TEST_BUN=/path/to/bun
// go test ./internal/agent/build -run TestGitAppTanStackBun -v
func TestGitAppTanStackBun(t *testing.T) {
	bun := os.Getenv("BERTH_TEST_BUN")
	if bun == "" {
		t.Skip("set BERTH_TEST_BUN to Bun " + workerbundle.BunVersion + " for the real framework build")
	}
	// The flag form matches internal/workerbundle's Bun test, which shares the variable.
	if bun == "1" {
		p, err := exec.LookPath("bun")
		if err != nil {
			t.Fatal(err)
		}
		bun = p
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	version, err := exec.CommandContext(ctx, bun, "--version").Output()
	if err != nil || strings.TrimSpace(string(version)) != workerbundle.BunVersion {
		t.Fatalf("need Bun %s: %s %v", workerbundle.BunVersion, version, err)
	}
	dir := t.TempDir()
	for name, content := range tanstackFixture(t) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := gitWorkerRequest()
	pf, err := readPlatformFiles(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appSelection(req, dir, pf); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"install", "--frozen-lockfile"}, {"run", "build"}} {
		cmd := exec.CommandContext(ctx, bun, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(bun)+string(os.PathListSeparator)+os.Getenv("PATH"))
		output, err := cmd.CombinedOutput()
		t.Logf("bun %v\n%s", args, output)
		if err != nil {
			t.Fatal(err)
		}
	}
	// The container has /app; map that one absolute asset root into this test's private checkout.
	manifest := filepath.Join(dir, workerbundle.AppDir, "manifest.ts")
	content, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(strings.ReplaceAll(string(content), "/app/", filepath.ToSlash(dir)+"/")), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	cmd := exec.CommandContext(ctx, bun, "run", "--no-install", ".berth/runner.ts")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "NODE_ENV=production", "context=not-a-request-context", "inlineCss=not-request-options", "PORT="+strconv.Itoa(port))
	var logs fixtureLog
	cmd.Stdout = logWriter{&logs}
	cmd.Stderr = logWriter{&logs}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	checkTanStackHTTP(t, "http://127.0.0.1:"+strconv.Itoa(port), func() string { return logs.String() })
}

func checkTanStackHTTP(t *testing.T, base string, logs func() string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	for deadline := time.Now().Add(20 * time.Second); ; {
		res, err := client.Get(base + "/__berth/health")
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner not ready: %v\n%s", err, logs())
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, tc := range []struct {
		path, contains string
		status         int
	}{{"/", "TanStack served by Berth", 200}, {"/probe.txt", "fixture asset", 200}, {"/missing-route", "", 404}} {
		res, err := client.Get(base + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != tc.status || !strings.Contains(string(body), tc.contains) {
			t.Fatalf("%s: status %d body %s err %v\n%s", tc.path, res.StatusCode, body, err, logs())
		}
	}
}

type logWriter struct{ logs *fixtureLog }

func (w logWriter) Write(p []byte) (int, error) { w.logs.write(p); return len(p), nil }

type fixtureLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *fixtureLog) write(p []byte) { l.mu.Lock(); defer l.mu.Unlock(); l.text.Write(p) }
func (l *fixtureLog) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.text.String() }
