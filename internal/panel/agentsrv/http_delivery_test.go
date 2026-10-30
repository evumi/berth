package agentsrv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// HTTP handlers can commit external effects before the agent loses its connection.
// A restarted agent has no durable HTTP receipt, so its replacement must not receive a replay.
func TestHTTPInvocationNotReplayedAfterDisconnect(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "http-once", Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{Method: "POST", Path: "/recover"}}})
		done <- err
	}()
	streams["n"].waitMsgs(t, 1)
	replacement := &fakeConnStream{}
	r.register(&conn{nodeID: "n", stream: replacement, done: make(chan struct{}), cancel: func() {}})
	close(conns["n"].done)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("lost response must remain unknown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send did not finish")
	}
	if got := len(replacement.msgs()); got != 0 {
		t.Fatalf("HTTP request replayed %d times to replacement agent", got)
	}
}

type failedHTTPStream struct {
	*fakeConnStream
	failed chan struct{}
}

func (s *failedHTTPStream) Send(*agentpb.PanelMessage) error {
	select {
	case s.failed <- struct{}{}:
	default:
	}
	return errors.New("stream send failed")
}

func TestHTTPInvocationNotReplayedAfterSendFailure(t *testing.T) {
	r, conns, _ := newExecRegistry(t, "n")
	stream := &failedHTTPStream{fakeConnStream: &fakeConnStream{}, failed: make(chan struct{}, 1)}
	conns["n"].stream = stream
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{Method: "POST", Path: "/recover"}}})
		done <- err
	}()
	select {
	case <-stream.failed:
	case <-ctx.Done():
		t.Fatal("send not attempted")
	}
	replacement := &fakeConnStream{}
	r.register(&conn{nodeID: "n", stream: replacement, done: make(chan struct{}), cancel: func() {}})
	close(conns["n"].done)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ambiguous send succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send did not finish")
	}
	if len(replacement.msgs()) != 0 {
		t.Fatal("ambiguous HTTP send replayed")
	}
}
