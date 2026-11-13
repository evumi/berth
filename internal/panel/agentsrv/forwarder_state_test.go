package agentsrv

import (
	"testing"

	"github.com/evumi/berth/internal/panel/eastwest"
)

// The registry is the eastwest node source in production; the orchestrator relies on its
// atomic forwarder read (2026-11-13: a dropped node's empty capabilities read as "no forwarder").
var _ eastwest.DBForwarderStateSource = (*Registry)(nil)

func TestDBForwarderStateTellsAwayFromUnsupported(t *testing.T) {
	r, conns, _ := newExecRegistry(t, "fwd", "old")
	conns["fwd"].caps.DBForwarder, conns["fwd"].caps.DBForwarderExternalTLS = true, true
	conns["old"].caps.DBForwarderOffReason = "started with --forwarder off"

	if c, f, x, why := r.DBForwarderState("fwd"); !c || !f || !x || why != "" {
		t.Fatalf("forwarding node: %v %v %v %q", c, f, x, why)
	}
	if c, f, _, why := r.DBForwarderState("old"); !c || f || why != "started with --forwarder off" {
		t.Fatalf("connected node without a forwarder: %v %v %q", c, f, why)
	}
	// Disconnected: not connected, so callers must not read the zero capabilities as a verdict.
	r.unregister(conns["fwd"])
	if c, f, _, _ := r.DBForwarderState("fwd"); c || f {
		t.Fatalf("away node: connected %v forwarder %v", c, f)
	}
	if r.SupportsDBForwarder("fwd") {
		t.Fatal("away node advertises a forwarder")
	}
}
