package agent

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

func TestVolumeCapabilityRequiresConcreteRuntime(t *testing.T) {
	for _, ready := range []bool{false, true} {
		a := &agent{rt: &fakeRuntime{}, id: &identityHolder{id: &Identity{NodeID: "node"}}, mesh: &meshNode{}, endpoints: &panelEndpoints{}, disp: &dispatcher{}}
		if ready {
			a.disp.volumes = &volumeRunner{runtime: &volcopy.Runner{}}
		}
		h, err := a.hello(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if h.VolumeTransfer != ready {
			t.Fatalf("ready=%v advertised=%v", ready, h.VolumeTransfer)
		}
	}
}

// An agent that serves per-node Valkey cells and the KV read endpoint says so, so the panel
// sends it the cell of its region (Hello.regional_cells).
func TestHelloAdvertisesRegionalCells(t *testing.T) {
	a := &agent{rt: &fakeRuntime{}, id: &identityHolder{id: &Identity{NodeID: "node"}}, mesh: &meshNode{}, endpoints: &panelEndpoints{}, disp: &dispatcher{}}
	h, err := a.hello(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !h.GetRegionalCells() {
		t.Fatal("regional_cells not advertised")
	}
}

func TestVolumeClientSessionSynchronization(t *testing.T) {
	r := &volumeRunner{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				r.setClient(nil)
				_, _ = r.getClient()
			}
		})
	}
	wg.Wait()
	if _, err := r.getClient(); err == nil {
		t.Fatal("missing client accepted")
	}
}

type volumeBlockingDocker struct {
	volcopy.Docker
	entered chan struct{}
}

func (d *volumeBlockingDocker) VolumeInspect(ctx context.Context, _ string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	close(d.entered)
	<-ctx.Done()
	return client.VolumeInspectResult{}, ctx.Err()
}

func TestVolumeCommandsUseSeparateSlotsAndSessionContext(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	d.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	d.exportSem = make(chan struct{}, 1)
	d.importSem = make(chan struct{}, 1)
	// Saturated ordinary/import slots must not keep an export from reaching Docker.
	for range cap(d.cmdSem) {
		d.cmdSem <- struct{}{}
	}
	d.importSem <- struct{}{}
	blocking := &volumeBlockingDocker{entered: make(chan struct{})}
	d.volumes = &volumeRunner{runtime: &volcopy.Runner{Docker: blocking}, client: &unusedVolumeClient{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.handle(context.Background(), ctx, &agentpb.PanelMessage{RequestId: "export", Cmd: &agentpb.PanelMessage_ExportVolume{ExportVolume: &agentpb.ExportVolume{Volume: "berth-org_a-svc_a-env_a-data", TransferId: "t", Token: "s"}}})
	select {
	case <-blocking.entered:
	case <-time.After(time.Second):
		t.Fatal("export blocked on unrelated semaphore")
	}
	cancel()
	res := s.nextResult(t, "export")
	if res.Ok {
		t.Fatal("cancelled export succeeded")
	}
	// The session failure must not be cached as a permanent transfer result.
	_, owner := d.cache.begin("export")
	if !owner {
		t.Fatal("session cancelled command retained in cache")
	}
}

type unusedVolumeClient struct{ agentpb.AgentServiceClient }

func TestVolumeCommandsUnavailableWithFakeRuntime(t *testing.T) {
	d := newTestDispatcher(t, &fakeRuntime{}, newSink())
	for _, q := range []*agentpb.PanelMessage{
		{Cmd: &agentpb.PanelMessage_ExportVolume{ExportVolume: &agentpb.ExportVolume{}}},
		{Cmd: &agentpb.PanelMessage_ImportVolume{ImportVolume: &agentpb.ImportVolume{}}},
	} {
		res := d.run(context.Background(), "request", q)
		if res.Ok || res.Error != "volume transfers are not available on this node" {
			t.Fatalf("result %v", res)
		}
	}
}
