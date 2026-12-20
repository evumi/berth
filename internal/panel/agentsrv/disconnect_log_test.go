package agentsrv

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
	a.cancel()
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

func TestDisconnectLevel(t *testing.T) {
	for _, c := range []struct {
		err  error
		want slog.Level
	}{
		{nil, slog.LevelInfo},
		{io.EOF, slog.LevelInfo},
		{status.Error(codes.Canceled, "context canceled"), slog.LevelInfo},
		{status.Error(codes.Unavailable, "connection timed out"), slog.LevelWarn},
		{status.Error(codes.DeadlineExceeded, "missed heartbeats"), slog.LevelWarn},
	} {
		if got := disconnectLevel(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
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

	// A clean close by the agent.
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return reg.Connected(e.id) })
	a.cancel()
	waitFor(t, "clean close stored", func() bool { return len(rows()) == 1 })
	if d := rows()[0]; d.NodeID != e.id || !d.Clean || !d.BackAt.IsZero() || d.Reason == "" {
		t.Fatalf("clean close %+v", d)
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
