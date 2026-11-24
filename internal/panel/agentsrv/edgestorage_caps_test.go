package agentsrv

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// Edge storage hosts are for the agents that said so in their Hello: never a version guess,
// and a reconnect to an older agent takes the capability back.
func TestEdgeStorageCapabilityFollowsTheHello(t *testing.T) {
	h := newHarness(t, Config{})
	token, _, _, err := h.srv.CreateJoinToken(context.Background(), false, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	if h.srv.Registry().Capabilities(e.id).EdgeStorage {
		t.Fatal("a node that never connected has the capability")
	}
	a, err := h.connect(e, &agentpb.Hello{EdgeStorage: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "capability", func() bool { return h.srv.Registry().Capabilities(e.id).EdgeStorage })
	a.cancel()
	waitFor(t, "disconnect", func() bool { return !h.srv.Registry().Connected(e.id) })
	if h.srv.Registry().Capabilities(e.id).EdgeStorage {
		t.Fatal("a disconnected node keeps the capability")
	}
	a, err = h.connect(e, &agentpb.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.cancel()
	waitFor(t, "reconnect", func() bool { return h.srv.Registry().Connected(e.id) })
	if h.srv.Registry().Capabilities(e.id).EdgeStorage {
		t.Fatal("an older agent inherited the capability")
	}
}
