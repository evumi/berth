package quota

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestInheritedCPUQuotaUsesReservationsAndExplicitQuotaUsesLimits(t *testing.T) {
	ctx := context.Background()
	budget := core.Org{MaxMemoryMB: 4096, MaxCPUMilli: 1800}
	for _, tt := range []struct {
		name          string
		org, defaults core.Org
		wantMode      string
		wantError     bool
	}{
		{"inherited", core.Org{}, core.Org{}, "requests", false},
		{"org limit", core.Org{MaxCPUMilli: 1800}, core.Org{}, "limits", true},
		{"platform limit", core.Org{}, core.Org{MaxCPUMilli: 1800}, "limits", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			os, _ := setup(t, tt.org, svc(1, 128, 1000), svc(1, 128, 1000))
			c := Checker{Defaults: tt.defaults, Capacity: func(context.Context) (core.Org, error) { return budget, nil }}
			if got := c.CPUAccounting(&tt.org); got != tt.wantMode {
				t.Fatalf("accounting=%s", got)
			}
			add := svc(1, 128, 1000)
			err := c.CheckServices(ctx, os, &add)
			if errors.Is(err, core.ErrQuotaExceeded) != tt.wantError {
				t.Fatalf("new service: %v", err)
			}
			err = c.CheckDeployment(ctx, os, &add)
			if errors.Is(err, core.ErrQuotaExceeded) != tt.wantError {
				t.Fatalf("deploy: %v", err)
			}
			add.Resources.CPURequestMilli = 1601
			add.Resources.CPUMilli = 2000
			if err := c.CheckServices(ctx, os, &add); !errors.Is(err, core.ErrQuotaExceeded) {
				t.Fatalf("reservation overflow accepted: %v", err)
			}
		})
	}
}
