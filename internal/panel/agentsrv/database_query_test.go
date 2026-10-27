package agentsrv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestQuerySendNeverReplays(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "disconnect", true: "send failure"}[fail], func(t *testing.T) {
			r, conns, streams := newExecRegistry(t, "n")
			if fail {
				streams["n"].err = errors.New("lost stream")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "sql", Cmd: &agentpb.PanelMessage_DatabaseQuery{DatabaseQuery: &agentpb.DatabaseQuery{Write: true}}})
				done <- err
			}()
			if !fail {
				deadline := time.Now().Add(time.Second)
				for len(streams["n"].msgs()) == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				close(conns["n"].done)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("ambiguous send succeeded")
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("SQL waited for reconnect/replay")
			}
			if len(streams["n"].msgs()) > 1 {
				t.Fatal("SQL replayed")
			}
		})
	}
}
func TestQuerySendCancellationReachesAgent(t *testing.T) {
	r, _, streams := newExecRegistry(t, "n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "sql-cancel", Cmd: &agentpb.PanelMessage_DatabaseQuery{DatabaseQuery: &agentpb.DatabaseQuery{}}})
	if err == nil {
		t.Fatal("cancel succeeded")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, msg := range streams["n"].msgs() {
			if msg.GetStopStream().GetStreamId() == "sql-cancel" {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("query cancellation did not reach agent")
}
