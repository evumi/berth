package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addPublicPortCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}

	must(t, sa.SetServicePublicPorts(ctx, a.service.ID, []core.ServicePublicPort{{
		ID: "pp_a1", ContainerPort: 25565, Protocol: core.PublicPortTCP, HostPort: 25565,
		Mode: core.PublicPortDirect, AllowCIDRs: []string{"203.0.113.0/24"}, ListenerNodeID: "n1",
	}}))
	must(t, sa.HoldPublicPort(ctx, &core.PublicPortHold{
		InstanceID: a.instance.ID, NodeID: "n1", Protocol: core.PublicPortTCP, HostPort: 25565, ContainerPort: 25565,
	}))

	cases["ServicePublicPorts"] = func(t *testing.T) {
		_, err := sb.ServicePublicPorts(ctx, a.service.ID)
		notFound(t, err)
	}
	cases["SetServicePublicPorts"] = func(t *testing.T) {
		notFound(t, sb.SetServicePublicPorts(ctx, a.service.ID, []core.ServicePublicPort{{
			ID: "pp_b_evil", ContainerPort: 1883, Protocol: core.PublicPortTCP, HostPort: 21883,
			Mode: core.PublicPortDirect, ListenerNodeID: "n1",
		}}))
		// Cross-org port collision on same (node, protocol, host_port) must return ErrConflict
		// without revealing org A's identity.
		err := sb.SetServicePublicPorts(ctx, b.service.ID, []core.ServicePublicPort{{
			ID: "pp_b_collide", ContainerPort: 25565, Protocol: core.PublicPortTCP, HostPort: 25565,
			Mode: core.PublicPortDirect, ListenerNodeID: "n1",
		}})
		if !errors.Is(err, core.ErrConflict) {
			t.Fatalf("cross-org port collision: got %v, want ErrConflict", err)
		}
		if strings.Contains(err.Error(), a.org.ID) || strings.Contains(err.Error(), a.service.ID) {
			t.Fatalf("cross-org conflict leaked tenant id: %v", err)
		}
		// Org A's ports remain untouched.
		got, err := sa.ServicePublicPorts(ctx, a.service.ID)
		must(t, err)
		if len(got) != 1 || got[0].ID != "pp_a1" {
			t.Fatalf("org A ports modified: %+v", got)
		}
	}
	cases["HoldPublicPort"] = func(t *testing.T) {
		notFound(t, sb.HoldPublicPort(ctx, &core.PublicPortHold{
			InstanceID: a.instance.ID, NodeID: "n1", Protocol: core.PublicPortUDP, HostPort: 29132, ContainerPort: 19132,
		}))
	}
	cases["PublicPortHolds"] = func(t *testing.T) {
		hs, err := sb.PublicPortHolds(ctx, a.service.ID)
		must(t, err)
		if len(hs) != 0 {
			t.Fatalf("org B saw org A's holds: %+v", hs)
		}
	}
	cases["CountOrgPublicPorts"] = func(t *testing.T) {
		// Both org A and org B have 1 enabled database external access from data_crosstenant_test.go;
		// org A additionally has 1 service public port (pp_a1).
		nB, err := sb.CountOrgPublicPorts(ctx, "")
		must(t, err)
		nA, err := sa.CountOrgPublicPorts(ctx, "")
		must(t, err)
		if nB != 1 {
			t.Fatalf("org B count = %d, want 1 (own DB external access only, not org A's ports)", nB)
		}
		if nA != 2 {
			t.Fatalf("org A count = %d, want 2 (1 DB + 1 service public port)", nA)
		}
		nAExcl, err := sa.CountOrgPublicPorts(ctx, a.service.ID)
		must(t, err)
		if nAExcl != 1 {
			t.Fatalf("org A count excluding a.service = %d, want 1", nAExcl)
		}
	}
}

