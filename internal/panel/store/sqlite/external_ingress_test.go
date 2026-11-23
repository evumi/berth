package sqlite

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Multi-ingress rows: preference order, one port reserved across every ingress node (against
// pinned rows, other multi-ingress listeners and the service's own port change), cleanup with the
// node, and the admin-owned node authorization flag.
func TestExternalIngressStore(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	sys := db.System()
	newDB := func(name string) *core.Service {
		s := &core.Service{ProjectID: g.project.ID, Slug: name, Name: name, Stateful: true,
			Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
		s.Defaults()
		must(t, os.CreateService(ctx, s))
		return s
	}
	node := func(name string) *core.Node {
		n := &core.Node{Name: name, Status: core.NodeOnline, Ingress: true, BackendIP: "127.0.0.1"}
		must(t, sys.UpsertNode(ctx, n))
		return n
	}
	n1, n2, n3 := node("i1"), node("i2"), node("i3")
	d1, d2 := newDB("pg1"), newDB("pg2")

	// The authorization flag is admin-owned: an agent's own write (UpsertNode) never changes it.
	must(t, sys.SetNodeDatabaseIngress(ctx, n1.ID, true))
	if got, _ := sys.Node(ctx, n1.ID); !got.DatabaseIngress {
		t.Fatal("flag not stored")
	}
	n1.Version = "v2"
	must(t, sys.UpsertNode(ctx, n1))
	if got, _ := sys.Node(ctx, n1.ID); !got.DatabaseIngress {
		t.Fatal("UpsertNode cleared the admin's flag")
	}
	if err := sys.SetNodeDatabaseIngress(ctx, "nod_missing", true); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing node: %v", err)
	}

	if _, err := os.ExternalIngressNodes(ctx, "svc_missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
	// Needs the access row first.
	if err := os.SetExternalIngressNodes(ctx, d1.ID, []string{n1.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("without an access row: %v", err)
	}
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d1.ID, Enabled: true, Port: 20001, NodeID: "pinned", MultiIngress: true}))
	must(t, os.SetExternalIngressNodes(ctx, d1.ID, []string{n2.ID, n1.ID}))
	got, err := os.ExternalIngressNodes(ctx, d1.ID)
	must(t, err)
	if !reflect.DeepEqual(got, []string{n2.ID, n1.ID}) {
		t.Fatalf("order not kept: %v", got)
	}
	if err := os.SetExternalIngressNodes(ctx, d1.ID, []string{n1.ID, n1.ID}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("duplicate node: %v", err)
	}
	if a, _ := os.ExternalAccess(ctx, d1.ID); !a.MultiIngress {
		t.Fatal("multi_ingress not stored")
	}

	// Another database cannot take the port on an ingress node, pinned or as a listener.
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: "elsewhere", MultiIngress: true}))
	if err := os.SetExternalIngressNodes(ctx, d2.ID, []string{n1.ID}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("listener on a taken port: %v", err)
	}
	if err := os.SetExternalIngressNodes(ctx, d2.ID, []string{n3.ID}); err != nil {
		t.Fatalf("a free node: %v", err)
	}
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: n2.ID}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("pinned on an ingress node's port: %v", err)
	}
	if used, err := sys.ExternalPortsInUse(ctx, n2.ID, d2.ID); err != nil || !reflect.DeepEqual(used, []int{20001}) {
		t.Fatalf("ports in use on the ingress node: %v %v", used, err)
	}
	if used, _ := sys.ExternalPortsInUse(ctx, n2.ID, d1.ID); len(used) != 0 {
		t.Fatalf("a service's own listener counts against itself: %v", used)
	}
	// Changing d2's own port onto a node whose port another database holds is refused as well.
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20002, NodeID: "elsewhere", MultiIngress: true}))
	must(t, os.SetExternalIngressNodes(ctx, d2.ID, []string{n3.ID, n1.ID}))
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: true, Port: 20001, NodeID: "elsewhere", MultiIngress: true}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("port change onto a taken ingress port: %v", err)
	}

	// Targets: enabled multi-ingress rows only.
	ts, err := sys.ExternalIngressTargets(ctx)
	must(t, err)
	if len(ts) != 4 {
		t.Fatalf("targets %+v", ts)
	}
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: d2.ID, Enabled: false, Port: 20002, NodeID: "elsewhere", MultiIngress: true}))
	if ts, _ = sys.ExternalIngressTargets(ctx); len(ts) != 2 || ts[0].ServiceID != d1.ID || ts[0].NodeID != n2.ID || ts[0].Position != 0 {
		t.Fatalf("disabled access still a target: %+v", ts)
	}
	if used, _ := sys.ExternalPortsInUse(ctx, n3.ID, ""); len(used) != 0 {
		t.Fatalf("a disabled listener reserves its port: %v", used)
	}

	// A removed node leaves the list.
	must(t, sys.DeleteNode(ctx, n2.ID))
	if got, _ = os.ExternalIngressNodes(ctx, d1.ID); !reflect.DeepEqual(got, []string{n1.ID}) {
		t.Fatalf("after DeleteNode: %v", got)
	}
}
