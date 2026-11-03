package sqlite

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"testing"
)

func TestIngressPromotionSurvivesStaleHeartbeat(t *testing.T) {
	ctx := context.Background()
	sys := openTest(t).System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "worker", CertSerial: "serial", Worker: true, Builder: true}))
	stale, err := sys.Node(ctx, "worker")
	must(t, err)
	must(t, sys.SetNodeIngressPhase(ctx, "worker", "", "preparing", ""))
	isErr(t, sys.SetNodeIngressPhase(ctx, "worker", "", "preparing", ""), core.ErrConflict)
	must(t, sys.SetNodeIngressPhase(ctx, "worker", "preparing", "ready", ""))
	stale.BackendIP = "100.64.0.42"
	must(t, sys.UpdateNodeIfSerial(ctx, stale, "serial"))
	n, err := sys.Node(ctx, "worker")
	must(t, err)
	if !n.Ingress || n.IngressPhase != "ready" || !n.Worker || !n.Builder || n.BackendIP != "100.64.0.42" {
		t.Fatalf("lost promotion or workload roles: %+v", n)
	}
	must(t, sys.DeleteNode(ctx, n.ID))
	isErr(t, sys.SetNodeIngressPhase(ctx, n.ID, "ready", "failed", "test"), core.ErrNotFound)
}
func TestIngressPromotionRefusesOfflineNode(t *testing.T) {
	ctx := context.Background()
	sys := openTest(t).System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "offline"}))
	// Offline intent can race a promotion; the phase transition must honor it atomically.
	_, err := sys.(*systemStore).d.q.ExecContext(ctx, `UPDATE nodes SET offline_state='moving' WHERE id='offline'`)
	must(t, err)
	isErr(t, sys.SetNodeIngressPhase(ctx, "offline", "", "preparing", ""), core.ErrConflict)
}
