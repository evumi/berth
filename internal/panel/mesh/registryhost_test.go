package mesh

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// With Headscale down at panel start no Sync has run, yet the registry address derives from
// RegistryHost: the host's own tailnet address stands in until a Sync is authoritative.
func TestRegistryHostFallsBackToHostTailnetAddress(t *testing.T) {
	for _, tc := range []struct {
		name  string
		local string
		want  string
	}{
		{"host has a tailnet address", "100.64.0.1", "100.64.0.1"},
		{"host has none", "192.0.2.7", ""},
		{"nothing reported", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := newFakeHeadscale(t)
			srv.Close() // Headscale is down
			local := tc.local
			m := newTestManager(t, srv.URL, memstore.New(), &fakeAgents{}, &local)
			if err := m.Sync(context.Background()); err == nil {
				t.Fatal("Sync succeeded against a closed Headscale")
			}
			if got := m.RegistryHost(); got != tc.want {
				t.Fatalf("RegistryHost = %q, want %q", got, tc.want)
			}
		})
	}
}

// Once a Sync has run, Headscale decides: a host that is not one of its nodes is not the
// control node, whatever address it carries.
func TestRegistryHostAfterSyncIgnoresFallback(t *testing.T) {
	_, srv := newFakeHeadscale(t)
	local := "100.64.0.9"
	m := newTestManager(t, srv.URL, memstore.New(), &fakeAgents{}, &local)
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := m.RegistryHost(); got != "" {
		t.Fatalf("RegistryHost = %q after a Sync that did not find the host", got)
	}
}
