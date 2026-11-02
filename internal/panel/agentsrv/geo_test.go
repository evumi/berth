package agentsrv

import (
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestGeoReadinessBelongsToCurrentConnection(t *testing.T) {
	r := &Registry{conns: map[string]*conn{}, waiters: map[string][]chan struct{}{}}
	old := &conn{nodeID: "n", cancel: func() {}, caps: Capabilities{GeoRouting: true}}
	r.register(old)
	hb := &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true}, GeoStatusJson: []byte(`{"state":"ready"}`)}
	r.recordGeoStatus(old, hb)
	if _, ok := r.GeoStatus("n"); !ok {
		t.Fatal("ready state missing")
	}
	next := &conn{nodeID: "n", cancel: func() {}, caps: Capabilities{GeoRouting: true}}
	r.register(next)
	r.recordGeoStatus(old, hb)
	if _, ok := r.GeoStatus("n"); ok {
		t.Fatal("old connection restored stale readiness")
	}
	r.recordGeoStatus(next, hb)
	if _, ok := r.GeoStatus("n"); !ok {
		t.Fatal("new heartbeat not accepted")
	}
	hb.Edge.Running = false
	r.recordGeoStatus(next, hb)
	if _, ok := r.GeoStatus("n"); ok {
		t.Fatal("stopped edge reported ready")
	}
}
