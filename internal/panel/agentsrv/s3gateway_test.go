package agentsrv

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func gatewayReport(picks int64) *agentpb.S3GatewayStatus {
	return &agentpb.S3GatewayStatus{Envs: []*agentpb.S3GatewayEnv{{EnvId: "env_a", ActiveConns: 3,
		Members: []*agentpb.S3GatewayMember{{NodeId: "m1", Picks: picks, DialFailures: 2, ProbeEwmaMicros: 1500, Up: true}}}}}
}

// The latest report replaces the previous one (counters are cumulative from the agent's start), a
// heartbeat without one clears it, and a silent or disconnected node reports nothing.
func TestS3GatewayReportReplacesAndExpires(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	clock := time.Unix(1_800_000_000, 0)
	r.now = func() time.Time { return clock }
	c := &conn{nodeID: "n1", stream: &fakeConnStream{}, done: make(chan struct{}), cancel: func() {}}
	r.register(c)
	if _, ok := r.S3Gateway("n1"); ok {
		t.Fatal("a node with no heartbeat reports a gateway")
	}
	r.recordHeartbeat(c, &agentpb.Heartbeat{S3Gateway: gatewayReport(10)})
	n, ok := r.S3Gateway("n1")
	if !ok || n.ActiveConns() != 3 || len(n.Envs) != 1 || n.Envs[0].Members[0].Picks != 10 || n.Envs[0].Members[0].DialFailures != 2 || n.Envs[0].Members[0].ProbeMicros != 1500 {
		t.Fatalf("%+v %v", n, ok)
	}
	// The next report replaces, not adds.
	clock = clock.Add(10 * time.Second)
	r.recordHeartbeat(c, &agentpb.Heartbeat{S3Gateway: gatewayReport(12)})
	if n, _ := r.S3Gateway("n1"); n.Envs[0].Members[0].Picks != 12 {
		t.Fatalf("picks add up instead of being replaced: %+v", n)
	}
	// Quiet for too long: expired, though the connection is still registered.
	clock = clock.Add(heartbeatStale + time.Second)
	if _, ok := r.S3Gateway("n1"); ok || len(r.S3Gateways()) != 0 {
		t.Fatal("a node that stopped sending heartbeats keeps its counters")
	}
	// A heartbeat with no report (the gateway is off, an older agent) clears it.
	r.recordHeartbeat(c, &agentpb.Heartbeat{S3Gateway: gatewayReport(20)})
	r.recordHeartbeat(c, &agentpb.Heartbeat{})
	if _, ok := r.S3Gateway("n1"); ok {
		t.Fatal("an empty report keeps the previous counters")
	}
	// Disconnected: gone.
	r.recordHeartbeat(c, &agentpb.Heartbeat{S3Gateway: gatewayReport(30)})
	r.unregister(c)
	if _, ok := r.S3Gateway("n1"); ok {
		t.Fatal("a disconnected node reports a gateway")
	}
}

func TestEdgeHostsAddUpIngressNodes(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	for node, hosts := range map[string][]*agentpb.EdgeCacheHost{
		"n1": {{Host: "files.example.com", Hits: 90, Misses: 10, Bytes: 1000, Entries: 4, Storage: true}, {Host: "other.example.com", Hits: 1}},
		"n2": {{Host: "files.example.com", Hits: 10, Misses: 10, Bytes: 500, Entries: 2, Storage: true}},
	} {
		c := &conn{nodeID: node, stream: &fakeConnStream{}, done: make(chan struct{}), cancel: func() {}}
		r.register(c)
		r.recordHeartbeat(c, &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true, Cache: &agentpb.EdgeCacheStatus{Enabled: true, Hosts: hosts}}})
	}
	got := r.EdgeHosts([]string{"files.example.com", "absent.example.com"})
	if len(got) != 1 {
		t.Fatalf("only the asked hosts that someone reports: %+v", got)
	}
	if f := got["files.example.com"]; f.Hits != 100 || f.Misses != 20 || f.Bytes != 1500 || f.Entries != 6 || f.Nodes != 2 {
		t.Fatalf("%+v", f)
	}
}
