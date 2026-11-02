package agentsrv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestEdgeLogsOfflineAndUnsupported(t *testing.T) {
	r, _, streams := newExecRegistry(t, "n")
	for _, tc := range []struct{ node, state string }{{"missing", "offline"}, {"n", "unsupported"}} {
		v, err := r.NodeEdgeLogs(context.Background(), tc.node)
		if err != nil || v.State != tc.state || len(v.Entries) != 0 {
			t.Fatalf("%+v %v", v, err)
		}
	}
	if len(streams["n"].msgs()) != 0 {
		t.Fatal("sent to unsupported agent")
	}
}

func TestEdgeLogsRechecksReconnectCapability(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.EdgeLogs = true
	conns["n"].caps.EdgeLogHistory = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_EdgeLogs{EdgeLogs: &agentpb.ReadEdgeLogs{}}})
		done <- err
	}()
	waitFor(t, "first log read", func() bool { return len(streams["n"].msgs()) == 1 })
	legacy := &fakeConnStream{}
	r.register(&conn{nodeID: "n", stream: legacy, done: make(chan struct{}), cancel: func() {}})
	close(conns["n"].done)
	if err := <-done; !errors.Is(err, ErrEdgeLogsUnsupported) {
		t.Fatal(err)
	}
	if len(legacy.msgs()) != 0 {
		t.Fatal("sent to downgraded agent")
	}
}

func TestEdgeLogsSnapshotAndCancellation(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		r, conns, streams := newExecRegistry(t, "n")
		conns["n"].caps.EdgeLogs = true
		conns["n"].caps.EdgeLogHistory = true
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		done := make(chan error, 1)
		go func() {
			v, err := r.NodeEdgeLogs(ctx, "n")
			if err == nil && (v.State != "ready" || len(v.Entries) != 1) {
				err = errors.New("missing log snapshot")
			}
			done <- err
		}()
		waitFor(t, "log command", func() bool { return len(streams["n"].msgs()) == 1 })
		if cancelRead {
			cancel()
		} else {
			id := streams["n"].msgs()[0].RequestId
			r.deliverResult(&agentpb.CommandResult{RequestId: id, Ok: true, Result: &agentpb.CommandResult_EdgeLogsJson{EdgeLogsJson: []byte(`{"state":"ready","entries":[{"level":"INFO","message":"edge: listener started"}]}`)}})
		}
		err := <-done
		if cancelRead && !errors.Is(err, context.Canceled) || !cancelRead && err != nil {
			t.Fatal(err)
		}
		cancel()
		r.mu.Lock()
		pending := len(r.pending)
		r.mu.Unlock()
		if pending != 0 {
			t.Fatal("read left a pending request")
		}
	}
}
