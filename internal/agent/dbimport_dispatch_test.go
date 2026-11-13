package agent

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/dbimport"
	"github.com/evumi/berth/internal/agentpb"
)

// blockingImporter applies until its stop context ends, then reports the client gone.
type blockingImporter struct{ started chan struct{} }

func (b blockingImporter) Run(stop context.Context, _ *agentpb.RunImport, _ func(context.Context) (dbimport.Source, error), logf dbimport.LogFunc) (*agentpb.ImportResult, error) {
	logf(false, []byte("pg_restore: processing\n"))
	close(b.started)
	<-stop.Done()
	return &agentpb.ImportResult{ReceivedBytes: 10}, dbimport.ErrCanceled
}

type nopAgentClient struct{ agentpb.AgentServiceClient }

// StopStream with RunImport's request id stops the import; the result says the client is gone.
func TestImportStoppedByStopStream(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	b := blockingImporter{started: make(chan struct{})}
	d.dbImport, d.dbImportSem = b, make(chan struct{}, 1)
	d.volumes = &volumeRunner{}
	d.volumes.setClient(nopAgentClient{})
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "i1", Cmd: &agentpb.PanelMessage_RunImport{RunImport: &agentpb.RunImport{Kind: "postgres"}}})
	select {
	case <-b.started:
	case <-time.After(5 * time.Second):
		t.Fatal("import did not start")
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "s1", Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: "i1"}}})
	r := s.nextResult(t, "i1")
	if r.GetOk() || !r.GetImport().GetCanceled() || r.GetImport().GetReceivedBytes() != 10 {
		t.Fatalf("result %+v, want a canceled import", r)
	}
	if out, eof := s.logs("i1"); !eof || out == "" {
		t.Fatalf("logs %q eof=%v", out, eof)
	}

	// A stop that arrives while the import waits for a slot is not lost.
	d.dbImportSem <- struct{}{}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "i2", Cmd: &agentpb.PanelMessage_RunImport{RunImport: &agentpb.RunImport{Kind: "postgres"}}})
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "s2", Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: "i2"}}})
	if r := s.nextResult(t, "i2"); r.GetOk() || !r.GetImport().GetCanceled() {
		t.Fatalf("queued import: %+v", r)
	}
	<-d.dbImportSem
}
