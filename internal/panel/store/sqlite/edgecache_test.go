package sqlite

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestServiceEdgeCacheRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	v, err := os.ServiceEdgeCache(ctx, a.service.ID)
	must(t, err)
	if v.Off {
		t.Fatal("a service without a row is cached")
	}
	must(t, os.PutServiceEdgeCache(ctx, a.service.ID, core.ServiceEdgeCache{Off: true}))
	v, err = os.ServiceEdgeCache(ctx, a.service.ID)
	must(t, err)
	if !v.Off {
		t.Fatal("off was not saved")
	}
	must(t, os.PutServiceEdgeCache(ctx, a.service.ID, core.ServiceEdgeCache{}))
	if v, _ := os.ServiceEdgeCache(ctx, a.service.ID); v.Off {
		t.Fatal("off was not cleared")
	}
	if _, err := os.ServiceEdgeCache(ctx, "svc_missing"); err == nil {
		t.Fatal("unknown service")
	}
}
