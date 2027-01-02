package agentsrv

import (
	"log/slog"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// A block list is in effect only with the routes: what counts is the last version sent, confirmed
// on this connection.
func TestRoutesConfirmed(t *testing.T) {
	r := newRegistry(nil, slog.New(slog.DiscardHandler), 0)
	c := &conn{nodeID: "n1", cancel: func() {}}
	r.register(c)
	want := func(version string, current bool) {
		t.Helper()
		if v, ok := r.RoutesConfirmed("n1"); v != version || ok != current {
			t.Fatalf("%q %v, want %q %v", v, ok, version, current)
		}
	}
	answer := func(sent, got string, confirmed bool) {
		r.noteRoutes(c, &agentpb.ApplyRoutes{Version: sent}, &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: got, Confirmed: confirmed}}})
	}
	want("", false)
	r.noteRoutes(c, &agentpb.ApplyRoutes{Version: "1"}, nil)
	want("", false)
	answer("1", "1", true)
	want("1", true)
	r.noteRoutes(c, &agentpb.ApplyRoutes{Version: "2"}, nil)
	want("1", false)
	answer("2", "2", false) // written, and the ingress does not serve it yet
	want("1", false)
	answer("2", "2", true)
	want("2", true)
	r.noteRoutes(c, nil, &agentpb.CommandResult{Ok: true}) // some other command
	want("2", true)
	r.register(&conn{nodeID: "n1", cancel: func() {}})
	want("", false)
}
