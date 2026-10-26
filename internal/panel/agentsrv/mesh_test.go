package agentsrv

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestHeartbeatMeshState(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	var changed atomic.Int32
	h.srv.SetHooks(Hooks{OnNodeChanged: func(string) { changed.Add(1) }})
	token, cmd, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	if len(cmd) > 10 && cmd[len(cmd)-10:] == " --ingress" {
		t.Fatalf("worker command has --ingress: %q", cmd)
	}
	e, _ := h.enroll(token)
	a, err := h.connect(e, &agentpb.Hello{BackendIp: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	waitFor(t, "connected", func() bool { return reg.Connected(e.id) })
	send := func(ip string, relayed bool) {
		_ = a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
			AtUnix: time.Now().Unix(), MeshIp: ip, MeshRelayed: relayed,
		}}})
	}
	send("", false) // not in the mesh: nothing changes
	send("100.64.0.9", true)
	waitFor(t, "mesh state stored", func() bool {
		n, _ := h.st.System().Node(ctx, e.id)
		return n.BackendIP == "100.64.0.9" && n.MeshRelayed
	})
	waitFor(t, "hook", func() bool { return changed.Load() == 1 })
	send("100.64.0.9", true)
	send("100.64.0.9", false)
	waitFor(t, "direct again", func() bool {
		n, _ := h.st.System().Node(ctx, e.id)
		return !n.MeshRelayed
	})
	waitFor(t, "hook", func() bool { return changed.Load() == 2 })
	time.Sleep(50 * time.Millisecond)
	if changed.Load() != 2 {
		t.Fatalf("hook ran %d times", changed.Load())
	}
}

func TestNodeWarnings(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, _ := h.enroll(token)
	a, err := h.connect(e, &agentpb.Hello{BackendIp: "127.0.0.1", Runsc: true, Isolation: false, IsolationError: "not root"})
	if err != nil {
		t.Fatal(err)
	}
	warnings := func() string {
		n, err := h.st.System().Node(ctx, e.id)
		if err != nil {
			return ""
		}
		return strings.Join(n.Warnings, "|")
	}
	waitFor(t, "isolation warning from Hello", func() bool {
		return strings.HasPrefix(warnings(), WarnNoIsolation+" Reason: not root")
	})
	// Isolation comes up and the mesh turns relayed: one warning replaces the other.
	_ = a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
		AtUnix: time.Now().Unix(), MeshIp: "100.64.0.9", MeshRelayed: true, Isolation: true,
	}}})
	waitFor(t, "relayed only", func() bool { return warnings() == WarnRelayed })
	if got := NodeWarnings(false, false, true, ""); len(got) != 1 || got[0] != WarnNoRunsc {
		t.Fatalf("warnings = %v", got)
	}
	if got := NodeWarnings(false, true, true, ""); got == nil || len(got) != 0 {
		t.Fatalf("warnings = %#v, want empty non-nil", got)
	}
}
