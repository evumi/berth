package buildclient

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
)

// TestHelperBuilderProcess acts as a fake berth-builder executable when invoked by tests.
func TestHelperBuilderProcess(t *testing.T) {
	if os.Getenv("BERTH_TEST_BUILDER_HELPER") != "1" {
		return
	}
	// Strip args up to "--"
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) > 0 && args[0] == "version" {
		fmt.Println("v0.9.9-test")
		os.Exit(0)
	}
	fs := flag.NewFlagSet("helper", flag.ExitOnError)
	listenFD := fs.Int("listen-fd", 3, "")
	cbSock := fs.String("callback-sock", "", "")
	_ = fs.Bool("json-logs", false, "")
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	_ = fs.Parse(args)

	f := os.NewFile(uintptr(*listenFD), "listen")
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		os.Exit(2)
	}
	cbCli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", *cbSock)
			},
		},
	}

	var srv *http.Server
	var idleGrace time.Duration = 120 * time.Millisecond
	var tempDir string
	var lastActive atomic.Int64
	lastActive.Store(time.Now().UnixNano())
	var active atomic.Int64
	var closing atomic.Bool
	stopCh := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/init", func(w http.ResponseWriter, r *http.Request) {
		var req buildwire.InitRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.IdleGraceNS > 0 {
			idleGrace = time.Duration(req.IdleGraceNS)
		}
		if req.TempDir != "" {
			tempDir = req.TempDir
		}
		lastActive.Store(time.Now().UnixNano())
		writeJSON(w, 200, buildwire.InitResponse{Protocol: buildwire.Protocol, Version: "v0.9.9-test"})
	})
	mux.HandleFunc("POST /v1/build", func(w http.ResponseWriter, r *http.Request) {
		if closing.Load() {
			w.Header().Set(headerBuilderClosing, "1")
			writeJSON(w, 503, buildwire.ErrorResponse{Error: "closing"})
			return
		}
		active.Add(1)
		defer func() {
			active.Add(-1)
			lastActive.Store(time.Now().UnixNano())
		}()
		var req buildwire.BuildRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var pb agentpb.Build
		_ = proto.Unmarshal(req.BuildPB, &pb)
		if pb.GetImage() == "berth/slow:1" {
			time.Sleep(250 * time.Millisecond)
		}

		// Exercise callbacks back to berth-agent.
		if resp, err := cbCli.Post("http://agent/v1/network-hook", "application/json", nil); err != nil || resp.StatusCode != 200 {
			writeJSON(w, 500, buildwire.ErrorResponse{Error: "network hook failed"})
			return
		} else {
			resp.Body.Close()
		}
		if resp, err := cbCli.Post("http://agent/v1/dial-deny", "application/json", nil); err != nil || resp.StatusCode != 200 {
			writeJSON(w, 500, buildwire.ErrorResponse{Error: "dial deny failed"})
			return
		} else {
			resp.Body.Close()
		}
		staticDir := filepath.Join(tempDir, "berth-static-test")
		_ = os.MkdirAll(staticDir, 0o700)
		bundleFile := filepath.Join(staticDir, "site.site")
		_ = os.WriteFile(bundleFile, []byte("fake-bundle-bytes"), 0o600)
		tRaw, _ := proto.Marshal(&agentpb.StaticBundleTarget{TransferId: "sb_1"})
		upBody, _ := json.Marshal(buildwire.UploadStaticRequest{TargetPB: tRaw, BundlePath: bundleFile, SHA256: "deadbeef"})
		if resp, err := cbCli.Post("http://agent/v1/upload-static", "application/json", bytes.NewReader(upBody)); err != nil || resp.StatusCode != 200 {
			writeJSON(w, 500, buildwire.ErrorResponse{Error: "upload failed"})
			return
		} else {
			resp.Body.Close()
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		ev1, _ := json.Marshal(buildwire.BuildEvent{Type: "log", Chunk: []byte("hello from helper\n")})
		_, _ = w.Write(append(ev1, '\n'))
		if fl != nil {
			fl.Flush()
		}
		resPB, _ := proto.Marshal(&agentpb.BuildResult{Image: pb.GetImage(), Builder: "railpack"})
		ev2, _ := json.Marshal(buildwire.BuildEvent{Type: "result", ResultPB: resPB})
		_, _ = w.Write(append(ev2, '\n'))
		if fl != nil {
			fl.Flush()
		}
	})
	mux.HandleFunc("POST /v1/prune-cache", func(w http.ResponseWriter, r *http.Request) {
		lastActive.Store(time.Now().UnixNano())
		writeJSON(w, 200, buildwire.PruneCacheResponse{FreedBytes: 12345})
	})
	mux.HandleFunc("POST /v1/cache-usage", func(w http.ResponseWriter, r *http.Request) {
		lastActive.Store(time.Now().UnixNano())
		writeJSON(w, 200, buildwire.CacheUsageResponse{Usage: []buildwire.CacheUsage{{Org: "o1", Running: true, Bytes: 777}}})
	})
	mux.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		closing.Store(true)
		writeJSON(w, 200, map[string]bool{"ok": true})
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	})
	srv = &http.Server{Handler: mux}
	go func() {
		t := time.NewTicker(30 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-t.C:
				if active.Load() == 0 && time.Since(time.Unix(0, lastActive.Load())) >= idleGrace {
					closing.Store(true)
					select {
					case <-stopCh:
					default:
						close(stopCh)
					}
					return
				}
			}
		}
	}()
	go func() {
		<-stopCh
		_ = srv.Shutdown(context.Background())
	}()
	_ = srv.Serve(ln)
	os.Exit(0)
}

