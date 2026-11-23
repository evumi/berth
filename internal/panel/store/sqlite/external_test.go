package sqlite

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestExternalAccessStore(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	newDB := func(name string) *core.Service {
		s := &core.Service{ProjectID: g.project.ID, Slug: name, Name: name, Stateful: true,
			Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
		s.Defaults()
		must(t, os.CreateService(ctx, s))
		return s
	}
	d1, d2, d3 := newDB("pg1"), newDB("pg2"), newDB("pg3")

	if _, err := os.ExternalAccess(ctx, d1.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unset: %v", err)
	}
	a1 := &store.ExternalAccess{ServiceID: d1.ID, Enabled: true, Port: 20001, AllowCIDRs: []string{"10.0.0.0/8", "2001:db8::/32"}, NodeID: "n1", UpdatedBy: "u"}
	must(t, os.SetExternalAccess(ctx, a1))
	got, err := os.ExternalAccess(ctx, d1.ID)
	must(t, err)
	if !got.Enabled || got.Port != 20001 || got.NodeID != "n1" || !reflect.DeepEqual(got.AllowCIDRs, a1.AllowCIDRs) || got.OrgID != g.org.ID {
		t.Fatalf("round trip: %+v", got)
	}

	// Unique per node among enabled rows.
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: "n1"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("same node and port: %v", err)
	}
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: "n2"}))  // other node
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d3.ID, Enabled: false, Port: 20001, NodeID: "n1"})) // disabled holds nothing
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d3.ID, Enabled: true, Port: 20005}))                // not placed
	// Unplaced rows reserve nothing, so two may name the same port.
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: g.service.ID, Enabled: true, Port: 20005}))

	sys := db.System()
	for _, c := range []struct {
		node, except string
		want         []int
	}{
		{"n1", "", []int{20001}},    // only n1's row: the unplaced one reserves nothing
		{"n1", d1.ID, nil},          // except itself
		{"", "", nil},               // not placed: nothing to collide with
		{"n3", "", nil},             // nothing on n3
		{"n2", d2.ID, nil},          // n2's own row excluded
		{"n2", "", []int{20001}},    // d2 on n2
		{"n1", d3.ID, []int{20001}}, // the unplaced row is no reservation anywhere
	} {
		got, err := sys.ExternalPortsInUse(ctx, c.node, c.except)
		must(t, err)
		if !reflect.DeepEqual(got, c.want) && !(len(got) == 0 && len(c.want) == 0) {
			t.Errorf("ExternalPortsInUse(%q, %q) = %v, want %v", c.node, c.except, got, c.want)
		}
	}

	// A live instance of d1 publishes 20001 on n1: disabling the setting keeps the port
	// reserved there (closing) until the instance is no longer live.
	dep := &core.Deployment{ServiceID: d1.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: "n1", State: core.InstanceHealthy}
	must(t, os.CreateInstance(ctx, inst))
	must(t, os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: inst.ID, NodeID: "n1", Port: 20001, ContainerPort: 5432}))
	if err := os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: "ins_missing", NodeID: "n1", Port: 20001, ContainerPort: 5432}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("hold of a missing instance: %v", err)
	}
	a1.Enabled = false
	must(t, os.SetExternalAccess(ctx, a1))
	if got, _ := sys.ExternalPortsInUse(ctx, "n1", d2.ID); !reflect.DeepEqual(got, []int{20001}) {
		t.Fatalf("closing port not reserved: %v", got)
	}
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: "n1"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("closing port taken by another database: %v", err)
	}
	hs, err := os.ExternalHolds(ctx, d1.ID)
	must(t, err)
	if len(hs) != 1 || hs[0].InstanceID != inst.ID || hs[0].ServiceID != d1.ID || hs[0].Port != 20001 || hs[0].ContainerPort != 5432 {
		t.Fatalf("holds %+v", hs)
	}
	// The instance is replaced: the port is free.
	inst.State = core.InstanceStopped
	must(t, os.UpdateInstance(ctx, inst))
	if hs, _ := os.ExternalHolds(ctx, d1.ID); len(hs) != 0 {
		t.Fatalf("holds of a stopped instance %+v", hs)
	}
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: "n1"}))
	if got, _ := os.ExternalAccess(ctx, d1.ID); got.Port != 20001 || got.Enabled {
		t.Fatalf("disabled row: %+v", got)
	}

	// Deleting a node unpins its rows (no node row exists for n1 here, so make one).
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "n1", Name: "n1", Status: core.NodeOnline}))
	must(t, sys.DeleteNode(ctx, "n1"))
	if got, _ := os.ExternalAccess(ctx, d2.ID); got.NodeID != "" || !got.Enabled {
		t.Fatalf("after DeleteNode: %+v", got)
	}

	// The row goes with its service.
	must(t, os.DeleteService(ctx, d2.ID))
	if _, err := os.ExternalAccess(ctx, d2.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: "svc_missing", Enabled: true, Port: 1}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing service: %v", err)
	}
}

// Migration 0016 marks the database services that exist before it (what they are today) and
// unpins rows of nodes that are gone; the store sets the marker on insert and never updates it.
func TestCreatedDatabaseKindBackfill(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	pg := &core.Service{ProjectID: g.project.ID, Slug: "pg", Name: "pg", Stateful: true, Port: 5432,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
	pg.Defaults()
	must(t, os.CreateService(ctx, pg))
	if pg.CreatedDatabaseKind != "postgres" {
		t.Fatalf("insert marker %q", pg.CreatedDatabaseKind)
	}
	if got, _ := os.Service(ctx, g.service.ID); got.CreatedDatabaseKind != "" {
		t.Fatalf("app marker %q", got.CreatedDatabaseKind)
	}
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: pg.ID, Enabled: true, Port: 20001, NodeID: "nod_gone"}))
	dep := &core.Deployment{ServiceID: pg.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: "nod_gone", State: core.InstanceHealthy}
	must(t, os.CreateInstance(ctx, inst))

	// Back to a pre-0014 state, then the migration's data statements.
	if _, err := db.db.ExecContext(ctx, `UPDATE services SET created_database_kind = ''`); err != nil {
		t.Fatal(err)
	}
	body, err := migrationFS.ReadFile("migrations/0016_database_external_hardening.sql")
	must(t, err)
	for stmt := range strings.SplitSeq(string(body), ";") {
		s := strings.TrimSpace(stmt)
		for strings.HasPrefix(s, "--") {
			_, s, _ = strings.Cut(s, "\n")
			s = strings.TrimSpace(s)
		}
		if strings.HasPrefix(s, "UPDATE ") || strings.HasPrefix(s, "INSERT ") {
			if _, err := db.db.ExecContext(ctx, s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	if got, _ := os.Service(ctx, pg.ID); got.CreatedDatabaseKind != "postgres" || !got.CreatedAsDatabase() {
		t.Fatalf("backfilled database %+v", got)
	}
	if got, _ := os.Service(ctx, g.service.ID); got.CreatedDatabaseKind != "" || got.CreatedAsDatabase() {
		t.Fatalf("backfilled app %+v", got)
	}
	if a, _ := os.ExternalAccess(ctx, pg.ID); a.NodeID != "" {
		t.Fatalf("pin to a missing node kept: %+v", a)
	}
	// The live instance holds the port it was started with (recorded before the unpin).
	if hs, _ := os.ExternalHolds(ctx, pg.ID); len(hs) != 1 || hs[0].InstanceID != inst.ID || hs[0].Port != 20001 || hs[0].ContainerPort != pg.Port {
		t.Fatalf("backfilled holds %+v", hs)
	}
}
