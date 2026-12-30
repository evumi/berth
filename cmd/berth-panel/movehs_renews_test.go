package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/panelmove"
)

// A certificate Berth renews needs nothing from the admin after a move.
func TestMoveWarningsCertificateRenewal(t *testing.T) {
	for _, renews := range []bool{true, false} {
		m := meshMove{mc: panelmove.MeshControl{URL: "https://mesh.example.com"}, container: "berth-headscale", renews: renews, lookup: func(string) meshAnswer { return meshAnswer{} }, prepared: true, carried: true}
		w := m.warnings()
		i := slices.IndexFunc(w, func(s string) bool { return strings.HasPrefix(s, "Not moved with Headscale:") })
		if i < 0 {
			t.Fatalf("no note in %q", w)
		}
		if tells := strings.Contains(w[i], "certificate"); tells == renews || !strings.Contains(w[i], "host firewall") {
			t.Errorf("renews=%v: %s", renews, w[i])
		}
	}
}
