package memstore

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// G7: deleting the node currently selected as the geo routing default_node must clear it here
// too, matching sqlite's clearGeoDefaultNode, so a stale id does not 404 the next platform save.
func TestDeleteNodeClearsStaleDefaultNode(t *testing.T) {
	ctx := context.Background()
	s := New()
	n := &core.Node{ID: "geo-default", Name: "node"}
	if err := s.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	p := core.GeoPlatform{Enabled: true, DefaultNode: n.ID, Revision: "r1", Rules: []core.GeoRule{}}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.System().PutSystemSetting(ctx, "geo_routing", b); err != nil {
		t.Fatal(err)
	}
	if err := s.System().DeleteNode(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	raw, err := s.System().SystemSetting(ctx, "geo_routing")
	if err != nil {
		t.Fatal(err)
	}
	var got core.GeoPlatform
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.DefaultNode != "" {
		t.Fatalf("default_node survived node deletion: %q", got.DefaultNode)
	}
	if !got.Enabled || got.Revision != "r1" {
		t.Fatalf("unrelated fields were touched: %+v", got)
	}
}
