package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestRenderSandboxDataRoutes(t *testing.T) {
	now := time.Now().UTC()
	cert := core.Certificate{
		ID:       "cert_wild",
		Domains:  []string{"*.example.com"},
		CertPEM:  []byte("CERT"),
		NotAfter: now.Add(30 * 24 * time.Hour),
	}
	in := Input{
		Now:               now,
		Certs:             []core.Certificate{cert},
		SandboxDataDomain: "sbx.example.com",
		SandboxDataNodes: []SandboxDataNode{
			{NodeID: "node_b", BackendAddr: "100.64.0.2:41234"},
			{NodeID: "node_a", BackendAddr: "127.0.0.1:41233"},
			{NodeID: "bad/node", BackendAddr: "100.64.0.3:41235"},
		},
	}

	// Single-node / empty NodeID renders both valid nodes and skips invalid node segment.
	r, err := Render(in, Options{PanelHost: "berth.example.com"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	y := string(r.YAML)
	if !strings.Contains(y, "Host(`sbx.example.com`) && PathPrefix(`/v1/n/node_a/`)") {
		t.Fatalf("missing node_a sandbox data route:\n%s", y)
	}
	if !strings.Contains(y, "Host(`sbx.example.com`) && PathPrefix(`/v1/n/node_b/`)") {
		t.Fatalf("missing node_b sandbox data route:\n%s", y)
	}
	if strings.Contains(y, "bad/node") {
		t.Fatalf("invalid node id should be ignored:\n%s", y)
	}
	if len(r.Certs) != 1 || r.Certs[0].ID != "cert_wild" {
		t.Fatalf("expected wildcard cert selected for sbx.example.com, got %+v", r.Certs)
	}

	// Remote ingress node_c must NOT receive node_a's loopback backend, only node_b's mesh IP.
	rRemote, err := Render(in, Options{PanelHost: "berth.example.com", NodeID: "node_c"})
	if err != nil {
		t.Fatalf("Render remote: %v", err)
	}
	yr := string(rRemote.YAML)
	if strings.Contains(yr, "127.0.0.1:41233") {
		t.Fatalf("remote ingress must not receive loopback sandbox data backend:\n%s", yr)
	}
	if !strings.Contains(yr, "100.64.0.2:41234") {
		t.Fatalf("remote ingress should receive mesh sandbox data backend:\n%s", yr)
	}
}
