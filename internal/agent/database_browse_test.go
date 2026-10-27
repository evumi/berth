package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type testBrowser struct{ calls atomic.Int32 }

func (b *testBrowser) Browse(context.Context, *agentpb.DatabaseBrowse) (*agentpb.DatabaseBrowseResult, error) {
	b.calls.Add(1)
	return &agentpb.DatabaseBrowseResult{Json: []byte(`{}`)}, nil
}
func TestDatabaseBrowseDoesNotOutliveWaitingSession(t *testing.T) {
	d := newTestDispatcher(t, &fakeRuntime{}, newSink())
	b := &testBrowser{}
	d.browse = b
	ctx, cancel := context.WithCancel(context.Background())
	d.cmdSem <- struct{}{}
	d.cmdSem <- struct{}{}
	d.handle(context.Background(), ctx, &agentpb.PanelMessage{RequestId: "browse", Cmd: &agentpb.PanelMessage_DatabaseBrowse{DatabaseBrowse: &agentpb.DatabaseBrowse{ContainerId: "ctr"}}})
	cancel()
	<-d.cmdSem
	<-d.cmdSem
	// Give the queued command a chance to acquire the now-free slot. It must check
	// the canceled session even when both select branches are ready.
	time.Sleep(50 * time.Millisecond)
	if b.calls.Load() != 0 {
		t.Fatal("disconnected browser started database work")
	}
}

func (b *testBrowser) Query(context.Context, *agentpb.DatabaseQuery) (*agentpb.DatabaseQueryResult, error) {
	b.calls.Add(1)
	return &agentpb.DatabaseQueryResult{}, nil
}
func TestDatabaseQueryCancellationWhileQueued(t *testing.T) {
	d := newTestDispatcher(t, &fakeRuntime{}, newSink())
	b := &testBrowser{}
	d.browse = b
	d.cmdSem <- struct{}{}
	d.cmdSem <- struct{}{}
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "query-cancel", Cmd: &agentpb.PanelMessage_DatabaseQuery{DatabaseQuery: &agentpb.DatabaseQuery{}}})
	d.stopStream("query-cancel")
	<-d.cmdSem
	<-d.cmdSem
	time.Sleep(50 * time.Millisecond)
	if b.calls.Load() != 0 {
		t.Fatal("cancelled query executed")
	}
}
