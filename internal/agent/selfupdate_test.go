package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/selfupdate"
)

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestUpdateAgentEndToEnd(t *testing.T) {
	ca := newTestCA(t)
	p := &fakePanel{
		t: t, ca: ca, lifetime: [2]time.Duration{-time.Minute, 30 * 24 * time.Hour},
		hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10),
	}
	addr := startPanel(t, p)
	dir := t.TempDir()
	ctx := t.Context()
	if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	exe := filepath.Join(binDir, "berth-agent")
	os.WriteFile(exe, []byte("old agent"), 0o755)
	newBin := []byte("new agent v0.0.2")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/downloads/berth-agent-linux-amd64" {
			w.Write(newBin)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	rt := &fakeRuntime{events: make(chan *agentpb.ContainerEvent, 1)}
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			PanelAddr: addr, DataDir: dir, Version: "v0.0.1",
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: time.Second, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond,
		}, Deps{Runtime: rt, Builder: fakeBuilder{}, MeshExec: noTailscale{}, SelfUpdate: func(u *selfUpdater) {
			u.exe = func() (string, error) { return exe, nil }
			u.check = func(_ context.Context, bin string) (string, error) {
				b, err := os.ReadFile(bin)
				if err != nil {
					return "", err
				}
				return strings.TrimPrefix(string(b), "new agent "), nil
			}
		}})
	}()
	var hello *agentpb.Hello
	select {
	case hello = <-p.hellos:
	case <-time.After(10 * time.Second):
		t.Fatal("no Hello")
	}
	if !hello.GetSelfUpdate() || hello.GetArch() != runtime.GOARCH {
		t.Fatalf("hello self_update=%v arch=%q", hello.GetSelfUpdate(), hello.GetArch())
	}
	s := <-p.sessions
	send := func(id string, u *agentpb.UpdateAgent) *agentpb.CommandResult {
		t.Helper()
		if err := s.stream.Send(&agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_UpdateAgent{UpdateAgent: u}}); err != nil {
			t.Fatal(err)
		}
		return s.waitResult(t, id)
	}
	url := srv.URL + "/downloads/berth-agent-linux-amd64"

	// A wrong digest, a binary that reports another version, a bad URL: refused, nothing swapped.
	if r := send("u1", &agentpb.UpdateAgent{Version: "v0.0.2", Sha256: strings.Repeat("0", 64), Url: url}); r.GetOk() || !strings.Contains(r.GetError(), "checksum mismatch") {
		t.Fatalf("bad sha: %+v", r)
	}
	if r := send("u2", &agentpb.UpdateAgent{Version: "v0.0.3", Sha256: hexSum(newBin), Url: url}); r.GetOk() || !strings.Contains(r.GetError(), "reports version") {
		t.Fatalf("wrong version: %+v", r)
	}
	if r := send("u3", &agentpb.UpdateAgent{Version: "v0.0.2", Sha256: hexSum(newBin), Url: "file:///etc/passwd"}); r.GetOk() {
		t.Fatalf("file URL accepted: %+v", r)
	}
	if r := send("u4", &agentpb.UpdateAgent{Version: "v0.0.1", Sha256: hexSum(newBin), Url: url}); !r.GetOk() {
		t.Fatalf("same version must be ok: %+v", r)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old agent" {
		t.Fatalf("binary changed by a refused update: %q", b)
	}
	if left, _ := os.ReadDir(binDir); len(left) != 1 {
		t.Fatalf("temp files left: %v", left)
	}

	if r := send("u5", &agentpb.UpdateAgent{Version: "v0.0.2", Sha256: hexSum(newBin), Url: url}); !r.GetOk() {
		t.Fatalf("update: %+v", r)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestart) {
			t.Fatalf("Run returned %v, want ErrRestart", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not restart")
	}
	if b, _ := os.ReadFile(exe); string(b) != string(newBin) {
		t.Fatalf("exe = %q", b)
	}
	if b, _ := os.ReadFile(exe + selfupdate.PrevSuffix); string(b) != "old agent" {
		t.Fatalf("prev = %q", b)
	}
}

