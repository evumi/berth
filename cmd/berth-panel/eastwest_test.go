package main

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestPanelBackends(t *testing.T) {
	for _, tc := range []struct {
		addr, local, remote string
		port                int
	}{
		{"127.0.0.1:7000", "http://127.0.0.1:7000", "", 0}, // single node: unchanged
		{"100.64.0.1:7000", "http://100.64.0.1:7000", "http://100.64.0.1:7000", 0},
		{"0.0.0.0:7000", "http://127.0.0.1:7000", "", 7000},
		{":7000", "http://127.0.0.1:7000", "", 7000},
	} {
		l, r, p := panelBackends(tc.addr)
		if l != tc.local || r != tc.remote || p != tc.port {
			t.Errorf("%s: got %q %q %d", tc.addr, l, r, p)
		}
	}
}

func TestEdgePassthrough(t *testing.T) {
	e := edgeFlags{headscaleHost: "mesh.example.com", derpHost: "derp.example.com"}
	ps, err := e.passthrough("https://127.0.0.1:8085")
	if err != nil || len(ps) != 2 || ps[0].Backend != "127.0.0.1:8085" || ps[1].Host != "derp.example.com" {
		t.Fatalf("%v %v", ps, err)
	}
	if ps, _ := (&edgeFlags{derpHost: "derp.example.com"}).passthrough("https://hs.internal"); ps[0].Backend != "hs.internal:443" {
		t.Fatalf("default port: %v", ps)
	}
	if _, err := (&edgeFlags{derpHost: "derp.example.com"}).passthrough(""); err == nil {
		t.Fatal("no backend accepted")
	}
	if _, err := (&edgeFlags{derpHost: "bad host", headscaleBackend: "127.0.0.1:1"}).passthrough(""); err == nil {
		t.Fatal("bad hostname accepted")
	}
	if ps, err := (&edgeFlags{}).passthrough("https://x"); ps != nil || err != nil {
		t.Fatal("nothing configured must render nothing")
	}
}

func TestIsControlNode(t *testing.T) {
	if !isControlNode(core.Node{BackendIP: "127.0.0.1"}) {
		t.Fatal("single node is the control node")
	}
	if isControlNode(core.Node{BackendIP: "192.0.2.99"}) || isControlNode(core.Node{}) {
		t.Fatal("foreign address is not the control node")
	}
}
