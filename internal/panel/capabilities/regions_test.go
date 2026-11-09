package capabilities

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestValkeyRegions(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	accept := func(regions []string, deploy bool) RegionCheck {
		return func(context.Context, store.Store, *core.Service) ([]string, bool, error) { return regions, deploy, nil }
	}
	if _, _, err := f.m.SetRegions(ctx, "org1", "prj1", accept([]string{"hk"}, false), "usr_1"); status(err) != 409 {
		t.Fatalf("no Valkey: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv := f.live(t, "nodeA")
	if _, _, err := f.m.SetRegions(ctx, "org2", "prj1", accept([]string{"hk"}, false), "usr_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org's project: %v", err)
	}
	count := func() int {
		ds, err := os.Deployments(ctx, pv.ServiceID, f.prod.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		return len(ds)
	}
	n, kicks := count(), f.kick.n

	// No deployment needed: saved, nothing queued.
	prev, next, err := f.m.SetRegions(ctx, "org1", "prj1", accept([]string{"hk"}, false), "usr_1")
	if err != nil || len(prev) != 0 || prev == nil || !slices.Equal(next, []string{"hk"}) || count() != n || f.kick.n != kicks {
		t.Fatalf("prev %v next %v err %v", prev, next, err)
	}
	v, err := f.m.Get(ctx, "org1", "prj1")
	if err != nil || !slices.Equal(v.Valkey.DeploymentRegions, []string{"hk"}) {
		t.Fatalf("view %+v %v", v.Valkey, err)
	}
	// A refusal saves nothing; the check sees the stored service.
	refused := errors.New("refused")
	_, _, err = f.m.SetRegions(ctx, "org1", "prj1", func(_ context.Context, _ store.Store, svc *core.Service) ([]string, bool, error) {
		if !slices.Equal(svc.DeploymentRegions, []string{"hk"}) {
			t.Errorf("check got %v", svc.DeploymentRegions)
		}
		return nil, false, refused
	}, "usr_1")
	if !errors.Is(err, refused) {
		t.Fatal(err)
	}
	// A change that needs a deployment queues one and wakes the orchestrator.
	prev, next, err = f.m.SetRegions(ctx, "org1", "prj1", accept([]string{"sg", "hk"}, true), "usr_1")
	if err != nil || !slices.Equal(prev, []string{"hk"}) || !slices.Equal(next, []string{"sg", "hk"}) || count() != n+1 || f.kick.n != kicks+1 {
		t.Fatalf("deploy: prev %v next %v err %v count %d kicks %d", prev, next, err, count(), f.kick.n)
	}
	svc, _ := os.Service(ctx, pv.ServiceID)
	if !slices.Equal(svc.DeploymentRegions, []string{"sg", "hk"}) {
		t.Fatalf("stored %v", svc.DeploymentRegions)
	}
	// An unchanged list queues nothing even when the check would deploy.
	if _, _, err := f.m.SetRegions(ctx, "org1", "prj1", accept([]string{"sg", "hk"}, true), "usr_1"); err != nil || count() != n+1 {
		t.Fatalf("unchanged: %v %d", err, count())
	}
}
