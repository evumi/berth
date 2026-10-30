package agentsrv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestPreviewBuildRetryRefusesDowngradedConnection(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].previewBuildIsolation = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{Preview: true}}})
		done <- err
	}()
	waitFor(t, "first preview send", func() bool { return len(streams["n"].msgs()) == 1 })
	legacyStream := &fakeConnStream{}
	legacy := &conn{nodeID: "n", stream: legacyStream, done: make(chan struct{}), cancel: func() {}}
	r.register(legacy)
	close(conns["n"].done)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "upgrade") {
			t.Fatalf("downgraded retry: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("retry did not fail closed")
	}
	if len(legacyStream.msgs()) != 0 {
		t.Fatal("preview replayed to legacy connection")
	}
}
