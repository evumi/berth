package agent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// detectionInterval is how often waiting reports are looked at; a new ban goes up at once.
const detectionInterval = 10 * time.Second

// detectionSource is the part of *edge.Server the loop needs.
type detectionSource interface {
	DetectionsReady() <-chan struct{}
	DetectionReport() *core.WAFDetectionReport
	ReturnDetectionReport(*core.WAFDetectionReport)
}

// detectionLoop sends the edge's attack detections for as long as a control session lasts. What
// cannot be sent stays with the edge, which keeps enforcing its bans without the panel.
func (a *agent) detectionLoop(ctx context.Context) {
	if a.edge == nil {
		return
	}
	runDetections(ctx, func() detectionSource {
		if srv := a.edge.server(); srv != nil {
			return srv
		}
		return nil // not a typed nil
	}, a.send, detectionInterval)
}

func runDetections(ctx context.Context, source func() detectionSource, send func(context.Context, *agentpb.AgentMessage) bool, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		src := source() // nil until the edge has its port
		var ready <-chan struct{}
		if src != nil {
			ready = src.DetectionsReady()
			if r := src.DetectionReport(); r != nil {
				b, err := json.Marshal(r)
				if err != nil || !send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_WafDetectionsJson{WafDetectionsJson: b}}) {
					src.ReturnDetectionReport(r)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-ready:
		}
	}
}

// banApplier is the edge's side of SetWAFBans.
type banApplier interface {
	ApplyBans(*agentpb.SetWAFBans) (*agentpb.WAFBansResult, error)
}

// appEventApplier is the edge's side of waf_app_events_json.
type appEventApplier interface {
	ApplyAppEvents([]byte) error
}

var (
	_ appEventApplier = (*edge.Server)(nil)
	_ detectionSource = (*edge.Server)(nil)
	_ banApplier      = (*edge.Server)(nil)
)
