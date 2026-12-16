package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/evumi/berth/internal/agent/edgelog"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestEdgeLogsCommand(t *testing.T) {
	cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_EdgeLogs{EdgeLogs: &agentpb.ReadEdgeLogs{}}}
	d := &dispatcher{}
	if d.run(context.Background(), "read", cmd).GetOk() {
		t.Fatal("worker exposed logs")
	}
	d.edgeLogs = edgelog.New()
	logger := slog.New(d.edgeLogs.Handler(slog.NewTextHandler(io.Discard, nil)))
	logger.Error("edge: backend error", "err", "private-value")
	logger.Warn("edge: backend error (upstream closed connection)", "err", "EOF")

	// Legacy panel (DetailedBackendErrors=false) receives normalized legacy messages so
	// rolling upgrades or panel rollbacks never fail snapshot allowlist validation.
	res := d.run(context.Background(), "read-legacy", cmd)
	var out core.EdgeLogSnapshot
	if !res.GetOk() || json.Unmarshal(res.GetEdgeLogsJson(), &out) != nil || len(out.Entries) != 2 {
		t.Fatalf("bad legacy snapshot: %v", res)
	}
	if out.Entries[0].Message != "edge: backend error" || out.Entries[1].Message != "edge: backend error" {
		t.Fatalf("legacy snapshot did not normalize classified message: %+v", out.Entries)
	}

	// Upgraded panel (DetailedBackendErrors=true) receives the classified messages intact.
	cmdDetailed := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_EdgeLogs{EdgeLogs: &agentpb.ReadEdgeLogs{DetailedBackendErrors: true}}}
	resDetailed := d.run(context.Background(), "read-detailed", cmdDetailed)
	var outDetailed core.EdgeLogSnapshot
	if !resDetailed.GetOk() || json.Unmarshal(resDetailed.GetEdgeLogsJson(), &outDetailed) != nil || len(outDetailed.Entries) != 2 {
		t.Fatalf("bad detailed snapshot: %v", resDetailed)
	}
	if outDetailed.Entries[1].Message != "edge: backend error (upstream closed connection)" {
		t.Fatalf("detailed snapshot lost classified message: %+v", outDetailed.Entries)
	}
}
