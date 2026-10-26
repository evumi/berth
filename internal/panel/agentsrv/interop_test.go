package agentsrv

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/evumi/berth/internal/agent"
	"github.com/evumi/berth/internal/agentpb"
)

// TestRealAgentEnrollment enrolls with the agent's own Enroll (fingerprint pinning, CSR, CA
// check) and then opens the mTLS stream with the identity it saved.
func TestRealAgentEnrollment(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, true, "u")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := agent.Enroll(ctx, h.addr, token, "sha256:"+h.srv.Fingerprint(), dir, "box-9"); err != nil {
		t.Fatal(err)
	}
	if err := agent.Enroll(ctx, h.addr, token, h.srv.Fingerprint(), t.TempDir(), "box-9"); err == nil {
		t.Fatal("token reused by the real agent")
	}
	other, _ := LoadOrCreateCA(t.TempDir())
	if err := agent.Enroll(ctx, h.addr, "x", other.Fingerprint(), t.TempDir(), "box-9"); err == nil {
		t.Fatal("agent accepted a panel with another CA fingerprint")
	}
	id, err := agent.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(id.CertPEM), []byte(id.KeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(&enrolled{id: id.NodeID, cert: cert}, &agentpb.Hello{NodeId: id.NodeID, Ingress: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.cancel()
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(id.NodeID) })
	if !id.Ingress {
		t.Fatal("ingress flag lost")
	}
}
