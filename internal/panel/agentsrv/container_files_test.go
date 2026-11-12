package agentsrv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestContainerFilesSendRefusesIncapableConnection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		downgrade bool
	}{
		{"initial connection", false},
		{"downgrade on reconnect", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, conns, streams := newExecRegistry(t, "n")
			conns["n"].caps.ContainerFiles = tc.downgrade
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
					Files: []*agentpb.ContainerFile{{Path: "/etc/berth-tls/server.key", Content: []byte("private key")}},
				}}})
				done <- err
			}()
			rejectedStream := streams["n"]
			if tc.downgrade {
				waitFor(t, "first capable send", func() bool { return len(streams["n"].msgs()) == 1 })
				rejectedStream = &fakeConnStream{}
				legacy := &conn{nodeID: "n", stream: rejectedStream, done: make(chan struct{}), cancel: func() {}}
				r.register(legacy)
				close(conns["n"].done)
			}
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "container files refused") || !strings.Contains(err.Error(), "upgrade") {
					t.Fatalf("incapable connection: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("send did not refuse incapable agent")
			}
			if len(rejectedStream.msgs()) != 0 {
				t.Fatal("container files delivered to incapable connection")
			}
		})
	}
}

func TestContainerWithoutFilesStillSendsToLegacyAgent(t *testing.T) {
	r, _, streams := newExecRegistry(t, "n")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "no-files", Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{}}})
		done <- err
	}()
	waitFor(t, "legacy run send", func() bool { return len(streams["n"].msgs()) == 1 })
	r.mu.Lock()
	ch := r.pending["no-files"]
	r.mu.Unlock()
	ch <- &agentpb.CommandResult{RequestId: "no-files", Ok: true}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A background service's health command is refused up front on an agent that would drop it.
func TestHealthcheckSendRefusesIncapableConnection(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.ContainerHealthcheck = false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for name, msg := range map[string]*agentpb.PanelMessage{
		"run":     {Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{HealthcheckCommand: []string{"/check"}}}},
		"health":  {Cmd: &agentpb.PanelMessage_Health{Health: &agentpb.CheckHealth{ContainerId: "c1", Probe: "container"}}},
		"recover": {Cmd: &agentpb.PanelMessage_RecoverContainer{RecoverContainer: &agentpb.RecoverContainer{InstanceId: "i1", Health: &agentpb.CheckHealth{ContainerId: "c1", Probe: "container"}}}},
	} {
		_, err := r.Send(ctx, "n", msg)
		if !errors.Is(err, ErrHealthcheckUnsupported) || !strings.Contains(err.Error(), "upgrade") {
			t.Fatalf("%s to an incapable connection: %v", name, err)
		}
	}
	if len(streams["n"].msgs()) != 0 {
		t.Fatal("health command delivered to an incapable connection")
	}
}
