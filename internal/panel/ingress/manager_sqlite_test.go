package ingress

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/moe"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/waf"
)

// sqliteFixture mirrors fixture (memstore), but backs the manager with a real sqlite database:
// SetNodeIngressPhase's CAS is hand-written SQL (ingress.go), so a memstore-only test suite
// could pass while the real CAS statement (the WHERE clause, the ingress-reset CASE) has a bug
// memstore's plain Go guard does not share.
func sqliteFixture(t *testing.T) (*Manager, *sqlite.DB, *fakeAgents) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "berth.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	owner := &core.User{Email: "owner@example.com", Name: "owner", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "o1", Slug: "harbor"}, owner.ID, &core.OrgKey{WrappedDEK: []byte("wrapped-o1"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "worker", Worker: true, Builder: true, PublicIP: "203.0.113.10", Version: "v0.0.64"}); err != nil {
		t.Fatal(err)
	}
	a := &fakeAgents{supported: true, hb: &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true}}}
	w := waf.New(waf.Config{Store: db, Agents: a})
	j := moe.New(moe.Config{Store: db, Agents: a})
	g := georouting.New(georouting.Config{Store: db, Agents: a})
	m := New(Config{Store: db, Agents: a, WAF: w, Moe: j, Geo: g, PanelHosts: func() []string { return []string{"panel.example.com"} }, ProbeHost: func() string { return "panel.example.com" }, BaseDomain: "preview.example.com", MeshSync: func(context.Context) error { a.commands = append(a.commands, "mesh"); return nil }, RefreshNode: func(context.Context, string) error { a.commands = append(a.commands, "routes"); return nil }})
	m.verify = func(_ context.Context, n core.Node) error {
		if n.Ingress || n.IngressPhase != "verifying" {
			t.Fatal("activated before public verification")
		}
		a.commands = append(a.commands, "probe")
		return nil
	}
	return m, db, a
}

// TestSqliteSetNodeIngressPhaseCAS drives the manager's full promotion and rollback-from-
// activating paths against a real sqlite store, checking the same ingress-flag invariants the
// memstore tests check: CAS rejects a stale expected phase, only "ready" sets the ingress
// flag (after the Agent acknowledged the commit), "activating" does not, and rolling back out
// of "activating" (a commit that never arrived) leaves it unset and clears backend results.
func TestSqliteSetNodeIngressPhaseCAS(t *testing.T) {
	m, db, a := sqliteFixture(t)
	ctx := context.Background()
	if err := m.Start(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	// A stale expected phase is rejected, not silently applied.
	if err := db.System().SetNodeIngressPhase(ctx, "worker", "routes", "opening", ""); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CAS accepted a stale expected phase: %v", err)
	}
	if err := m.promote(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	n, err := db.System().Node(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if !n.Ingress || n.IngressPhase != "ready" {
		t.Fatalf("promotion did not commit through sqlite: %+v", n)
	}

	// Resume a second node stuck in "activating" (a lost commit ACK) and force a rollback: the
	// CAS must reset the ingress flag it set early, not just move the phase.
	if err := db.System().UpsertNode(ctx, &core.Node{ID: "stuck", Worker: true, PublicIP: "203.0.113.11", Version: "v0.0.64"}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().SetNodeIngressPhase(ctx, "stuck", "", "preparing", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.System().SetNodeIngressPhase(ctx, "stuck", "preparing", "activating", ""); err != nil {
		t.Fatal(err)
	}
	stuck, err := db.System().Node(ctx, "stuck")
	if err != nil {
		t.Fatal(err)
	}
	if stuck.Ingress {
		t.Fatal("activating set the admin-owned ingress flag before the commit was acknowledged")
	}
	if err := db.System().SetNodeIngressBackends(ctx, "stuck", []core.IngressHostname{{Host: "app.example.com", State: core.IngressServed}}); err != nil {
		t.Fatal(err)
	}
	if err := m.rollback(ctx, "stuck", "commit never acknowledged"); err != nil {
		t.Fatal(err)
	}
	stuck, err = db.System().Node(ctx, "stuck")
	if err != nil {
		t.Fatal(err)
	}
	if stuck.Ingress || stuck.IngressPhase != "failed" || len(stuck.IngressBackends) != 0 {
		t.Fatalf("rollback from activating left the node half admitted: %+v", stuck)
	}
	// A ready node is an ingress member and never changes phase through the CAS again.
	if err := db.System().SetNodeIngressPhase(ctx, "worker", "ready", "preparing", ""); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CAS accepted a phase change on a committed ingress: %v", err)
	}
	if a.commands[len(a.commands)-1] != "reset" {
		t.Fatal("rollback did not reset the agent side")
	}
}
