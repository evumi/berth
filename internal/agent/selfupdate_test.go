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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
		}, Deps{Runtime: rt, Builder: fakeBuilder{}, SelfUpdate: func(u *selfUpdater) {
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
