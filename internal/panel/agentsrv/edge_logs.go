package agentsrv

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

var ErrEdgeLogsUnsupported = errors.New("Edge logs require an upgraded agent")

func (r *Registry) NodeEdgeLogs(ctx context.Context, nodeID string) (core.EdgeLogSnapshot, error) {
	out := core.EdgeLogSnapshot{State: "offline", Entries: []core.EdgeLogEntry{}}
	r.mu.Lock()
	c := r.conns[nodeID]
	capable := c != nil && c.caps.EdgeLogs && c.caps.EdgeLogHistory
	r.mu.Unlock()
	if c == nil {
		return out, nil
	}
	if !capable {
		out.State = "unsupported"
		return out, nil
	}
	res, err := r.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_EdgeLogs{EdgeLogs: &agentpb.ReadEdgeLogs{DetailedBackendErrors: true}}})
	if errors.Is(err, ErrEdgeLogsUnsupported) {
		out.State = "unsupported"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	data := res.GetEdgeLogsJson()
	if !res.GetOk() || len(data) > 128<<10 || json.Unmarshal(data, &out) != nil || out.State != "ready" || len(out.Entries) > core.EdgeLogLimit {
		return core.EdgeLogSnapshot{}, errors.New("invalid Edge log snapshot")
	}
	for _, e := range out.Entries {
		if len(e.Message) > 512 || (e.Level != "DEBUG" && e.Level != "INFO" && e.Level != "WARN" && e.Level != "ERROR") {
			return core.EdgeLogSnapshot{}, errors.New("invalid Edge log entry")
		}
	}
	return out, nil
}

// EdgeLogState is connection capability, not Edge listener health.
func (r *Registry) EdgeLogState(nodeID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil {
		return "offline"
	}
	if !c.caps.EdgeLogs || !c.caps.EdgeLogHistory {
		return "unsupported"
	}
	return "ready"
}
