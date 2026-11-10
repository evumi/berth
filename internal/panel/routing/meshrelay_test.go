package routing

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// Headscale runs on the control node. A mesh name whose DNS points at another ingress node
// (after a panel move: the old panel's machine, until the record is changed) must still lead
// to it: that node passes the name on to the control node's ingress, by its public address.
func TestOtherIngressNodesPassTheMeshNamesToTheControlNode(t *testing.T) {
	ctx := context.Background()
	opts := Options{
		PanelBackend: "http://127.0.0.1:7000", RemotePanelPort: 7000,
		Passthrough: []Passthrough{{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"}, {Name: "derp", Host: "derp.example.com", Backend: "127.0.0.1:8085"}},
	}
	docs := func(ctl, old core.Node) (string, string) {
		t.Helper()
		st := memstore.New()
		for _, n := range []*core.Node{&ctl, &old} {
			if err := st.System().UpsertNode(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
		fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
		r := NewRefresher(st, fs, ingress{ctl, old}, kek{}, opts, nil)
		r.SetControl(func(n core.Node) bool { return n.ID == ctl.ID })
		if err := r.RefreshRoutes(ctx); err != nil {
			t.Fatal(err)
		}
		// The control node confirmed: the others are rendered again.
		if err := r.Converge(ctx); err != nil {
			t.Fatal(err)
		}
		return fs.last(ctl.ID), fs.last(old.ID)
	}
	// The panel (and Headscale) moved to n_new; n_old is an ordinary ingress node now.
	ctl := core.Node{ID: "n_new", Ingress: true, Worker: true, BackendIP: "100.64.0.2", PublicIP: "203.0.113.20"}
	old := core.Node{ID: "n_old", Ingress: true, Worker: true, BackendIP: "100.64.0.1", PublicIP: "203.0.113.10"}
	c, o := docs(ctl, old)
	for _, host := range []string{"mesh.example.com", "derp.example.com"} {
		if !strings.Contains(c, "HostSNI(`"+host+"`)") || !strings.Contains(o, "HostSNI(`"+host+"`)") {
			t.Fatalf("%s is not routed on both nodes:\ncontrol:\n%s\nother:\n%s", host, c, o)
		}
	}
	if !strings.Contains(c, "address: 127.0.0.1:8085") || strings.Contains(c, "203.0.113.20:443") {
		t.Fatalf("the control node passes the names to its own Headscale:\n%s", c)
	}
	if !strings.Contains(o, "address: 203.0.113.20:443") || strings.Contains(o, "127.0.0.1:8085") || !strings.Contains(o, "passthrough: true") {
		t.Fatalf("the other ingress node passes the names on to the control node's ingress, never to its own loopback:\n%s", o)
	}

	// Nothing to pass the names to: the control node has no ingress, or no public address.
	// The other node then has no route for them, as before, rather than one that leads nowhere.
	for name, c := range map[string]core.Node{
		"not an ingress node": {ID: "n_new", Worker: true, BackendIP: "100.64.0.2", PublicIP: "203.0.113.20"},
		"no public address":   {ID: "n_new", Ingress: true, Worker: true, BackendIP: "100.64.0.2"},
		"only a DNS name":     {ID: "n_new", Ingress: true, Worker: true, BackendIP: "100.64.0.2", PublicAddress: "new.example.com"},
	} {
		if _, o := docs(c, old); strings.Contains(o, "HostSNI") {
			t.Errorf("%s: the other node routes the mesh names:\n%s", name, o)
		}
	}
	// The admin's address override is used when the agent detected none.
	over := core.Node{ID: "n_new", Ingress: true, Worker: true, BackendIP: "100.64.0.2", PublicAddress: "2001:db8::20"}
	if _, o := docs(over, old); !strings.Contains(o, "address: '[2001:db8::20]:443'") && !strings.Contains(o, "address: \"[2001:db8::20]:443\"") && !strings.Contains(o, "address: [2001:db8::20]:443") {
		t.Fatalf("IPv6 control node:\n%s", o)
	}
}

// Right after a panel move the new control node's Traefik still holds the routes the old
// panel gave it as an ordinary ingress node: the mesh's names passed on to the old machine.
// If the old machine were told to pass them on to the new one before the new one has its
// own routes, a connection would go back and forth between the two without end. So no node
// passes the names on until the control node confirmed routes from this panel.
func TestMeshNamesAreNotPassedOnBeforeTheControlNodeServesThem(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	ctl := core.Node{ID: "n_new", Ingress: true, Worker: true, BackendIP: "100.64.0.2", PublicIP: "203.0.113.20"}
	old := core.Node{ID: "n_old", Ingress: true, Worker: true, BackendIP: "100.64.0.1", PublicIP: "203.0.113.10"}
	for _, n := range []*core.Node{&ctl, &old} {
		if err := st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ingress{ctl, old}, kek{}, Options{PanelBackend: "http://127.0.0.1:7000", RemotePanelPort: 7000,
		Passthrough: []Passthrough{{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"}}}, nil)
	r.retryBase, r.retryMax = time.Hour, time.Hour // this test pushes by hand
	r.SetControl(func(n core.Node) bool { return n.ID == "n_new" })
	relayed := func() bool { return strings.Contains(fs.last("n_old"), "203.0.113.20:443") }

	// The control node's agent accepts the routes, but its Traefik does not confirm them.
	fs.mu.Lock()
	fs.unconf["n_new"] = true
	fs.mu.Unlock()
	_ = r.RefreshRoutes(ctx)
	_ = r.Converge(ctx)
	if fs.last("n_old") == "" || relayed() || strings.Contains(fs.last("n_old"), "HostSNI") {
		t.Fatalf("the old machine passes the names on although the control node has not confirmed its routes:\n%s", fs.last("n_old"))
	}
	// Its push fails outright.
	fs.mu.Lock()
	fs.unconf["n_new"] = false
	fs.fail["n_new"] = "traefik is not running"
	fs.mu.Unlock()
	_ = r.RefreshRoutes(ctx)
	if relayed() {
		t.Fatalf("the old machine passes the names on although the control node's push failed:\n%s", fs.last("n_old"))
	}
	// It confirms: its own document ends the names at its Headscale, and only now the old
	// machine is told to pass them on. By itself: nothing else has to change.
	fs.mu.Lock()
	delete(fs.fail, "n_new")
	fs.mu.Unlock()
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, relayed)
	c := fs.last("n_new")
	if !strings.Contains(c, "address: 127.0.0.1:8085") || strings.Contains(c, ":443") && strings.Contains(c, "203.0.113.") {
		t.Fatalf("the control node must end the names at its own Headscale and never pass them on:\n%s", c)
	}
	// Every document the control node was ever sent ends the names locally.
	for _, m := range fs.pushes("n_new") {
		if y := string(m.TraefikYaml); strings.Contains(y, "203.0.113.10:443") || strings.Contains(y, "203.0.113.20:443") {
			t.Fatalf("the control node was told to pass the names on:\n%s", y)
		}
	}
}

// A mesh name whose DNS points at an ingress node other than the control node reaches
// Headscale only through that node's passed-on route. A panel that restarts (an upgrade, a
// crash) must not take the route away until the control node's agent is back and confirmed
// again: that the control node ends the names at its own Headscale was established by the
// panel before, on the same machine, and is remembered. Only a control node that never
// confirmed (the new machine after a panel move) has to confirm first.
func TestPanelRestartKeepsTheMeshNamesPassedOn(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	ctl := core.Node{ID: "n_ctl", Ingress: true, Worker: true, BackendIP: "100.64.0.2", PublicIP: "203.0.113.20"}
	other := core.Node{ID: "n_other", Ingress: true, Worker: true, BackendIP: "100.64.0.1", PublicIP: "203.0.113.10"}
	for _, n := range []*core.Node{&ctl, &other} {
		if err := st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	opts := Options{PanelBackend: "http://127.0.0.1:7000", RemotePanelPort: 7000,
		Passthrough: []Passthrough{{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"}}}
	newPanel := func(control string) (*Refresher, *fakeSender) {
		fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
		r := NewRefresher(st, fs, ingress{ctl, other}, kek{}, opts, nil)
		r.retryBase, r.retryMax = time.Hour, time.Hour
		r.SetControl(func(n core.Node) bool { return n.ID == control })
		return r, fs
	}
	// The panel runs, the control node confirmed, the other node passes the names on.
	r1, fs1 := newPanel("n_ctl")
	if err := r1.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(fs1.last("n_other"), "203.0.113.20:443") })

	// The panel restarts. The control node's agent is not back (or its Traefik does not
	// confirm): the other node is pushed routes all the same, and they still pass the names on.
	for _, how := range []string{"fails", "unconfirmed"} {
		r2, fs2 := newPanel("n_ctl")
		if how == "fails" {
			fs2.fail["n_ctl"] = "node is not connected"
		} else {
			fs2.unconf["n_ctl"] = true
		}
		_ = r2.RefreshRoutes(ctx)
		_ = r2.Converge(ctx)
		if doc := fs2.last("n_other"); !strings.Contains(doc, "HostSNI(`mesh.example.com`)") || !strings.Contains(doc, "203.0.113.20:443") {
			t.Fatalf("after a panel restart (control node %s) the other ingress node lost the mesh's names:\n%s", how, doc)
		}
	}

	// The panel moved to the other machine (the store came along in the snapshot): what was
	// remembered names the old control node, so the new one confirms first.
	r3, fs3 := newPanel("n_other")
	fs3.unconf["n_other"] = true
	_ = r3.RefreshRoutes(ctx)
	_ = r3.Converge(ctx)
	if doc := fs3.last("n_ctl"); strings.Contains(doc, "HostSNI") {
		t.Fatalf("after a move the old machine passes the names on before the new control node confirmed:\n%s", doc)
	}
	fs3.mu.Lock()
	fs3.unconf["n_other"] = false
	fs3.mu.Unlock()
	if err := r3.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(fs3.last("n_ctl"), "203.0.113.10:443") })
}
