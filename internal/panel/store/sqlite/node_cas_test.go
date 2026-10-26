package sqlite

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestUpdateNodeIfSerial(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "n1", Status: core.NodeOnline, CertSerial: "s1"}))
	n, _ := sys.Node(ctx, "n1")
	n.BackendIP, n.CertSerial = "100.64.0.9", "s2,s1"
	must(t, sys.UpdateNodeIfSerial(ctx, n, "s1"))
	got, _ := sys.Node(ctx, "n1")
	if got.BackendIP != "100.64.0.9" || got.CertSerial != "s2,s1" || got.CreatedAt.IsZero() {
		t.Fatalf("node = %+v", got)
	}
	// Revoked meanwhile: the stale write is refused.
	isErr(t, sys.UpdateNodeIfSerial(ctx, n, "s1"), core.ErrConflict)
	// Removed meanwhile: never recreated.
	must(t, sys.DeleteNode(ctx, "n1"))
	isErr(t, sys.UpdateNodeIfSerial(ctx, n, "s2,s1"), core.ErrNotFound)
	if _, err := sys.Node(ctx, "n1"); err == nil {
		t.Fatal("deleted node recreated")
	}
}
