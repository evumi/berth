package agentsrv

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The capability follows the Hello, and a report reaches the hook under the connection's node.
func TestAttackDetectionOverTheStream(t *testing.T) {
	type report struct{ node, data string }
	got := make(chan report, 1)
	h := newHarness(t, Config{})
	h.srv.SetHooks(Hooks{OnWAFDetections: func(n string, b []byte) { got <- report{n, string(b)} }})
	token, _, _, err := h.srv.CreateJoinToken(context.Background(), false, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, &agentpb.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connect", func() bool { return h.srv.Registry().Connected(e.id) })
	if h.srv.Registry().SupportsAttackDetection(e.id) {
		t.Fatal("an older agent counts as protected")
	}
	a.cancel()
	waitFor(t, "disconnect", func() bool { return !h.srv.Registry().Connected(e.id) })
	a, err = h.connect(e, &agentpb.Hello{AttackDetection: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.cancel()
	waitFor(t, "capability", func() bool { return h.srv.Registry().SupportsAttackDetection(e.id) })
	if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_WafDetectionsJson{WafDetectionsJson: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.node != e.id || r.data != "{}" {
			t.Fatalf("%+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the report never arrived")
	}
}
