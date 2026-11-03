package memstore

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// G8: sqlite cascades service_geo_routing on service delete (0057_geo_routing.sql, ON DELETE
// CASCADE on service_id). cascadeServiceLocked must do the same, or memstore (used by the
// orchestrator's own tests) diverges from the real store's deletion semantics.
func TestDeleteServiceCascadesGeoRouting(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil); err != nil {
		t.Fatal(err)
	}
	os := s.Org("org")
	if err := os.CreateService(ctx, &core.Service{ID: "svc", ProjectID: "project", Public: true, Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := os.PutServiceGeoRouting(ctx, "svc", core.ServiceGeoRouting{Production: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.DeleteService(ctx, "svc"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.geoSettings["svc"]; ok {
		t.Fatal("geoSettings for a deleted service was not cascaded")
	}
}
