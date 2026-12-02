package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/build"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
)

type fakeEngine struct {
	buildFn   func(ctx context.Context, req *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error)
	pruneFn   func(ctx context.Context, keepBytes int64) (int64, error)
	usageFn   func(ctx context.Context) ([]build.CacheUsage, error)
	running   atomic.Int32
	closed    atomic.Bool
	uploader  func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error
	uploadMu  sync.Mutex
}

func (f *fakeEngine) Build(ctx context.Context, req *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error) {
	if f.buildFn != nil {
		return f.buildFn(ctx, req, log)
	}
	log([]byte("step 1\n"))
	log([]byte("step 2\n"))
	return &agentpb.BuildResult{Image: req.GetImage(), Builder: "dockerfile"}, nil
}

func (f *fakeEngine) PruneCache(ctx context.Context, keepBytes int64) (int64, error) {
	if f.pruneFn != nil {
		return f.pruneFn(ctx, keepBytes)
	}
	return 4096, nil
}

func (f *fakeEngine) CacheUsage(ctx context.Context) ([]build.CacheUsage, error) {
	if f.usageFn != nil {
		return f.usageFn(ctx)
	}
	return []build.CacheUsage{{Org: "org_1", Running: true, Bytes: 1024, Reclaimable: 512}}, nil
}

func (f *fakeEngine) RunningDaemons(context.Context) (int, error) {
	return int(f.running.Load()), nil
}

func (f *fakeEngine) SetStaticUploader(fn func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error) {
	f.uploadMu.Lock()
	f.uploader = fn
	f.uploadMu.Unlock()
}

func (f *fakeEngine) Close() error { f.closed.Store(true); return nil }

