package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestGeoTenantScopeAndNodeRegion(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "geo-a", 555)
	b := buildGraph(t, db, "geo-b", 556)
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	v := core.ServiceGeoRouting{Production: true}
	must(t, sa.PutServiceGeoRouting(ctx, a.service.ID, v))
	got, err := sa.ServiceGeoRouting(ctx, a.service.ID)
	must(t, err)
	if *got != v {
		t.Fatal(got)
	}
	if _, err = sb.ServiceGeoRouting(ctx, a.service.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross tenant read", err)
	}
	if err = sb.PutServiceGeoRouting(ctx, a.service.ID, v); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross tenant write", err)
	}
	n := &core.Node{ID: "geo-node", Name: "node", CertSerial: "serial"}
	must(t, db.System().UpsertNode(ctx, n))
	must(t, db.System().SetNodeRegion(ctx, n.ID, "sg"))
	n.Region = "spoof"
	must(t, db.System().UpsertNode(ctx, n))
	must(t, db.System().UpdateNodeIfSerial(ctx, n, "serial"))
	read, err := db.System().Node(ctx, n.ID)
	must(t, err)
	if read.Region != "sg" {
		t.Fatal("agent overwrote region", read.Region)
	}
}