func TestUpdateAgentWithBuilderAndCrossGenSync(t *testing.T) {
	binDir := t.TempDir()
	exe := filepath.Join(binDir, "berth-agent")
	builderExe := filepath.Join(binDir, "berth-builder")
	if err := os.WriteFile(exe, []byte("old agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	v1Builder := []byte("builder v0.0.1")
	v2Agent := []byte("agent v0.0.2")
	v2Builder := []byte("builder v0.0.2")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/berth-builder-v1":
			_, _ = w.Write(v1Builder)
		case "/downloads/berth-agent-v2":
			_, _ = w.Write(v2Agent)
		case "/downloads/berth-builder-v2":
			_, _ = w.Write(v2Builder)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var builderStopped int
	u := newSelfUpdater("v0.0.1", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, func() {})
	u.exe = func() (string, error) { return exe, nil }
	u.onBuilderUpdated = func(context.Context) { builderStopped++ }
	u.check = func(_ context.Context, bin string) (string, error) {
		b, err := os.ReadFile(bin)
		if err != nil {
			return "", err
		}
		s := string(b)
		s = strings.TrimPrefix(s, "agent ")
		s = strings.TrimPrefix(s, "builder ")
		return s, nil
	}
	u.dataplane = func(context.Context, string) bool { return true }

	ctx := context.Background()

	// 1. Same agent version + missing berth-builder -> installs berth-builder without restart.
	restart, err := u.apply(ctx, &agentpb.UpdateAgent{
		Version:       "v0.0.1",
		BuilderUrl:    srv.URL + "/downloads/berth-builder-v1",
		BuilderSha256: hexSum(v1Builder),
	})
	if err != nil || restart {
		t.Fatalf("builder-only install: restart=%v err=%v", restart, err)
	}
	if b, err := os.ReadFile(builderExe); err != nil || string(b) != string(v1Builder) {
		t.Fatalf("builderExe = %q err=%v", b, err)
	}
	if builderStopped != 1 {
		t.Fatalf("onBuilderUpdated calls = %d, want 1", builderStopped)
	}
	// Idempotent second call skips download when checksum matches.
	restart, err = u.apply(ctx, &agentpb.UpdateAgent{
		Version:       "v0.0.1",
		BuilderUrl:    srv.URL + "/downloads/missing",
		BuilderSha256: hexSum(v1Builder),
	})
	if err != nil || restart {
		t.Fatalf("idempotent builder check: restart=%v err=%v", restart, err)
	}

	// 2. Bad builder digest aborts before replacing berth-agent.
	if _, err := u.apply(ctx, &agentpb.UpdateAgent{
		Version:       "v0.0.2",
		Url:           srv.URL + "/downloads/berth-agent-v2",
		Sha256:        hexSum(v2Agent),
		BuilderUrl:    srv.URL + "/downloads/berth-builder-v2",
		BuilderSha256: strings.Repeat("a", 64),
	}); err == nil {
		t.Fatal("expected failure on bad builder sha256")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old agent" {
		t.Fatalf("agent replaced despite bad builder sha: %q", b)
	}

	// 3. Full upgrade swaps both berth-builder (keeping .prev) and berth-agent, requesting restart.
	restart, err = u.apply(ctx, &agentpb.UpdateAgent{
		Version:       "v0.0.2",
		Url:           srv.URL + "/downloads/berth-agent-v2",
		Sha256:        hexSum(v2Agent),
		BuilderUrl:    srv.URL + "/downloads/berth-builder-v2",
		BuilderSha256: hexSum(v2Builder),
	})
	if err != nil || !restart {
		t.Fatalf("full upgrade: restart=%v err=%v", restart, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != string(v2Agent) {
		t.Fatalf("agent = %q", b)
	}
	if b, _ := os.ReadFile(builderExe); string(b) != string(v2Builder) {
		t.Fatalf("builder = %q", b)
	}
	if b, _ := os.ReadFile(builderExe + selfupdate.PrevSuffix); string(b) != string(v1Builder) {
		t.Fatalf("builder.prev = %q", b)
	}
	if builderStopped != 2 {
		t.Fatalf("onBuilderUpdated calls = %d, want 2", builderStopped)
	}

	// 4. A repeated command before the restart keeps the binary that is known to run.
	if restart, err := u.apply(ctx, &agentpb.UpdateAgent{Version: "v0.0.2", Url: srv.URL + "/downloads/berth-agent-v2", Sha256: hexSum(v2Agent)}); err == nil || restart {
		t.Fatalf("second update before the restart: restart=%v err=%v", restart, err)
	}
	if b, _ := os.ReadFile(exe + selfupdate.PrevSuffix); string(b) != "old agent" {
		t.Fatalf("agent.prev = %q", b)
	}
}

func TestUpdateAgentRollsBackBuilderOnAgentSwapFailure(t *testing.T) {
	binDir := t.TempDir()
	exe := filepath.Join(binDir, "berth-agent")
	builderExe := filepath.Join(binDir, "berth-builder")
	if err := os.WriteFile(exe, []byte("agent v0.0.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(builderExe, []byte("builder v0.0.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	v2Agent := []byte("agent v0.0.2")
	v2Builder := []byte("builder v0.0.2")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/agent":
			_, _ = w.Write(v2Agent)
		case "/downloads/builder":
			_, _ = w.Write(v2Builder)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newSelfUpdater("v0.0.1", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, func() {})
	u.exe = func() (string, error) { return exe, nil }
	u.check = func(_ context.Context, bin string) (string, error) {
		b, err := os.ReadFile(bin)
		if err != nil {
			return "", err
		}
		s := strings.TrimPrefix(strings.TrimPrefix(string(b), "agent "), "builder ")
		return s, nil
	}
	// Force selfupdate.Swap(exe, tmp) to fail by removing exe right before the swap.
	u.dataplane = func(context.Context, string) bool {
		_ = os.Remove(exe)
		return true
	}

	if _, err := u.apply(context.Background(), &agentpb.UpdateAgent{
		Version:       "v0.0.2",
		Url:           srv.URL + "/downloads/agent",
		Sha256:        hexSum(v2Agent),
		BuilderUrl:    srv.URL + "/downloads/builder",
		BuilderSha256: hexSum(v2Builder),
	}); err == nil {
		t.Fatal("expected swap failure")
	}
	if b, err := os.ReadFile(builderExe); err != nil || string(b) != "builder v0.0.1" {
		t.Fatalf("builder was not rolled back after agent swap failure: %q (err=%v)", b, err)
	}
}

func TestUpdateAgentDownloadRetriesTransientErrors(t *testing.T) {
	oldDelay := downloadRetryDelay
	downloadRetryDelay = time.Millisecond
	t.Cleanup(func() { downloadRetryDelay = oldDelay })

	binDir := t.TempDir()
	exe := filepath.Join(binDir, "berth-agent")
	if err := os.WriteFile(exe, []byte("agent v0.0.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	v1Builder := []byte("builder v0.0.1")
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(v1Builder)
	}))
	defer srv.Close()

	u := newSelfUpdater("v0.0.1", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, func() {})
	u.exe = func() (string, error) { return exe, nil }
	u.check = func(_ context.Context, bin string) (string, error) {
		b, err := os.ReadFile(bin)
		return strings.TrimPrefix(string(b), "builder "), err
	}

	restart, err := u.apply(context.Background(), &agentpb.UpdateAgent{
		Version:       "v0.0.1",
		BuilderUrl:    srv.URL + "/downloads/builder",
		BuilderSha256: hexSum(v1Builder),
	})
	if err != nil || restart {
		t.Fatalf("apply after transient 503s: restart=%v err=%v", restart, err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}
