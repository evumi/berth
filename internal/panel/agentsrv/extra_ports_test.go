package agentsrv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// An agent without extra_ports would drop them and leave a D2 member unreachable from other
// nodes; a capable one gets the run.
func TestExtraPortsSendRequiresCapableAgent(t *testing.T) {
	for _, capable := range []bool{false, true} {
		r, conns, streams := newExecRegistry(t, "n")
		conns["n"].caps.ExtraPorts = capable
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		done := make(chan error, 1)
		go func() {
			_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "x", Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
				ContainerPort: 8080, ExtraPorts: []int32{5001},
			}}})
			done <- err
		}()
		if capable {
			waitFor(t, "capable run send", func() bool { return len(streams["n"].msgs()) == 1 })
			r.mu.Lock()
			ch := r.pending["x"]
			r.mu.Unlock()
			ch <- &agentpb.CommandResult{RequestId: "x", Ok: true}
		}
		err := <-done
		cancel()
		if capable && err != nil {
			t.Fatalf("capable agent: %v", err)
		}
		if !capable {
			if !errors.Is(err, ErrExtraPortsUnsupported) {
				t.Fatalf("older agent: %v", err)
			}
			if len(streams["n"].msgs()) != 0 {
				t.Fatal("extra ports delivered to an older agent")
			}
		}
	}
}

// An agent without the writer check would ignore required_writer and start an unverified
// DuckDB writer: it never gets the run.
func TestRequiredWriterSendRequiresCapableAgent(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.DuckDBWriterCheck = false
	_, err := r.Send(t.Context(), "n", &agentpb.PanelMessage{RequestId: "x", Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
		ContainerPort: 8080, RequiredWriter: "handoff-v1",
	}}})
	if !errors.Is(err, ErrWriterCheckUnsupported) {
		t.Fatalf("older agent: %v", err)
	}
	if len(streams["n"].msgs()) != 0 {
		t.Fatal("writer run delivered to an older agent")
	}
}
