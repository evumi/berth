package core

import (
	"errors"
	"testing"
)

func TestNormalizeOTelPlatformStorageBounds(t *testing.T) {
	cases := []struct {
		name    string
		in      int
		want    int
		wantErr bool
	}{
		{"default zero", 0, OTelDefaultMaxMB, false},
		{"min 32MB", 32, 32, false},
		{"10GB", 10240, 10240, false},
		{"max 100GB", OTelMaxStorageMB, OTelMaxStorageMB, false},
		{"below min", 31, 0, true},
		{"above max", OTelMaxStorageMB + 1, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeOTelPlatform(OTelPlatform{MaxStorageMBPerOrg: tc.in})
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("expected ErrInvalid, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.MaxStorageMBPerOrg != tc.want {
				t.Fatalf("got %d, want %d", got.MaxStorageMBPerOrg, tc.want)
			}
		})
	}
}

func TestEffectiveTracesSamplerRatioDefault(t *testing.T) {
	var nilCfg *ServiceOTel
	if got := nilCfg.EffectiveTracesSamplerRatio(EnvProduction); got != 0.1 {
		t.Fatalf("prod default = %v, want 0.1", got)
	}
	if got := nilCfg.EffectiveTracesSamplerRatio(EnvPreview); got != 0.1 {
		t.Fatalf("preview default = %v, want 0.1", got)
	}
	full := 1.0
	cfg := &ServiceOTel{TracesSamplerRatio: &full}
	if got := cfg.EffectiveTracesSamplerRatio(EnvProduction); got != 1.0 {
		t.Fatalf("explicit override = %v, want 1.0", got)
	}
}
