package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestNodeCapacityReportTimeIsIndependentOfHeartbeat(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	reported := time.Date(2026, 10, 26, 8, 0, 0, 0, time.UTC)
	n := &core.Node{ID: "worker", Name: "worker", Status: core.NodeOnline, Worker: true, CertSerial: "serial",
		CPUMilli: 2000, MemoryMB: 3500, CapacityReportedAt: reported, LastSeen: reported}
	must(t, sys.UpsertNode(ctx, n))
	must(t, sys.SetNodeStatus(ctx, n.ID, core.NodeOffline, reported.Add(time.Minute)))
	got, err := sys.Node(ctx, n.ID)
	must(t, err)
	if !got.CapacityReportedAt.Equal(reported) || !got.LastSeen.Equal(reported.Add(time.Minute)) || got.MemoryMB != 3500 {
		t.Fatalf("heartbeat changed capacity sample %+v", got)
	}
	got.CapacityReportedAt = reported.Add(2 * time.Minute)
	got.MemoryMB = 3400
	must(t, sys.UpdateNodeIfSerial(ctx, got, "serial"))
	listed, err := sys.ListNodes(ctx)
	must(t, err)
	if len(listed) != 1 || !listed[0].CapacityReportedAt.Equal(got.CapacityReportedAt) || listed[0].MemoryMB != 3400 {
		t.Fatalf("CAS capacity report did not roundtrip %+v", listed)
	}
}

func TestExistingNodeMigrationDoesNotInventCapacityReportTime(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	db := openTest(t)
	ctx := context.Background()
	n := &core.Node{ID: "old-worker", Worker: true, CPUMilli: 2000, MemoryMB: 3500, LastSeen: time.Now().UTC()}
	must(t, db.System().UpsertNode(ctx, n))
	// Recreate the pre-upgrade column shape and apply the new migration as an old database would.
	_, err := db.db.Exec(`ALTER TABLE nodes DROP COLUMN capacity_reported_at`)
	must(t, err)
	_, err = db.db.Exec(`DELETE FROM schema_migrations WHERE version = '0024_node_capacity_reported_at'`)
	must(t, err)
	must(t, db.migrate(ctx))
	got, err := db.System().Node(ctx, n.ID)
	must(t, err)
	if !got.CapacityReportedAt.IsZero() || got.CPUMilli != 2000 || got.MemoryMB != 3500 || got.LastSeen.IsZero() {
		t.Fatalf("migration discarded hardware or fabricated report time %+v", got)
	}
}
