package agentsrv

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// blockingStream's Send blocks until its context is cancelled, like gRPC under flow control
// when the agent stops reading.
type blockingStream struct {
	agentpb.AgentService_ConnectServer
	ctx context.Context
}

func (b blockingStream) Send(*agentpb.PanelMessage) error {
	<-b.ctx.Done()
	return b.ctx.Err()
}

func TestSendTimeoutTearsDownStuckStream(t *testing.T) {
	old := sendTimeout
	sendTimeout = 50 * time.Millisecond
	defer func() { sendTimeout = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &conn{nodeID: "n", stream: blockingStream{ctx: ctx}, done: make(chan struct{}), cancel: cancel}

	start := time.Now()
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ { // the second send queues behind the stuck first one
		go func() { errs <- c.send(&agentpb.PanelMessage{RequestId: "r"}) }()
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err == nil {
				t.Fatal("a stuck send reported success")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("send stayed blocked past the timeout")
		}
	}
	if time.Since(start) > time.Second {
		t.Fatalf("sends took %v", time.Since(start))
	}
}
