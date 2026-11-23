package sqlite

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestNodeContainerEngineRoundtrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	// A node written before its first Hello is a Docker node of unknown version.
	n := &core.Node{ID: "worker", Name: "worker", Status: core.NodeOnline, Worker: true, CertSerial: "serial"}
	must(t, sys.UpsertNode(ctx, n))
	got, err := sys.Node(ctx, n.ID)
	must(t, err)
	if got.ContainerEngine != core.EngineDocker || got.EngineVersion != "" {
		t.Fatalf("new node engine %q %q", got.ContainerEngine, got.EngineVersion)
	}
	got.ContainerEngine, got.EngineVersion = core.EnginePodman, "6.1.3"
	must(t, sys.UpdateNodeIfSerial(ctx, got, "serial"))
	listed, err := sys.ListNodes(ctx)
	must(t, err)
	if len(listed) != 1 || listed[0].ContainerEngine != core.EnginePodman || listed[0].EngineVersion != "6.1.3" {
		t.Fatalf("CAS engine did not roundtrip %+v", listed)
	}
	got.ContainerEngine, got.EngineVersion = core.EngineDocker, "29.5.2"
	must(t, sys.UpsertNode(ctx, got))
	got, err = sys.Node(ctx, n.ID)
	must(t, err)
	if got.ContainerEngine != core.EngineDocker || got.EngineVersion != "29.5.2" {
		t.Fatalf("upsert engine did not roundtrip %+v", got)
	}
}

func TestExistingNodeMigratesAsDocker(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	db := openTest(t)
	ctx := context.Background()
	n := &core.Node{ID: "old-worker", Worker: true, Version: "0.4.0", ContainerEngine: core.EnginePodman, EngineVersion: "6.1.3"}
	must(t, db.System().UpsertNode(ctx, n))
	// Recreate the pre-upgrade column shape and apply the new migration as an old database would.
	_, err := db.db.Exec(`ALTER TABLE nodes DROP COLUMN container_engine; ALTER TABLE nodes DROP COLUMN engine_version`)
	must(t, err)
	_, err = db.db.Exec(`DELETE FROM schema_migrations WHERE version = '0087_node_container_engine'`)
	must(t, err)
	must(t, db.migrate(ctx))
	got, err := db.System().Node(ctx, n.ID)
	must(t, err)
	if got.ContainerEngine != core.EngineDocker || got.EngineVersion != "" || got.Version != "0.4.0" {
		t.Fatalf("migrated node %+v", got)
	}
}
