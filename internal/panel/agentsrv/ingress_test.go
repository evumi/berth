package agentsrv

import (
	"context"
	"github.com/evumi/berth/internal/agentpb"
	"testing"
	"time"
)

func TestIngressRechecksCapabilityAfterReconnect(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.IngressUpgrade = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ConfigureIngress{ConfigureIngress: &agentpb.ConfigureIngress{}}})
		done <- err
	}()
	waitFor(t, "first promotion command", func() bool { return len(streams["n"].msgs()) == 1 })
	legacy := &fakeConnStream{}
	r.register(&conn{nodeID: "n", stream: legacy, done: make(chan struct{}), cancel: func() {}})
	close(conns["n"].done)
	if err := <-done; err == nil {
		t.Fatal("accepted a legacy agent")
	}
	if len(legacy.msgs()) != 0 {
		t.Fatal("sent promotion to legacy agent")
	}
}
