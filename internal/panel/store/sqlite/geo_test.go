package sqlite

import (
	"context"
	"encoding/json"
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

// G7: deleting the node currently selected as the geo routing default_node must clear it, so
// the platform settings' next save does not 404 on a node that no longer exists.
func TestDeleteNodeClearsStaleDefaultNode(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	n := &core.Node{ID: "geo-default", Name: "node"}
	must(t, db.System().UpsertNode(ctx, n))
	p := core.GeoPlatform{Enabled: true, DefaultNode: n.ID, Revision: "r1", Rules: []core.GeoRule{}}
	b, err := json.Marshal(p)
	must(t, err)
	must(t, db.System().PutSystemSetting(ctx, "geo_routing", b))
	must(t, db.System().DeleteNode(ctx, n.ID))
	raw, err := db.System().SystemSetting(ctx, "geo_routing")
	must(t, err)
	var got core.GeoPlatform
	must(t, json.Unmarshal(raw, &got))
	if got.DefaultNode != "" {
		t.Fatalf("default_node survived node deletion: %q", got.DefaultNode)
	}
	if !got.Enabled || got.Revision != "r1" {
		t.Fatalf("unrelated fields were touched: %+v", got)
	}
}