func TestClientLazySpawnCallbacksIdleExitAndRespawn(t *testing.T) {
	// Wrap current test binary in a tiny script setting BERTH_TEST_BUILDER_HELPER=1 so
	// BinaryPath() / BuilderVersion() / spawn() all work identically to a real berth-builder.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "berth-builder")
	script := fmt.Sprintf("#!/bin/sh\nBERTH_TEST_BUILDER_HELPER=1 exec %q -test.run=^TestHelperBuilderProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var hookHits, denyHits, uploadHits atomic.Int32
	c := New(Config{
		Binary:    wrapper,
		DataDir:   dir,
		TempDir:   dir,
		IdleGrace: 150 * time.Millisecond,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		DialDeny: func() ([]netguard.Rule, error) {
			denyHits.Add(1)
			return []netguard.Rule{{Prefix: netip.MustParsePrefix("172.17.0.0/16")}}, nil
		},
	})
	defer c.Close()
	c.SetNetworkHook(func(context.Context) error {
		hookHits.Add(1)
		return nil
	})
	c.SetStaticUploader(func(_ context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha string) error {
		if target.GetTransferId() != "sb_1" || filepath.Base(bundlePath) != "site.site" || !strings.Contains(bundlePath, "berth-static-test") || sha != "deadbeef" {
			return fmt.Errorf("unexpected upload args: %v %s %s", target, bundlePath, sha)
		}
		uploadHits.Add(1)
		return nil
	})

	// 1. Starts completely idle: zero subprocess until needed.
	if c.Running() {
		t.Fatal("builder should not be running before first request")
	}
	if v := c.BuilderVersion(context.Background()); v != "v0.9.9-test" {
		t.Fatalf("BuilderVersion = %q, want v0.9.9-test", v)
	}
	// TempUsage runs in-process without spawning berth-builder.
	if _, _, _, err := c.TempUsage(time.Hour); err != nil {
		t.Fatal(err)
	}
	if c.Running() {
		t.Fatal("TempUsage should not spawn berth-builder")
	}

	// 2. First Build lazily spawns berth-builder, streams logs and runs all 3 callbacks.
	var logs bytes.Buffer
	res, err := c.Build(context.Background(), &agentpb.Build{Image: "berth/web:1"}, func(b []byte) {
		logs.Write(b)
	})
	if err != nil {
		t.Fatalf("Build 1 failed: %v", err)
	}
	if res.GetImage() != "berth/web:1" || logs.String() != "hello from helper\n" {
		t.Fatalf("Build 1 result=%+v logs=%q", res, logs.String())
	}
	if hookHits.Load() != 1 || denyHits.Load() != 1 || uploadHits.Load() != 1 {
		t.Fatalf("callbacks: hook=%d deny=%d upload=%d", hookHits.Load(), denyHits.Load(), uploadHits.Load())
	}
	if !c.Running() {
		t.Fatal("expected berth-builder alive immediately after build")
	}

	// 3. PruneCache and CacheUsage reuse the live builder.
	freed, err := c.PruneCache(context.Background(), 0)
	if err != nil || freed != 12345 {
		t.Fatalf("PruneCache = (%d, %v)", freed, err)
	}
	usage, err := c.CacheUsage(context.Background())
	if err != nil || len(usage) != 1 || usage[0].Bytes != 777 {
		t.Fatalf("CacheUsage = (%+v, %v)", usage, err)
	}

	// 4. After idle grace elapses, berth-builder exits cleanly on its own (0 RAM).
	deadline := time.Now().Add(3 * time.Second)
	for c.Running() && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if c.Running() {
		t.Fatal("berth-builder did not exit after idle grace")
	}

	// 5. Subsequent build transparently respawns a fresh berth-builder.
	res2, err := c.Build(context.Background(), &agentpb.Build{Image: "berth/web:2"}, nil)
	if err != nil || res2.GetImage() != "berth/web:2" {
		t.Fatalf("Build 2 after respawn = (%+v, %v)", res2, err)
	}
	if hookHits.Load() != 2 {
		t.Fatalf("expected second hook hit, got %d", hookHits.Load())
	}
}

func TestValidateStaticBundlePathRejectsTraversalAndSymlink(t *testing.T) {
	tempDir := t.TempDir()
	c := New(Config{TempDir: tempDir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	defer c.Close()

	validDir := filepath.Join(tempDir, "berth-static-ok")
	if err := os.MkdirAll(validDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validFile := filepath.Join(validDir, "site.site")
	if err := os.WriteFile(validFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.validateStaticBundlePath(validFile); err != nil {
		t.Fatalf("valid bundle rejected: %v", err)
	}

	// Non-berth-static directory inside TempDir is rejected.
	otherDir := filepath.Join(tempDir, "other-dir")
	_ = os.MkdirAll(otherDir, 0o700)
	otherFile := filepath.Join(otherDir, "site.site")
	_ = os.WriteFile(otherFile, []byte("x"), 0o600)
	if _, err := c.validateStaticBundlePath(otherFile); err == nil {
		t.Fatal("non-berth-static directory accepted")
	}

	// Path traversal escaping TempDir is rejected.
	outside := filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	if _, err := c.validateStaticBundlePath(outside); err == nil {
		t.Fatal("outside path accepted")
	}
	if _, err := c.validateStaticBundlePath("berth-static-ok/site.site"); err == nil {
		t.Fatal("relative path accepted")
	}

	// Symlink file pointing to an outside file is rejected.
	symFile := filepath.Join(validDir, "link.site")
	if err := os.Symlink(outside, symFile); err != nil {
		t.Fatal(err)
	}
	if _, err := c.validateStaticBundlePath(symFile); err == nil {
		t.Fatal("symlink bundle file accepted")
	}

	// Empty file is rejected.
	emptyFile := filepath.Join(validDir, "empty.site")
	_ = os.WriteFile(emptyFile, nil, 0o600)
	if _, err := c.validateStaticBundlePath(emptyFile); err == nil {
		t.Fatal("empty bundle file accepted")
	}
}

func TestBuilderEnvAllowlist(t *testing.T) {
	t.Setenv("BERTH_JOIN_TOKEN", "secret-join-token")
	t.Setenv("BERTH_UNRELATED_SECRET", "top-secret")
	t.Setenv("GOMEMLIMIT", "512MiB")

	env := builderEnv()
	var sawMemLimit, sawPath bool
	for _, kv := range env {
		if strings.HasPrefix(kv, "BERTH_JOIN_TOKEN=") || strings.HasPrefix(kv, "BERTH_UNRELATED_SECRET=") {
			t.Fatalf("secret env leaked to berth-builder: %s", kv)
		}
		if kv == "GOMEMLIMIT=512MiB" {
			sawMemLimit = true
		}
		if strings.HasPrefix(kv, "PATH=") {
			sawPath = true
		}
	}
	if !sawMemLimit || !sawPath {
		t.Fatalf("missing expected allowlisted vars: sawMemLimit=%v sawPath=%v", sawMemLimit, sawPath)
	}
}

func TestAcquireStopIfIdleNoRace(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "berth-builder")
	script := fmt.Sprintf("#!/bin/sh\nBERTH_TEST_BUILDER_HELPER=1 exec %q -test.run=^TestHelperBuilderProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	c := New(Config{
		Binary:    wrapper,
		DataDir:   dir,
		TempDir:   dir,
		IdleGrace: 5 * time.Second,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer c.Close()
	c.SetStaticUploader(func(context.Context, *agentpb.StaticBundleTarget, string, string) error { return nil })

	done := make(chan error, 1)
	go func() {
		res, err := c.Build(context.Background(), &agentpb.Build{Image: "berth/slow:1"}, nil)
		if err == nil && res.GetImage() != "berth/slow:1" {
			err = fmt.Errorf("unexpected image %q", res.GetImage())
		}
		done <- err
	}()

	// Call StopIfIdle repeatedly while the slow build is spawning/running: it must never
	// kill the active build.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		c.StopIfIdle(context.Background())
		time.Sleep(15 * time.Millisecond)
	}
	if err := <-done; err != nil {
		t.Fatalf("active build disrupted by StopIfIdle: %v", err)
	}

	// Once idle, StopIfIdle must shut the builder down promptly.
	c.StopIfIdle(context.Background())
	if c.Running() {
		t.Fatal("StopIfIdle did not stop idle berth-builder")
	}
}
