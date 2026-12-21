package agentsrv

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/store"
)

type logSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A node that drops (here a clean close by the agent, so Info) is logged with why and how the stream ended, and its return with how long
// it was away: the panel's half of an outage record.
func TestDisconnectAndReturnAreLogged(t *testing.T) {
	logs := &logSink{}
	h := newHarness(t, Config{Logger: slog.New(slog.NewTextHandler(logs, nil))})
	token, _, _, _ := h.srv.CreateJoinToken(context.Background(), false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
	if err := a.stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "disconnected", func() bool { return !h.srv.Registry().Connected(e.id) })
	waitFor(t, "disconnect record", func() bool { return strings.Contains(logs.String(), `msg="node disconnected"`) })
	time.Sleep(50 * time.Millisecond)
	if _, err := h.connect(e, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reconnect record", func() bool { return strings.Count(logs.String(), `msg="node connected"`) == 2 })
	out := logs.String()
	for _, want := range []string{
		`level=INFO msg="node disconnected"`, "reason=", "lasted=", "last_message=", "path=",
		"away=", "left_because=", "left_via=",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "away=") != 1 {
		t.Fatalf("only the return records away:\n%s", out)
	}
}

func TestDisconnectReason(t *testing.T) {
	if got := disconnectReason(nil); got != "closed" {
		t.Fatal(got)
	}
	if got := disconnectReason(context.Canceled); got != "canceled" {
		t.Fatal(got)
	}
}

// Disconnects are stored, not only logged: the node list and the node alert rules read them
// after the log is gone. A clean close is marked so; a stream that stops heartbeating is a drop.
func TestDisconnectsArePersisted(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, Config{HeartbeatTimeout: 300 * time.Millisecond})
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	rows := func() []store.NodeDisconnect {
		l, err := h.st.System().NodeDisconnects(ctx, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	reg := h.srv.Registry()

	// A clean close by the agent: it half-closes its stream before it goes.
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return reg.Connected(e.id) })
	if err := a.stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "clean close stored", func() bool { return len(rows()) == 1 })
	if d := rows()[0]; d.NodeID != e.id || !d.Clean || !d.BackAt.IsZero() || d.Reason != "agent closed the stream" {
		t.Fatalf("clean close %+v", d)
	}
	if err := a.await(); err != io.EOF {
		t.Fatalf("the panel ends a stream the agent closed without an error, got %v", err)
	}

	// The node returns and then goes silent: the first row is closed, the second is a drop.
	if _, err = h.connect(e, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "return stored", func() bool { l := rows(); return len(l) == 1 && !l[0].BackAt.IsZero() })
	waitFor(t, "missed heartbeats stored", func() bool { return len(rows()) == 2 })
	if d := rows()[1]; d.Clean || !strings.Contains(d.Reason, "missed heartbeats") || !d.BackAt.IsZero() {
		t.Fatalf("drop %+v", d)
	}
}

// answerUpdate sends the node an UpdateAgent command for version and answers it as an agent does.
func answerUpdate(t *testing.T, h *harness, e *enrolled, a *fakeAgent, version string) {
	t.Helper()
	sent := make(chan error, 1)
	go func() {
		res, err := h.srv.Registry().Send(context.Background(), e.id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_UpdateAgent{UpdateAgent: &agentpb.UpdateAgent{Version: version}}})
		if err == nil && !res.GetOk() {
			err = errors.New(res.GetError())
		}
		sent <- err
	}()
	for {
		m, err := a.stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if m.GetUpdateAgent() == nil {
			continue // the HelloAck and the endpoint push come first
		}
		if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: &agentpb.CommandResult{RequestId: m.GetRequestId(), Ok: true}}}); err != nil {
			t.Fatal(err)
		}
		break
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
}

// The note that an agent is about to restart is good for one stream end and gone once the node
// is back: a drop a minute after a quick restart is a drop.
func TestRestartNoteIsUsedOnce(t *testing.T) {
	h := newHarness(t, Config{})
	reg := h.srv.Registry()
	note := func() {
		reg.mu.Lock()
		reg.restarting["n"] = reg.now()
		reg.mu.Unlock()
	}
	note()
	if !reg.takeRestart("n") || reg.takeRestart("n") {
		t.Fatal("the note counts once")
	}
	note()
	_, cancel := context.WithCancel(context.Background())
	reg.register(&conn{nodeID: "n", done: make(chan struct{}), cancel: cancel})
	if reg.takeRestart("n") {
		t.Fatal("the node connected again: its next stream end is not that restart")
	}
	reg.mu.Lock()
	reg.restarting["n"] = reg.now().Add(-2 * restartGrace)
	reg.mu.Unlock()
	if reg.takeRestart("n") {
		t.Fatal("a stale note")
	}
}

