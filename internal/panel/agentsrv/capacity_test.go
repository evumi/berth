package agentsrv

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestHardwareReportSurvivesHeartbeatAndUnknownReconnect(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, &agentpb.Hello{CpuMilli: 2000, MemoryMb: 3481})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hardware report", func() bool {
		n, _ := h.st.System().Node(ctx, e.id)
		return n.CPUMilli == 2000 && n.MemoryMB == 3481 && !n.CapacityReportedAt.IsZero()
	})
	before, _ := h.st.System().Node(ctx, e.id)
	if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{MemoryUsedMb: 123}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "heartbeat", func() bool { used, ok := h.srv.Registry().MemoryUsedMB(e.id); return ok && used == 123 })
	a.cancel()
	waitFor(t, "disconnect", func() bool { return !h.srv.Registry().Connected(e.id) })
	a, err = h.connect(e, &agentpb.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.cancel()
	waitFor(t, "reconnect", func() bool { return h.srv.Registry().Connected(e.id) })
	after, _ := h.st.System().Node(ctx, e.id)
	if after.CPUMilli != 2000 || after.MemoryMB != 3481 || !after.CapacityReportedAt.Equal(before.CapacityReportedAt) {
		t.Fatalf("last successful report overwritten: before=%+v after=%+v", before, after)
	}
}
