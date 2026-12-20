package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeDisconnects(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	t0 := time.Date(2026, 12, 20, 3, 24, 30, 0, time.UTC)
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "node_kr", Name: "seoul-1"}))
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "node_us", Name: "us"}))
	isErr(t, sys.AddNodeDisconnect(ctx, store.NodeDisconnect{NodeID: "node_kr"}), core.ErrInvalid)

	drop := store.NodeDisconnect{NodeID: "node_kr", LeftAt: t0, Reason: "DeadlineExceeded: missed heartbeats", Path: "public"}
	must(t, sys.AddNodeDisconnect(ctx, drop))
	must(t, sys.AddNodeDisconnect(ctx, drop)) // the same event twice is one row
	must(t, sys.AddNodeDisconnect(ctx, store.NodeDisconnect{NodeID: "node_us", LeftAt: t0.Add(time.Second), Reason: "closed", Clean: true}))

	got, err := sys.NodeDisconnects(ctx, t0.Add(-time.Hour))
	must(t, err)
	if len(got) != 2 || got[0] != drop || !got[1].Clean || !got[1].BackAt.IsZero() {
		t.Fatalf("rows %+v", got)
	}
	if away := got[0].Away(t0.Add(40 * time.Second)); away != 40*time.Second {
		t.Fatalf("open away %v", away)
	}

	// Coming back closes only that node's open rows.
	must(t, sys.EndNodeDisconnects(ctx, "node_kr", t0.Add(56*time.Second)))
	got, err = sys.NodeDisconnects(ctx, t0)
	must(t, err)
	if got[0].Away(t0.Add(time.Hour)) != 56*time.Second || !got[1].BackAt.IsZero() {
		t.Fatalf("after reconnect %+v", got)
	}
	// A second return does not move the first one's end.
	must(t, sys.AddNodeDisconnect(ctx, store.NodeDisconnect{NodeID: "node_kr", LeftAt: t0.Add(time.Hour)}))
	must(t, sys.EndNodeDisconnects(ctx, "node_kr", t0.Add(time.Hour+52*time.Second)))
	got, err = sys.NodeDisconnects(ctx, t0)
	must(t, err)
	if len(got) != 3 || !got[0].BackAt.Equal(t0.Add(56*time.Second)) || got[2].Away(t0) != 52*time.Second {
		t.Fatalf("second drop %+v", got)
	}

	if got, err = sys.NodeDisconnects(ctx, t0.Add(time.Minute)); err != nil || len(got) != 1 {
		t.Fatalf("since filter %+v %v", got, err)
	}
	must(t, sys.PruneNodeDisconnects(ctx, t0.Add(time.Minute)))
	if got, err = sys.NodeDisconnects(ctx, time.Time{}); err != nil || len(got) != 1 {
		t.Fatalf("after prune %+v %v", got, err)
	}
	must(t, sys.DeleteNode(ctx, "node_kr"))
	if got, err = sys.NodeDisconnects(ctx, time.Time{}); err != nil || len(got) != 0 {
		t.Fatalf("after node delete %+v %v", got, err)
	}
}
