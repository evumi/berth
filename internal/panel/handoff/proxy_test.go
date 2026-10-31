package handoff

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func until(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestHandoffDrainsThenDeliversQueuedWriteOnce(t *testing.T) {
	var oldWrites, newWrites atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldWrites.Add(1)
		close(started)
		<-release
		fmt.Fprint(w, "old")
	}))
	defer old.Close()
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/setup" {
			fmt.Fprint(w, `{"required":false}`)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/write" || r.Host != "panel.example.com" || r.Header.Get("X-Forwarded-Proto") != "https" || r.Header.Get("Cookie") != "session=opaque" {
			t.Errorf("request metadata changed: %s %s %s", r.Method, r.URL.Path, r.Host)
		}
		b, _ := io.ReadAll(r.Body)
		if string(b) != "mutation" {
			t.Errorf("body=%q", b)
		}
		if r.Header.Get(BridgeHeader) != "" {
			t.Error("client bridge header reached local panel")
		}
		newWrites.Add(1)
		fmt.Fprint(w, "new:committed")
	}))
	defer next.Close()
	p, err := New(Config{InitialTarget: "old", Targets: map[string]Target{"old": {URL: old.URL}, "new": {URL: next.URL}}, StateFile: filepath.Join(t.TempDir(), "state.json")})
	if err != nil {
		t.Fatal(err)
	}
	edge := httptest.NewServer(p)
	defer edge.Close()
	first := make(chan string, 1)
	go func() {
		res, e := http.Get(edge.URL)
		if e != nil {
			first <- e.Error()
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		first <- fmt.Sprintf("%d:%s", res.StatusCode, b)
	}()
	<-started
	if err = p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err = p.Resume(context.Background(), "new"); err == nil {
		t.Fatal("switched while an old write was in flight")
	}
	second := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest("POST", edge.URL+"/write", strings.NewReader("mutation"))
		req.Host = "panel.example.com"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Cookie", "session=opaque")
		req.Header.Set(BridgeHeader, "spoofed")
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			second <- e.Error()
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		second <- fmt.Sprintf("%d:%s", res.StatusCode, b)
	}()
	until(t, func() bool { return p.Snapshot().Waiting == 1 })
	if oldWrites.Load() != 1 || newWrites.Load() != 0 {
		t.Fatal("queued mutation leaked to an upstream")
	}
	close(release)
	if got := <-first; got != "200:old" {
		t.Fatal(got)
	}
	until(t, func() bool { return p.Snapshot().Active == 0 })
	old.Close()
	// Simulate a stopped old panel and snapshot transfer while the HTTP client remains connected.
	time.Sleep(30 * time.Millisecond)
	if err = p.Resume(context.Background(), "new"); err != nil {
		t.Fatal(err)
	}
	if got := <-second; got != "200:new:committed" {
		t.Fatal(got)
	}
	if oldWrites.Load() != 1 || newWrites.Load() != 1 {
		t.Fatal("mutation duplicated")
	}
}

func TestPauseSurvivesProxyRestartAndFailedReadiness(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "not ready", 503) }))
	defer up.Close()
	c := Config{InitialTarget: "a", Targets: map[string]Target{"a": {URL: up.URL}}, StateFile: filepath.Join(t.TempDir(), "state.json")}
	p, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Pause(); err != nil {
		t.Fatal(err)
	}
	p, err = New(c)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Snapshot().Paused {
		t.Fatal("restart unpaused an unfinished migration")
	}
	if err = p.Resume(context.Background(), "a"); err == nil {
		t.Fatal("unready target accepted")
	}
	if !p.Snapshot().Paused {
		t.Fatal("failed readiness resumed traffic")
	}
}

func TestQueueCancellationAndLimit(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("paused request dispatched") }))
	defer up.Close()
	p, _ := New(Config{InitialTarget: "a", Targets: map[string]Target{"a": {URL: up.URL}}, MaxWaiting: 1})
	p.Pause()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "http://panel/write", nil).WithContext(ctx))
	}()
	until(t, func() bool { return p.Snapshot().Waiting == 1 })
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("GET", "http://panel/", nil))
	if w.Code != 503 {
		t.Fatalf("queue limit status=%d", w.Code)
	}
	cancel()
	<-done
	if p.Snapshot().Waiting != 0 {
		t.Fatal("cancelled request retained")
	}
}

func TestUpstreamFailureIsNotHiddenOrReplayed(t *testing.T) {
	var attempts atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer up.Close()
	p, _ := New(Config{InitialTarget: "a", Targets: map[string]Target{"a": {URL: up.URL}}})
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("POST", "http://panel/write", strings.NewReader("mutation")))
	if w.Code != 502 || attempts.Load() != 1 {
		t.Fatalf("status=%d sends=%d", w.Code, attempts.Load())
	}
}

func TestExpiredQueueReturnsErrorWithoutDispatch(t *testing.T) {
	var writes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
	}))
	defer up.Close()
	p, err := New(Config{InitialTarget: "a", Targets: map[string]Target{"a": {URL: up.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	p.maxWait = 10 * time.Millisecond
	if err = p.Pause(); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("POST", "http://panel/write", strings.NewReader("mutation")))
	if w.Code != http.StatusGatewayTimeout || writes.Load() != 0 || p.Snapshot().Waiting != 0 {
		t.Fatalf("status=%d writes=%d state=%+v", w.Code, writes.Load(), p.Snapshot())
	}
}

func TestRejectUnsafeOrigins(t *testing.T) {
	for _, u := range []string{"http://10.0.0.1:7000", "https://user:password@example.com", "https://example.com/path", "ftp://example.com"} {
		if _, err := New(Config{InitialTarget: "a", Targets: map[string]Target{"a": {URL: u}}}); err == nil {
			t.Errorf("accepted %s", u)
		}
	}
}

func TestServeRecoversOrphanedControlSocket(t *testing.T) {
	// A short path also fits macOS's Unix socket length limit.
	dir, err := os.MkdirTemp("", "handoff-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socketPath := filepath.Join(dir, "admin.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Listen: "127.0.0.1:0", AdminSocket: socketPath, InitialTarget: "local", Targets: map[string]Target{"local": {URL: "http://127.0.0.1:7000"}}})
	}()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: time.Second}
	until(t, func() bool {
		r, err := client.Get("http://localhost/status")
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	})
	cancel()
	<-done
	if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("socket retained after shutdown: %v", err)
	}
}

func TestServeRejectsPublicControlDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	err := Serve(context.Background(), Config{Listen: "127.0.0.1:0", AdminSocket: filepath.Join(dir, "admin.sock"), InitialTarget: "local", Targets: map[string]Target{"local": {URL: "http://127.0.0.1:7000"}}})
	if err == nil || !strings.Contains(err.Error(), "directory must be private") {
		t.Fatalf("insecure control directory accepted: %v", err)
	}
}
