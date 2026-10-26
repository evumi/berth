package agentsrv

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// waitMsgs waits until at least n messages were sent (terminal messages go through a queue).
func (f *fakeConnStream) waitMsgs(t *testing.T, n int) []*agentpb.PanelMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		ms := f.msgs()
		if len(ms) >= n {
			return ms
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d messages sent, want %d", len(ms), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// stuckStream accepts the first `free` messages, then blocks every Send until released.
type stuckStream struct {
	grpc.ServerStream
	free    int32
	sent    atomic.Int32
	release chan struct{}
}

func (s *stuckStream) Send(*agentpb.PanelMessage) error {
	if s.sent.Add(1) > s.free {
		<-s.release
	}
	return nil
}

func (s *stuckStream) Recv() (*agentpb.AgentMessage, error) { return nil, io.EOF }

// Review 2026-10-26 (round 2): terminal input went straight to the node's shared stream under
// its send lock, so an agent that stopped reading blocked the browser's input goroutine (and
// the session) forever. Input is queued per session now; a stream that does not take it within
// execSendTimeout ends the session with node_busy and Input never blocks longer than that.
func TestExecInputDoesNotBlockOnStuckStream(t *testing.T) {
	old := execSendTimeout
	execSendTimeout = 100 * time.Millisecond
	defer func() { execSendTimeout = old }()

	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	st := &stuckStream{free: 1, release: make(chan struct{})} // ExecStart goes through
	defer close(st.release)
	c := &conn{nodeID: "node_a", stream: st, done: make(chan struct{}), cancel: func() {}}
	r.register(c)
	sess, err := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "i"})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < execQueue*4 && err == nil; i++ {
			err = sess.Input([]byte("x"))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("input to a stuck node never failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Input blocked on a stuck node stream")
	}
	drain(t, sess)
	if end := sess.End(); end.Code != "node_busy" {
		t.Fatalf("end %+v", end)
	}
	// Close of the dropped session returns at once
	closed := make(chan struct{})
	go func() { sess.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close blocked")
	}
}

// A single send that hangs (the queue is not full) also ends the session after the timeout.
func TestExecSlowSendEndsSession(t *testing.T) {
	old := execSendTimeout
	execSendTimeout = 100 * time.Millisecond
	defer func() { execSendTimeout = old }()

	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	st := &stuckStream{free: 1, release: make(chan struct{})}
	defer close(st.release)
	r.register(&conn{nodeID: "node_a", stream: st, done: make(chan struct{}), cancel: func() {}})
	sess, err := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "i"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Input([]byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	drain(t, sess)
	if end := sess.End(); end.Code != "node_busy" {
		t.Fatalf("end %+v", end)
	}
}