func shortSock(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bb-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

func unixHTTPClient(sock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
}

func TestBuilderServerBuildCallbacksAndIdleExit(t *testing.T) {
	sock := shortSock(t, "b.sock")
	cbSock := shortSock(t, "cb.sock")

	var hookCalled atomic.Bool
	var uploadPath atomic.Value
	cbLn, err := net.Listen("unix", cbSock)
	if err != nil {
		t.Fatal(err)
	}
	cbMux := http.NewServeMux()
	cbMux.HandleFunc("POST /v1/network-hook", func(w http.ResponseWriter, r *http.Request) {
		hookCalled.Store(true)
		w.WriteHeader(http.StatusOK)
	})
	cbMux.HandleFunc("POST /v1/dial-deny", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, buildwire.DialDenyResponse{
			Rules: []buildwire.DialDenyRule{{Prefix: "10.0.0.0/8", MinPort: 1000, MaxPort: 2000}},
		})
	})
	cbMux.HandleFunc("POST /v1/upload-static", func(w http.ResponseWriter, r *http.Request) {
		var req buildwire.UploadStaticRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		uploadPath.Store(req.BundlePath)
		w.WriteHeader(http.StatusOK)
	})
	cbSrv := &http.Server{Handler: cbMux}
	go func() { _ = cbSrv.Serve(cbLn) }()
	t.Cleanup(func() { _ = cbSrv.Close() })

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(ln, cbSock, "v0.3.1-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	eng := &fakeEngine{}
	eng.running.Store(1) // keep server alive until we drop running -> 0
	eng.buildFn = func(ctx context.Context, req *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error) {
		log([]byte("cloning\n"))
		if err := srv.callNetworkHook(ctx); err != nil {
			return nil, err
		}
		rules, err := srv.callDialDeny()
		if err != nil || len(rules) != 1 || rules[0].Prefix.String() != "10.0.0.0/8" {
			return nil, fmt.Errorf("bad dial deny: %v %v", rules, err)
		}
		if err := srv.callUploadStatic(ctx, &agentpb.StaticBundleTarget{TransferId: "t1"}, "/tmp/test.site", "abc"); err != nil {
			return nil, err
		}
		log([]byte("done\n"))
		return &agentpb.BuildResult{Image: req.GetImage(), Builder: "static"}, nil
	}
	srv.newBuilder = func(req buildwire.InitRequest) (builderEngine, error) {
		return eng, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.run(ctx) }()

	cli := unixHTTPClient(sock)

	// 1. Init with short idle grace.
	initBody, _ := json.Marshal(buildwire.InitRequest{
		Protocol:          buildwire.Protocol,
		IdleGraceNS:       int64(80 * time.Millisecond),
		HasNetworkHook:    true,
		HasDialDeny:       true,
		HasStaticUploader: true,
	})
	resp, err := cli.Post("http://builder/v1/init", "application/json", bytes.NewReader(initBody))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("init failed: %v %v", err, resp)
	}
	var initOut buildwire.InitResponse
	_ = json.NewDecoder(resp.Body).Decode(&initOut)
	resp.Body.Close()
	if initOut.Version != "v0.3.1-test" {
		t.Fatalf("version = %q", initOut.Version)
	}

	// 2. Streaming build + callbacks.
	pbRaw, _ := proto.Marshal(&agentpb.Build{Image: "berth/app:v1"})
	reqBody, _ := json.Marshal(buildwire.BuildRequest{BuildPB: pbRaw})
	resp, err = cli.Post("http://builder/v1/build", "application/json", bytes.NewReader(reqBody))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("build failed: %v %v", err, resp)
	}
	var logs bytes.Buffer
	var gotRes *agentpb.BuildResult
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var ev buildwire.BuildEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case "log":
			logs.Write(ev.Chunk)
		case "error":
			t.Fatalf("build event error: %s", ev.Error)
		case "result":
			var r agentpb.BuildResult
			if err := proto.Unmarshal(ev.ResultPB, &r); err != nil {
				t.Fatal(err)
			}
			gotRes = &r
		}
	}
	resp.Body.Close()
	if gotRes == nil || gotRes.GetImage() != "berth/app:v1" {
		t.Fatalf("unexpected build result: %+v", gotRes)
	}
	if logs.String() != "cloning\ndone\n" {
		t.Fatalf("logs = %q", logs.String())
	}
	if !hookCalled.Load() {
		t.Fatal("network hook callback not invoked")
	}
	if uploadPath.Load() != "/tmp/test.site" {
		t.Fatalf("upload callback path = %v", uploadPath.Load())
	}

	// 3. PruneCache and CacheUsage.
	resp, err = cli.Post("http://builder/v1/prune-cache", "application/json", bytes.NewReader([]byte(`{"keep_bytes":0}`)))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("prune failed: %v", err)
	}
	var pruneOut buildwire.PruneCacheResponse
	_ = json.NewDecoder(resp.Body).Decode(&pruneOut)
	resp.Body.Close()
	if pruneOut.FreedBytes != 4096 {
		t.Fatalf("freed = %d", pruneOut.FreedBytes)
	}

	resp, err = cli.Post("http://builder/v1/cache-usage", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("cache-usage failed: %v", err)
	}
	var usageOut buildwire.CacheUsageResponse
	_ = json.NewDecoder(resp.Body).Decode(&usageOut)
	resp.Body.Close()
	if len(usageOut.Usage) != 1 || usageOut.Usage[0].Bytes != 1024 {
		t.Fatalf("usage = %+v", usageOut.Usage)
	}

	// 4. While buildkitd is still running, server must NOT idle-exit.
	select {
	case err := <-done:
		t.Fatalf("server exited while buildkitd still running: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// 5. Once buildkitd daemons are reaped (running -> 0), server exits automatically on idle.
	eng.running.Store(0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle exit returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not idle-exit after running daemons dropped to 0")
	}
	if !eng.closed.Load() {
		t.Fatal("engine Close() not called on shutdown")
	}
}

func TestBuilderServerBuildCancellation(t *testing.T) {
	sock := shortSock(t, "cancel.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(ln, "", "v0.3.1-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	cancelled := make(chan struct{})
	eng := &fakeEngine{
		buildFn: func(ctx context.Context, req *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error) {
			log([]byte("started\n"))
			<-ctx.Done()
			close(cancelled)
			return nil, errors.New("canceled")
		},
	}
	srv.newBuilder = func(buildwire.InitRequest) (builderEngine, error) { return eng, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.run(ctx) }()

	cli := unixHTTPClient(sock)
	initBody, _ := json.Marshal(buildwire.InitRequest{Protocol: buildwire.Protocol, IdleGraceNS: int64(time.Minute)})
	resp, err := cli.Post("http://builder/v1/init", "application/json", bytes.NewReader(initBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	bctx, bcancel := context.WithCancel(context.Background())
	pbRaw, _ := proto.Marshal(&agentpb.Build{Image: "berth/app:cancel"})
	reqBody, _ := json.Marshal(buildwire.BuildRequest{BuildPB: pbRaw})
	req, _ := http.NewRequestWithContext(bctx, http.MethodPost, "http://builder/v1/build", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// Read the first log chunk, then cancel client context.
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatal("expected initial log chunk")
	}
	bcancel()
	resp.Body.Close()

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("build context in berth-builder was not cancelled when client disconnected")
	}
	cancel()
	<-done
}