func TestPublicPortsUnifiedStore(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	sa, sb, sys := db.Org(a.org.ID), db.Org(b.org.ID), db.System()

	// Database in org A takes (n1, tcp, 21000).
	dbSvc := &core.Service{ProjectID: a.project.ID, Slug: "pg1", Name: "pg1", Stateful: true,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
	dbSvc.Defaults()
	must(t, sa.CreateService(ctx, dbSvc))
	must(t, sa.SetExternalAccess(ctx, &store.ExternalAccess{
		ServiceID: dbSvc.ID, Enabled: true, Port: 21000, NodeID: "n1", AllowCIDRs: []string{},
	}))

	// Service in org B cannot take (n1, tcp, 21000) — unified collision with DB!
	err := sb.SetServicePublicPorts(ctx, b.service.ID, []core.ServicePublicPort{{
		ID: "pp_tcp", ContainerPort: 8080, Protocol: core.PublicPortTCP, HostPort: 21000,
		Mode: core.PublicPortDirect, ListenerNodeID: "n1",
	}})
	if !errors.Is(err, core.ErrConflict) {
		t.Fatalf("service vs DB TCP collision: got %v, want ErrConflict", err)
	}

	// Service in org B CAN take (n1, udp, 21000) — TCP and UDP port spaces are separate!
	must(t, sb.SetServicePublicPorts(ctx, b.service.ID, []core.ServicePublicPort{{
		ID: "pp_udp", ContainerPort: 19132, Protocol: core.PublicPortUDP, HostPort: 21000,
		Mode: core.PublicPortDirect, ListenerNodeID: "n1", RateLimitPPS: 500,
	}}))

	// Org A service CAN take (n1, tcp, 21001) + (n1, udp, 21001) simultaneously (e.g. game server).
	must(t, sa.SetServicePublicPorts(ctx, a.service.ID, []core.ServicePublicPort{
		{ID: "pp_game_tcp", ContainerPort: 25565, Protocol: core.PublicPortTCP, HostPort: 21001, Mode: core.PublicPortDirect, ListenerNodeID: "n1"},
		{ID: "pp_game_udp", ContainerPort: 25565, Protocol: core.PublicPortUDP, HostPort: 21001, Mode: core.PublicPortDirect, ListenerNodeID: "n1"},
	}))

	// DB cannot take (n1, tcp, 21001) now that service holds it in node_port_reservations!
	db2 := &core.Service{ProjectID: a.project.ID, Slug: "pg2", Name: "pg2", Stateful: true,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
	db2.Defaults()
	must(t, sa.CreateService(ctx, db2))
	err = sa.SetExternalAccess(ctx, &store.ExternalAccess{
		ServiceID: db2.ID, Enabled: true, Port: 21001, NodeID: "n1", AllowCIDRs: []string{},
	})
	if !errors.Is(err, core.ErrConflict) {
		t.Fatalf("DB vs service TCP collision: got %v, want ErrConflict", err)
	}

	// Verify PortsInUse per protocol.
	tcpUsed, err := sys.PortsInUse(ctx, "n1", core.PublicPortTCP, "")
	must(t, err)
	if !reflect.DeepEqual(tcpUsed, []int{21000, 21001}) {
		t.Fatalf("tcp used = %v, want [21000 21001]", tcpUsed)
	}
	udpUsed, err := sys.PortsInUse(ctx, "n1", core.PublicPortUDP, "")
	must(t, err)
	if !reflect.DeepEqual(udpUsed, []int{21000, 21001}) {
		t.Fatalf("udp used = %v, want [21000 21001]", udpUsed)
	}

	// CountOrgPublicPorts counts 1 enabled DB + 2 service ports = 3 for org A.
	cnt, err := sa.CountOrgPublicPorts(ctx, "")
	must(t, err)
	if cnt != 3 {
		t.Fatalf("org A public ports count = %d, want 3", cnt)
	}
	cntExcl, err := sa.CountOrgPublicPorts(ctx, a.service.ID)
	must(t, err)
	if cntExcl != 1 {
		t.Fatalf("org A public ports count excluding a.service = %d, want 1", cntExcl)
	}

	// HoldPublicPort blocks port reuse even after SetServicePublicPorts clears the reservation.
	must(t, sa.HoldPublicPort(ctx, &core.PublicPortHold{
		InstanceID: a.instance.ID, NodeID: "n1", Protocol: core.PublicPortUDP, HostPort: 21001, ContainerPort: 25565,
	}))
	must(t, sa.SetServicePublicPorts(ctx, a.service.ID, nil))
	err = sb.SetServicePublicPorts(ctx, b.service.ID, []core.ServicePublicPort{{
		ID: "pp_b_hold", ContainerPort: 19132, Protocol: core.PublicPortUDP, HostPort: 21001, Mode: core.PublicPortDirect, ListenerNodeID: "n1",
	}})
	if !errors.Is(err, core.ErrConflict) {
		t.Fatalf("live public port hold did not block reuse: %v", err)
	}

	// DeleteNode unpins listener_node_id and clears reservations on that node.
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "n1", Name: "n1", Status: core.NodeOnline}))
	must(t, sys.DeleteNode(ctx, "n1"))
	bPorts, err := sb.ServicePublicPorts(ctx, b.service.ID)
	must(t, err)
	if len(bPorts) != 1 || bPorts[0].ListenerNodeID != "" {
		t.Fatalf("after DeleteNode: %+v", bPorts)
	}
}