// A stream the panel cancels because a send to the agent got stuck is a drop: the agent stopped
// reading. The stream's own context is still alive then, like after a replacement.
func TestStuckSendIsADrop(t *testing.T) {
	old := sendTimeoutNanos.Swap(int64(20 * time.Millisecond))
	defer sendTimeoutNanos.Store(old)
	h := newHarness(t, Config{})
	live := context.Background()
	ctx, cancel := context.WithCancel(live)
	c := &conn{nodeID: "n", stream: blockingStream{ctx: ctx}, done: make(chan struct{}), cancel: cancel}
	if err := c.send(&agentpb.PanelMessage{RequestId: "r"}); err == nil {
		t.Fatal("a stuck send reported success")
	}
	if err, clean := h.srv.streamEnd(c, live, nil); clean || disconnectReason(err) != "Unavailable: a send to the agent timed out" {
		t.Fatalf("clean=%v reason=%q", clean, disconnectReason(err))
	}
	// A cancel that is not a stuck send is still the panel's own, orderly one.
	_, cancel2 := context.WithCancel(live)
	if err, clean := h.srv.streamEnd(&conn{nodeID: "n", cancel: cancel2}, live, nil); !clean || disconnectReason(err) != "Canceled: connection replaced or closed" {
		t.Fatalf("clean=%v reason=%q", clean, disconnectReason(err))
	}
}

// What the panel cannot tell from the gRPC code alone: a stream that was reset and a connection
// that went away both arrive as Canceled, like a context the panel cancelled itself. Neither was
// announced, so both are drops; only a half-close, a replacement and the cases the panel knows
// about (it is stopping, it asked the agent to update) are clean.
func TestUnannouncedStreamEndIsADrop(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		end   func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn)
		clean bool
		want  string
	}{
		{"connection reset", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			_ = raw.SetLinger(0) // RST: what a middlebox or a TCP user timeout leaves
			_ = raw.Close()
		}, false, "Unavailable: connection lost or stream reset by the agent"},
		{"connection closed", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			_ = raw.Close()
		}, false, "Unavailable: connection lost or stream reset by the agent"},
		{"stream reset by the agent", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			a.cancel()
		}, false, "Unavailable: connection lost or stream reset by the agent"},
		{"stream reset after an update command", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			answerUpdate(t, h, e, a, "v2")
			a.cancel()
		}, true, "Canceled: agent restarting for an update"},
		{"stream reset after an update to the version it runs", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			answerUpdate(t, h, e, a, "test") // only the builder is replaced: no restart follows
			a.cancel()
		}, false, "Unavailable: connection lost or stream reset by the agent"},
		{"disconnected by the panel", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			h.srv.Registry().Disconnect(e.id)
		}, true, "Canceled: connection replaced or closed"},
		{"panel stopping", func(t *testing.T, h *harness, e *enrolled, a *fakeAgent, raw *net.TCPConn) {
			h.srv.stopping.Store(true)
			_ = raw.Close()
		}, true, "Canceled: panel stopping"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
			e, err := h.enroll(token)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var raw net.Conn
			cc, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(credentials.NewTLS(h.mtls(e.cert))),
				grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
					conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
					mu.Lock()
					raw = conn
					mu.Unlock()
					return conn, err
				}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cc.Close() })
			sctx, cancel := context.WithCancel(ctx)
			t.Cleanup(cancel)
			st, err := agentpb.NewAgentServiceClient(cc).Connect(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: &agentpb.Hello{NodeId: e.id, Version: "test", BackendIp: "127.0.0.1", CpuMilli: 2000, MemoryMb: 4096}}}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
			mu.Lock()
			tcp := raw.(*net.TCPConn)
			mu.Unlock()
			c.end(t, h, e, &fakeAgent{stream: st, cancel: cancel}, tcp)
			var rows []store.NodeDisconnect
			waitFor(t, "disconnect stored", func() bool {
				rows, err = h.st.System().NodeDisconnects(ctx, time.Time{})
				return err == nil && len(rows) == 1
			})
			if d := rows[0]; d.Clean != c.clean || d.Reason != c.want {
				t.Fatalf("clean=%v reason=%q, want clean=%v reason=%q", d.Clean, d.Reason, c.clean, c.want)
			}
		})
	}
}
