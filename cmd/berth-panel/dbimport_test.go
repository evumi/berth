package main

import (
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"testing"
)

// Behind cloud NAT the public IP is on no interface; import URLs naming it must still count
// as the panel itself.
func TestImportConfigKnowsThePublicIP(t *testing.T) {
	cfg := importConfig(importFlags{}, t.TempDir(), "203.0.113.50", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if cfg.LocalAddrs == nil || !slices.Contains(cfg.LocalAddrs(), netip.MustParseAddr("203.0.113.50")) {
		t.Fatal("the public IP is not one of the panel's own addresses")
	}
}
