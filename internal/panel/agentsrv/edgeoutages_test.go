package agentsrv

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestEdgeBackendOutages(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	since := time.Date(2026, 12, 20, 3, 24, 40, 0, time.UTC)
	hbs := map[string]*agentpb.Heartbeat{
		"us": {Edge: &agentpb.EdgeStatus{Running: true, BackendHealth: true, BackendOutages: []*agentpb.EdgeBackendOutage{
			{ServiceId: "svc_evumi", EnvironmentId: "env_prod", Host: "evumi.example.com", Backends: 1, SinceUnix: since.Unix(), NoBackendResponses: 24, Reason: "timeout"},
			{ServiceId: "svc_other", EnvironmentId: "env_prod", Host: "o.example.com", Backends: 2, SinceUnix: since.Unix(), UntilUnix: since.Add(50 * time.Second).Unix()},
			{Host: "no-service.example.com", SinceUnix: since.Unix()}, // not attributable: dropped
		}}},
		"sg":   {Edge: &agentpb.EdgeStatus{Running: true, BackendHealth: true}},
		"old":  {Edge: &agentpb.EdgeStatus{Running: true}},
		"gone": {Edge: &agentpb.EdgeStatus{BackendOutages: []*agentpb.EdgeBackendOutage{{ServiceId: "svc_x", SinceUnix: since.Unix()}}}},
	}
	conns := map[string]*conn{}
	for n, hb := range hbs {
		c := &conn{nodeID: n, stream: &fakeConnStream{}, done: make(chan struct{}), cancel: func() {}}
		conns[n] = c
		r.register(c)
		r.recordHeartbeat(c, hb)
	}
	r.unregister(conns["gone"]) // a disconnected node's last word is not kept
	got := r.EdgeBackendOutages()
	if len(got) != 2 {
		t.Fatalf("outages %+v", got)
	}
	// Who is reporting at all: not the older agent, not the node that left.
	if rep := r.EdgeBackendReporters(); len(rep) != 2 || !rep["us"] || !rep["sg"] {
		t.Fatalf("reporters %v", rep)
	}
	for _, o := range got {
		switch o.ServiceID {
		case "svc_evumi":
			if o.NodeID != "us" || !o.Since.Equal(since) || !o.Until.IsZero() || o.Responses != 24 || o.Reason != "timeout" || o.Backends != 1 {
				t.Errorf("ongoing %+v", o)
			}
		case "svc_other":
			if o.Until.Sub(o.Since) != 50*time.Second {
				t.Errorf("ended %+v", o)
			}
		default:
			t.Errorf("unexpected %+v", o)
		}
	}
}
