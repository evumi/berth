package sqlite

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"testing"
)

func TestInstanceResourcesAreImmutableAndLegacyNullable(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "resource-org", 1)
	os := db.Org(g.org.ID)
	r := &core.Resources{CPUMilli: 1000, CPURequestMilli: 200, MemoryMB: 512}
	i := &core.Instance{DeploymentID: g.deployment.ID, Resources: r}
	must(t, os.CreateInstance(ctx, i))
	i.Resources = &core.Resources{CPUMilli: 4000, CPURequestMilli: 3000}
	i.State = core.InstanceHealthy
	must(t, os.UpdateInstance(ctx, i))
	got, err := os.Instance(ctx, i.ID)
	must(t, err)
	if got.Resources == nil || *got.Resources != *r {
		t.Fatalf("resource snapshot changed: %+v", got.Resources)
	}
	old := &core.Instance{DeploymentID: g.deployment.ID}
	must(t, os.CreateInstance(ctx, old))
	legacy, err := os.Instance(ctx, old.ID)
	must(t, err)
	if legacy.Resources != nil {
		t.Fatal("legacy allocation became a fabricated zero")
	}
}
