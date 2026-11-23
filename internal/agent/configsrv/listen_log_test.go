package configsrv

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// A gateway address that does not exist yet (bridge not recreated after a reboot) is retried
// quietly and only warns once it has lasted bridgeGrace.
func TestListenBridgeNotUpLogsAtDebugFirst(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s := New(Config{Port: freePort(t), Log: log})
	t.Cleanup(s.Close)
	gw := netip.MustParseAddr("192.0.2.1") // TEST-NET-1, never assigned locally
	nets := []Net{{Name: "berth-x", Gateways: []netip.Addr{gw}}}

	if s.listen(nets) {
		t.Skip("192.0.2.1 is bindable here")
	}
	if strings.Contains(buf.String(), "WARN") {
		t.Fatalf("first EADDRNOTAVAIL warned: %s", buf.String())
	}
	if s.failed["berth-x"] == "" {
		t.Fatal("failure not recorded for Status")
	}

	s.mu.Lock()
	s.notReady[gw.String()] = time.Now().Add(-2 * bridgeGrace)
	s.mu.Unlock()
	s.listen(nets)
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("persistent failure did not warn: %q", buf.String())
	}
}
