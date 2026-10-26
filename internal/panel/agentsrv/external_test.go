package agentsrv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestExternalAllowlistState(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, _ := h.enroll(token)
	a, err := h.connect(e, &agentpb.Hello{BackendIp: "127.0.0.1", Runsc: true, Isolation: true, PublicIp: "198.51.100.20",
		ExternalAllowlist: false, ExternalAllowlistError: "not root", ExternalPorts: 1})
	if err != nil {
		t.Fatal(err)
	}
	type state struct {
		ok       bool
		why      string
		ports    int
		warnings string
		ip       string
	}
	node := func() state {
		n, err := h.st.System().Node(ctx, e.id)
		if err != nil {
			return state{}
		}
		return state{n.ExternalAllowlist, n.ExternalAllowlistError, n.ExternalPorts, strings.Join(n.Warnings, "|"), n.PublicIP}
	}
	waitFor(t, "external state from Hello", func() bool {
		s := node()
		return !s.ok && s.why == "not root" && s.ports == 1 && s.warnings == WarnNoExternal+" Reason: not root" && s.ip == "198.51.100.20"
	})
	// Enforced now: the warning goes.
	_ = a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
		AtUnix: time.Now().Unix(), Isolation: true, ExternalAllowlist: true, ExternalPorts: 1,
	}}})
	waitFor(t, "enforced", func() bool { s := node(); return s.ok && s.warnings == "" })
	if node().ip != "198.51.100.20" {
		t.Fatal("a heartbeat without a public IP must not clear it")
	}
	// The cloud gave the VM a new external IP: the heartbeat carries it; the admin's override
	// is never touched by the agent.
	if err := h.st.System().SetNodePublicAddress(ctx, e.id, "db.example.com"); err != nil {
		t.Fatal(err)
	}
	_ = a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
		AtUnix: time.Now().Unix(), Isolation: true, ExternalAllowlist: true, ExternalPorts: 1, PublicIp: "203.0.113.10",
	}}})
	waitFor(t, "public IP from heartbeat", func() bool { return node().ip == "203.0.113.10" })
	if n, _ := h.st.System().Node(ctx, e.id); n.PublicAddress != "db.example.com" {
		t.Fatalf("override lost: %q", n.PublicAddress)
	}
	// Not enforced but nothing published: nothing to warn about.
	if got := ExternalWarnings(false, "not root", 0); len(got) != 0 {
		t.Fatalf("warnings = %v", got)
	}
}
