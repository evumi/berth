package agent

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/agent/dbimport"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// runImport is RunImport: the client output goes out as LOG_KIND_IMPORT chunks of the request
// id (redacted by the runner, capped), then eof, then the result. stop ends with a StopStream
// for the request id or with the session; the result then says whether the client is gone.
func (d *dispatcher) runImport(stop context.Context, id string, req *agentpb.RunImport) *agentpb.CommandResult {
	vals := []string{req.GetToken()}
	for _, v := range req.GetDbEnv() {
		vals = append(vals, v)
	}
	red := redact.New(vals)
	if d.dbImport == nil || d.volumes == nil {
		return &agentpb.CommandResult{Error: "database import is not available on this node"}
	}
	c, err := d.volumes.getClient()
	if err != nil {
		return fail(err, red)
	}
	open := func(ctx context.Context) (dbimport.Source, error) {
		return c.FetchImport(ctx, &agentpb.FetchImportRequest{TransferId: req.GetTransferId(), Token: req.GetToken()})
	}
	// Output keeps flowing after a stop (send gives up when the session is gone).
	out := context.WithoutCancel(stop)
	logf := func(stderr bool, line []byte) {
		d.send(out, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
			StreamId: id, Kind: agentpb.LogKind_LOG_KIND_IMPORT, AtUnixNano: time.Now().UnixNano(), Stderr: stderr, Data: line,
		}}})
	}
	res, err := d.dbImport.Run(stop, req, open, logf)
	d.send(out, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_IMPORT, AtUnixNano: time.Now().UnixNano(), Eof: true,
	}}})
	switch {
	case errors.Is(err, dbimport.ErrCanceled):
		return canceledImport(res)
	case errors.Is(err, dbimport.ErrOutcomeUnknown):
		return &agentpb.CommandResult{Error: err.Error()}
	case err != nil:
		return fail(err, red)
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Import{Import: res}}
}

// canceledImport answers a stopped import whose client is confirmed gone (or never started).
func canceledImport(res *agentpb.ImportResult) *agentpb.CommandResult {
	if res == nil {
		res = &agentpb.ImportResult{}
	}
	res.Canceled = true
	return &agentpb.CommandResult{Error: dbimport.ErrCanceled.Error(), Result: &agentpb.CommandResult_Import{Import: res}}
}
