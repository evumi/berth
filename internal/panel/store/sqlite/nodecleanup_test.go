package sqlite

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeCleanupRetainedImages(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "beta", 2)
	want := []string{"img:alpha", "img:beta"}
	for _, g := range []*graph{a, b} {
		os := db.Org(g.org.ID)
		for _, env := range []string{g.prod.ID, g.preview.ID} {
			// Equal timestamps deliberately exercise the stable insertion-order tie break.
			now := time.Now().UTC().Truncate(time.Second)
			for j := 0; j < 4; j++ {
				img := fmt.Sprintf("history:%s:%s:%d", g.org.ID, env, j)
				d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: env, Status: core.DeploySuperseded, Image: img, CreatedAt: now}
				must(t, os.CreateDeployment(ctx, d))
				if j >= 2 {
					want = append(want, img)
				}
			}
			for _, status := range []core.DeployStatus{core.DeployBuilding, core.DeployStarting, core.DeployFailed, core.DeployCancelled, core.DeployRolledBack} {
				img := fmt.Sprintf("status:%s:%s:%s", g.org.ID, env, status)
				d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: env, Status: status, Image: img}
				must(t, os.CreateDeployment(ctx, d))
				if status == core.DeployBuilding || status == core.DeployStarting {
					want = append(want, img)
				}
				if status == core.DeployFailed {
					must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: d.ID, NodeID: "nod_x", State: core.InstanceDraining}))
					want = append(want, img)
				}
			}
		}
	}
	got, err := db.System().RetainedImages(ctx, 2)
	must(t, err)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}
func TestNodeCleanupVolumeScopes(t *testing.T) {
	for _, status := range []core.EnvStatus{core.EnvActive, core.EnvSleeping, core.EnvPending, core.EnvDeleted, core.EnvArchiving, core.EnvArchived} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			db := openTest(t)
			a := buildGraph(t, db, "alpha", 1)
			b := buildGraph(t, db, "beta", 2)
			if status != a.preview.Status {
				must(t, db.Org(a.org.ID).UpdateEnvironmentStatus(ctx, a.preview.ID, a.preview.Status, status, "", time.Time{}))
			}
			got, err := db.System().VolumeScopes(ctx)
			must(t, err)
			has := func(sc store.DeployScope) bool { return slices.Contains(got, sc) }
			if has(store.DeployScope{OrgID: a.org.ID, ServiceID: a.service.ID, EnvironmentID: a.preview.ID}) == status.RemovesData() {
				t.Fatalf("status %s scopes %+v", status, got)
			}
			if !has(store.DeployScope{OrgID: b.org.ID, ServiceID: b.service.ID, EnvironmentID: b.preview.ID}) {
				t.Fatal("other org excluded")
			}
			for _, sc := range got {
				if sc.OrgID == a.org.ID && sc.EnvironmentID == b.preview.ID || sc.OrgID == b.org.ID && sc.ServiceID == a.service.ID {
					t.Fatal("cross-tenant scope")
				}
			}
			must(t, db.Org(a.org.ID).MarkServiceDeleting(ctx, a.service.ID))
			got, err = db.System().VolumeScopes(ctx)
			must(t, err)
			for _, sc := range got {
				if sc.ServiceID == a.service.ID {
					t.Fatal("deleting service included")
				}
			}
		})
	}
}
