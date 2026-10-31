package agent

import (
	"context"
	"errors"
	"sync"

	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
)

// volumeRunner keeps bulk streams on the panel connection of the current session. A command
// snapshots it once; a reconnect cancels that command instead of splicing two transfers.
type volumeRunner struct {
	runtime *volcopy.Runner
	mu      sync.Mutex
	client  agentpb.AgentServiceClient
}

func (r *volumeRunner) setClient(c agentpb.AgentServiceClient) {
	r.mu.Lock()
	r.client = c
	r.mu.Unlock()
}

func (r *volumeRunner) getClient() (agentpb.AgentServiceClient, error) {
	r.mu.Lock()
	c := r.client
	r.mu.Unlock()
	if c == nil {
		return nil, errors.New("volume transfer panel connection unavailable")
	}
	return c, nil
}

func (r *volumeRunner) Export(ctx context.Context, q *agentpb.ExportVolume) (*agentpb.VolumeTransferResult, error) {
	c, err := r.getClient()
	if err != nil {
		return nil, err
	}
	return r.runtime.Export(ctx, q, func(ctx context.Context) (volcopy.Sender, error) { return c.SendVolume(ctx) })
}

func (r *volumeRunner) Import(ctx context.Context, q *agentpb.ImportVolume) (*agentpb.VolumeTransferResult, error) {
	c, err := r.getClient()
	if err != nil {
		return nil, err
	}
	return r.runtime.Import(ctx, q, func(ctx context.Context) (volcopy.Receiver, error) {
		return c.ReceiveVolume(ctx, &agentpb.ReceiveVolumeRequest{TransferId: q.GetTransferId(), Token: q.GetToken()})
	})
}
