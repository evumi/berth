package quota

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestDynamicLimitsPrecedenceAndCapacityChanges(t *testing.T) {
	ctx := context.Background()
	budget := core.Org{MaxMemoryMB: 3132, MaxCPUMilli: 1800}
	c := Checker{Capacity: func(context.Context) (core.Org, error) { return budget, nil }}
	for _, tt := range []struct {
		name                         string
		org, defaults                core.Org
		mem, cpu, services, previews int
	}{
		{"capacity", core.Org{}, core.Org{}, 3132, 1800, 50, 10},
		{"panel", core.Org{}, core.Org{MaxMemoryMB: 6000, MaxCPUMilli: 5000, MaxServices: 12, MaxPreviews: 4}, 6000, 5000, 12, 4},
		{"org", core.Org{MaxMemoryMB: 9000, MaxCPUMilli: 7000, MaxServices: 8, MaxPreviews: 2}, core.Org{MaxMemoryMB: 6000, MaxCPUMilli: 5000, MaxServices: 12, MaxPreviews: 4}, 9000, 7000, 8, 2},
		{"mixed", core.Org{MaxMemoryMB: 9000}, core.Org{}, 9000, 1800, 50, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c.Defaults = tt.defaults
			got, err := c.Resolve(ctx, &tt.org)
			if err != nil || got.MaxMemoryMB != tt.mem || got.MaxCPUMilli != tt.cpu || got.MaxServices != tt.services || got.MaxPreviews != tt.previews {
				t.Fatalf("limits = %+v, %v", got, err)
			}
			if shown := c.LimitsFor(&tt.org, budget); shown != got {
				t.Fatalf("display/enforcement diverged: %+v vs %+v", shown, got)
			}
		})
	}
	c.Defaults = core.Org{}
	os, _ := setup(t, core.Org{}, svc(1, 512, 1000))
	if err := c.CheckDeployment(ctx, os, &core.Service{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	budget = core.Org{}
	if got, err := c.Resolve(ctx, &core.Org{}); err != nil || got.MaxMemoryMB != 0 || got.MaxCPUMilli != 0 {
		t.Fatalf("zero capacity: %+v,%v", got, err)
	}
	if err := c.CheckDeployment(ctx, os, &core.Service{Name: "web"}); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("offline deploy accepted: %v", err)
	}
	if err := c.CheckServices(ctx, os, &core.Service{Resources: core.Resources{MemoryMB: 1, CPUMilli: 1}}); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("offline service accepted: %v", err)
	}
}

func TestCapacityReadFailureDoesNotInventLimits(t *testing.T) {
	want := errors.New("node store failed")
	c := Checker{Capacity: func(context.Context) (core.Org, error) { return core.Org{}, want }}
	if _, err := c.Resolve(context.Background(), &core.Org{}); !errors.Is(err, want) {
		t.Fatalf("read failure: %v", err)
	}
	if got, err := c.Resolve(context.Background(), &core.Org{MaxMemoryMB: 1000, MaxCPUMilli: 1000}); err != nil || got.MaxMemoryMB != 1000 {
		t.Fatalf("explicit limits depend on capacity: %+v,%v", got, err)
	}
}

func TestReadUsageIncludesSleepingPreviewsAndConfiguredReplicas(t *testing.T) {
	ctx := context.Background()
	os, pid := setup(t, core.Org{}, svc(3, 256, 500), svc(0, 128, 100))
	for i, status := range []core.EnvStatus{core.EnvActive, core.EnvSleeping, core.EnvPending, core.EnvDeleted} {
		if err := os.CreateEnvironment(ctx, &core.Environment{ID: string(rune('a' + i)), ProjectID: pid, Name: string(rune('a' + i)), Kind: core.EnvPreview, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	u, err := ReadUsage(ctx, os)
	if err != nil || u != (Usage{Services: 2, MemoryMB: 896, MemoryRequestMB: 896, CPUMilli: 1600, CPURequestMilli: 400, Previews: 3}) {
		t.Fatalf("usage=%+v,%v", u, err)
	}
}

func TestRawStoreQuotaExcludesPlatformServices(t *testing.T) {
	ctx := context.Background()
	platform := svc(1, 4096, 8000)
	platform.Platform = "valkey"
	os, _ := setup(t, core.Org{MaxServices: 2, MaxMemoryMB: 512, MaxCPUMilli: 1000}, svc(1, 256, 500), platform)
	u, err := ReadUsage(ctx, os)
	if err != nil || u != (Usage{Services: 1, MemoryMB: 256, MemoryRequestMB: 256, CPUMilli: 500, CPURequestMilli: 100}) {
		t.Fatalf("raw store counted platform allocation in tenant quota: %+v, %v", u, err)
	}
	c := Checker{}
	if err := c.CheckDeployment(ctx, os, &core.Service{Name: "web"}); err != nil {
		t.Fatalf("background preview quota includes hidden platform service: %v", err)
	}
	added := svc(1, 256, 500)
	if err := c.CheckServices(ctx, os, &added); err != nil {
		t.Fatalf("service at tenant boundary rejected by platform allocation: %v", err)
	}
	added.Resources.CPUMilli++
	if err := c.CheckServices(ctx, os, &added); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("excluding platform services weakened tenant resource boundary: %v", err)
	}
}
