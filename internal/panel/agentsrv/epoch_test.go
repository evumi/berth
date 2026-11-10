package agentsrv

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
)

func recvAck(t *testing.T, a *fakeAgent) *agentpb.HelloAck {
	t.Helper()
	for {
		m, err := a.stream.Recv()
		if err != nil {
			t.Fatalf("stream ended before HelloAck: %v", err)
		}
		if ack := m.GetHelloAck(); ack != nil {
			return ack
		}
	}
}

// Two panels restored from the same data share a CA, so nodes trust both. A node that followed
// the newer one proves it to the older, which refuses it before saving or sending anything and
// reports that it was replaced. A node cannot make that claim up.
func TestPanelEpochFencesTheReplacedPanel(t *testing.T) {
	var superseded atomic.Uint64
	h := newHarness(t, Config{Epoch: 3, OnSuperseded: func(newer uint64) { superseded.Store(newer) }})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	hello := func(pe *agentpb.PanelEpoch) *agentpb.Hello {
		return &agentpb.Hello{NodeId: e.id, Version: "test", PanelEpoch: pe}
	}

	// A node that has seen no epoch, an older one or this one is adopted and told the epoch.
	older, _ := h.srv.CA().SignEpoch(2)
	same, _ := h.srv.CA().SignEpoch(3)
	for name, pe := range map[string]*agentpb.PanelEpoch{"none": nil, "older": older, "same": same} {
		a, err := h.connect(e, hello(pe))
		if err != nil {
			t.Fatal(err)
		}
		ack := recvAck(t, a)
		if ack.GetPanelEpoch().GetEpoch() != 3 || !VerifyEpoch(h.srv.CA().Cert(), ack.GetPanelEpoch()) {
			t.Fatalf("%s: ack epoch %+v", name, ack.GetPanelEpoch())
		}
		a.cancel()
		waitFor(t, name+" offline", func() bool { return !h.srv.Registry().Connected(e.id) })
	}

	// A higher epoch without the CA's proof is a node's claim, not a panel's: ignored.
	forged := &agentpb.PanelEpoch{Epoch: 9, Signature: []byte("not a signature")}
	wrong, _ := h.srv.CA().SignEpoch(8)
	wrong.Epoch = 9 // a real proof, for another epoch
	for name, pe := range map[string]*agentpb.PanelEpoch{"forged": forged, "reused proof": wrong, "unsigned": {Epoch: 9}} {
		a, err := h.connect(e, hello(pe))
		if err != nil {
			t.Fatal(err)
		}
		recvAck(t, a)
		a.cancel()
		waitFor(t, name+" offline", func() bool { return !h.srv.Registry().Connected(e.id) })
	}
	if superseded.Load() != 0 {
		t.Fatalf("an unproven epoch retired the panel (%d)", superseded.Load())
	}

	// The proof of a newer panel: refused before the node is saved, and the panel is told.
	before, _ := h.st.System().Node(ctx, e.id)
	newer, _ := h.srv.CA().SignEpoch(4)
	h2 := hello(newer)
	h2.Version = "must-not-be-saved"
	a, err := h.connect(e, h2)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.await(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a node of a newer panel: %v", err)
	}
	waitFor(t, "superseded", func() bool { return superseded.Load() == 4 })
	after, _ := h.st.System().Node(ctx, e.id)
	if h.srv.Registry().Connected(e.id) || after.Version != before.Version {
		t.Fatalf("the replaced panel adopted the node: version %q", after.Version)
	}
	// From then on it adopts no node at all, whatever the node has seen.
	a, err = h.connect(e, hello(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.await(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("after being replaced: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if superseded.Load() != 4 {
		t.Fatal("OnSuperseded ran more than once")
	}
}

// A panel without an epoch (before epochs, or tests) behaves as before.
func TestNoPanelEpochConfigured(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "usr_admin")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	seen, _ := h.srv.CA().SignEpoch(5)
	a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "test", PanelEpoch: seen})
	if err != nil {
		t.Fatal(err)
	}
	if ack := recvAck(t, a); ack.GetPanelEpoch() != nil {
		t.Fatalf("ack epoch %+v", ack.GetPanelEpoch())
	}
	a.cancel()
}
