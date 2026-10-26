package agentsrv

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/panelurl"
)

// Join commands follow the effective panel URL for /install.sh, never the gRPC address the
// agents dial; a value that is not shell-safe falls back to the startup URL.
func TestInstallCommandFollowsPanelURL(t *testing.T) {
	pu := panelurl.New(panelurl.State{Local: "http://203.0.113.7:7000"})
	h := newHarness(t, Config{PanelURL: "http://203.0.113.7:7000", PanelURLFunc: pu.URL})
	cmd := h.srv.InstallCommand("bjt_x", false)
	if !strings.HasPrefix(cmd, "curl -fsSL http://203.0.113.7:7000/install.sh ") {
		t.Fatalf("before: %s", cmd)
	}
	pu.Set(panelurl.State{Local: "http://203.0.113.7:7000", Active: "berth.example.com"})
	cmd = h.srv.InstallCommand("bjt_x", true)
	if !strings.HasPrefix(cmd, "curl -fsSL https://berth.example.com/install.sh ") || !strings.Contains(cmd, "--panel "+h.addr+" ") {
		t.Fatalf("after switch: %s", cmd)
	}
	h2 := newHarness(t, Config{PanelURL: "https://panel.example.com", PanelURLFunc: func() string { return "https://x.example.com/$(id)" }})
	if cmd := h2.srv.InstallCommand("bjt_x", false); !strings.HasPrefix(cmd, "curl -fsSL https://panel.example.com/install.sh ") {
		t.Fatalf("unsafe value used: %s", cmd)
	}
}
