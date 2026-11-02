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
	slog.New(d.edgeLogs.Handler(slog.NewTextHandler(io.Discard, nil))).Error("edge: backend error", "err", "private-value")
	res := d.run(context.Background(), "read", cmd)
	var out core.EdgeLogSnapshot
	if !res.GetOk() || json.Unmarshal(res.GetEdgeLogsJson(), &out) != nil || len(out.Entries) != 1 || out.Entries[0].Message != "edge: backend error" {
		t.Fatalf("bad snapshot: %v", res)
	}
}
