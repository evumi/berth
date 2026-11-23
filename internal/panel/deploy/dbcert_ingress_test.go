package deploy

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeReadiness map[string][]string

func (f fakeReadiness) ReadyNodes(serviceID string) []string { return f[serviceID] }

// Multi-ingress DNS (§14): the host's single A record points at the first ingress node confirmed
// serving, in the owner's order; with none ready (or the mode off, or no readiness source) it is
// the database's own node, as before. A failed or unconfirmed ingress never produces a record.
func TestDBRecordsWantedMultiIngress(t *testing.T) {
	e := newTestEnv(t, 3)
	defer e.stop()
	ctx := context.Background()
	svc, _ := platformProxySetup(t, e, "org11", "kappa", "svc_pg11", "mydb11", "postgres")
	setNodeIPs(t, e, map[string]string{"node1": "203.0.113.41", "node2": "203.0.113.42", "node3": "203.0.113.43"})
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))
	const host = "kappa-mydb11.db.example.com"
	wantIP := func(want string) {
		t.Helper()
		got, err := e.o.DBRecordsWanted(ctx)
		if err != nil || got[host] != want {
			t.Fatalf("record = %q (%v), want %q", got[host], err, want)
		}
	}
	setMode := func(on bool) {
		t.Helper()
		a, err := e.st.Org("org11").ExternalAccess(ctx, svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		a.MultiIngress = on
		if err := e.st.Org("org11").SetExternalAccess(ctx, &store.ExternalAccess{OrgID: "org11", ServiceID: svc.ID, Enabled: a.Enabled, TLS: a.TLS,
			TLSIssuer: a.TLSIssuer, NodeID: a.NodeID, Port: a.Port, MultiIngress: on}); err != nil {
			t.Fatal(err)
		}
	}
	ready := fakeReadiness{}
	e.o.SetIngressReadiness(ready)

	wantIP("203.0.113.41") // mode off: the database's node (node1)
	setMode(true)
	wantIP("203.0.113.41") // on, nothing confirmed: still the database's node, never an unconfirmed ingress
	ready[svc.ID] = []string{"node3", "node2"}
	wantIP("203.0.113.43") // the owner's first confirmed ingress
	ready[svc.ID] = []string{"node2"}
	wantIP("203.0.113.42") // follows readiness: node3 dropped out
	ready[svc.ID] = nil
	wantIP("203.0.113.41") // all ingress failed: back to the database's node
	// A hostname public address is not an IP: skipped, the next ready node is used.
	ready[svc.ID] = []string{"node3", "node2"}
	if err := e.st.System().SetNodePublicAddress(ctx, "node3", "ingress3.example.net"); err != nil {
		t.Fatal(err)
	}
	wantIP("203.0.113.42")
	// The mode off again: readiness is ignored.
	setMode(false)
	wantIP("203.0.113.41")
	// No readiness source: ingress nodes are never published.
	setMode(true)
	e.o.SetIngressReadiness(nil)
	wantIP("203.0.113.41")
}
