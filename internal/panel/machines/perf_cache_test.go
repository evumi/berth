package machines_test

import (
	"context"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/cloudprov/fake"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type countingProvider struct {
	*fake.Provider
	regionCalls *atomic.Int32
	typeCalls   *atomic.Int32
}

func (c *countingProvider) ListRegions(ctx context.Context) ([]cloudprov.RegionOption, error) {
	c.regionCalls.Add(1)
	return c.Provider.ListRegions(ctx)
}

func (c *countingProvider) ListInstanceTypes(ctx context.Context, region string) ([]cloudprov.InstanceTypeOption, error) {
	c.typeCalls.Add(1)
	return c.Provider.ListInstanceTypes(ctx, region)
}

func TestProviderDriverAndCatalogCaches(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	kek := make([]byte, 32)
	for i := range kek {
		kek[i] = byte(i + 3)
	}
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}

	var builds, regionCalls, typeCalls atomic.Int32
	fp := fake.New(cloudprov.Capabilities{BillingUnit: core.BillingSecond})
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, func(string, []byte, *http.Client) (cloudprov.Provider, error) {
		builds.Add(1)
		return &countingProvider{Provider: fp, regionCalls: &regionCalls, typeCalls: &typeCalls}, nil
	})

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var clock atomic.Pointer[time.Time]
	clock.Store(&now)

	mgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: reg,
		Nodes:    &fakeNodeControl{},
		Panel:    fakePanelInfo{},
		PanelID:  "pnl-cache01",
		Now:      func() time.Time { return *clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name:        "cached-prov",
		Kind:        core.CloudProviderFake,
		Credentials: []byte("secret-cred-1111"),
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// CreateProvider builds once for validation.
	if builds.Load() != 1 {
		t.Fatalf("expected 1 build during CreateProvider, got %d", builds.Load())
	}

	// First ListProviderRegions + ListProviderInstanceTypes builds and caches one driver instance.
	r1, err := mgr.ListProviderRegions(ctx, prov.ID)
	if err != nil || len(r1) == 0 {
		t.Fatalf("ListProviderRegions: %v (%d)", err, len(r1))
	}
	t1, err := mgr.ListProviderInstanceTypes(ctx, prov.ID, "us-east")
	if err != nil || len(t1) == 0 {
		t.Fatalf("ListProviderInstanceTypes: %v (%d)", err, len(t1))
	}
	if builds.Load() != 2 || regionCalls.Load() != 1 || typeCalls.Load() != 1 {
		t.Fatalf("unexpected counts after initial fetch: builds=%d regions=%d types=%d", builds.Load(), regionCalls.Load(), typeCalls.Load())
	}

	// Repeated calls within 15m TTL hit memory caches without rebuilding driver or calling cloud API.
	t5 := now.Add(5 * time.Minute)
	clock.Store(&t5)
	if _, err := mgr.ListProviderRegions(ctx, prov.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ListProviderInstanceTypes(ctx, prov.ID, "us-east"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ValidateProvider(ctx, prov.ID); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 2 || regionCalls.Load() != 1 || typeCalls.Load() != 1 {
		t.Fatalf("expected cached hits within TTL: builds=%d regions=%d types=%d", builds.Load(), regionCalls.Load(), typeCalls.Load())
	}

	// After 15m TTL, catalog caches expire while driver instance stays cached.
	t20 := now.Add(20 * time.Minute)
	clock.Store(&t20)
	if _, err := mgr.ListProviderRegions(ctx, prov.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ListProviderInstanceTypes(ctx, prov.ID, "us-east"); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 2 || regionCalls.Load() != 2 || typeCalls.Load() != 2 {
		t.Fatalf("expected catalog refresh with cached driver after 15m: builds=%d regions=%d types=%d", builds.Load(), regionCalls.Load(), typeCalls.Load())
	}

	// UpdateProvider invalidates driver + catalog caches cleanly.
	newCfg := `{"region":"eu-west-1"}`
	if _, err := mgr.UpdateProvider(ctx, prov.ID, machines.UpdateProviderInput{ConfigJSON: &newCfg}); err != nil {
		t.Fatal(err)
	}
	// UpdateProvider built fresh once for config validation (builds=3); next call must rebuild (builds=4) & refetch regions (regionCalls=3).
	if _, err := mgr.ListProviderRegions(ctx, prov.ID); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 4 || regionCalls.Load() != 3 {
		t.Fatalf("expected invalidation after UpdateProvider: builds=%d regions=%d", builds.Load(), regionCalls.Load())
	}
}