func TestMigration0106BackfillsDatabaseReservations(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pre0106.db")
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	must(t, err)
	raw.SetMaxOpenConns(1)
	_, err = raw.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at BIGINT NOT NULL)`)
	must(t, err)
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	must(t, err)
	sort.Strings(names)
	for _, name := range names {
		ver := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		if ver >= "0106_" {
			break
		}
		b, err := migrationFS.ReadFile(name)
		must(t, err)
		_, err = raw.Exec(string(b))
		must(t, err)
		_, err = raw.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (?, 1)`, ver)
		must(t, err)
	}
	// Seed an org, project, service, node, and enabled database_external_access + multi-ingress row
	// using pre-0106 schema.
	_, err = raw.Exec(`INSERT INTO orgs(id, slug, name, created_at) VALUES ('org_1', 'acme1', 'Acme', 1)`)
	must(t, err)
	_, err = raw.Exec(`INSERT INTO projects(id, org_id, slug, name, created_at) VALUES ('prj_1', 'org_1', 'app', 'App', 1)`)
	must(t, err)
	_, err = raw.Exec(`INSERT INTO services(id, org_id, project_id, slug, name, source, strategy, health, resources, created_at)
		VALUES ('svc_db', 'org_1', 'prj_1', 'pg', 'pg', '{"type":"database","database_kind":"postgres"}', 'recreate', '{}', '{}', 1)`)
	must(t, err)
	_, err = raw.Exec(`INSERT INTO nodes(id, name, status, created_at) VALUES ('node_1', 'n1', 'online', 1), ('node_ing', 'ing', 'online', 1)`)
	must(t, err)
	_, err = raw.Exec(`INSERT INTO database_external_access(service_id, org_id, enabled, requested_port, port, allow_cidrs, node_id, updated_at, multi_ingress)
		VALUES ('svc_db', 'org_1', 1, 25432, 25432, '[]', 'node_1', 100, 1)`)
	must(t, err)
	_, err = raw.Exec(`INSERT INTO database_external_ingress(service_id, org_id, node_id, position, created_at)
		VALUES ('svc_db', 'org_1', 'node_ing', 0, 100)`)
	must(t, err)
	must(t, raw.Close())

	// Reopen with current Open(), applying 0106 migration.
	db, err := Open(path)
	must(t, err)
	defer db.Close()

	// Both node_1 and node_ing must have (tcp, 25432) reserved in node_port_reservations!
	for _, n := range []string{"node_1", "node_ing"} {
		used, err := db.System().PortsInUse(ctx, n, core.PublicPortTCP, "")
		must(t, err)
		if !reflect.DeepEqual(used, []int{25432}) {
			t.Fatalf("after 0106 backfill on %s: used = %v, want [25432]", n, used)
		}
	}
}
