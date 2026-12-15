package core

import (
	"errors"
	"testing"
)

func TestNormalizeScaleToZero(t *testing.T) {
	if got, err := NormalizeScaleToZero(nil); err != nil || got != nil {
		t.Fatalf("nil: got %+v, %v", got, err)
	}
	got, err := NormalizeScaleToZero(&ScaleToZero{Enabled: true})
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if got.IdleMinutes != ScaleToZeroDefaultIdleMinutes || got.WakeTimeoutSecs != ScaleToZeroDefaultWakeTimeout {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	for _, tc := range []ScaleToZero{
		{Enabled: true, IdleMinutes: 1},
		{Enabled: true, IdleMinutes: ScaleToZeroMaxIdleMinutes + 1},
		{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: 2},
		{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: ScaleToZeroMaxWakeTimeout + 1},
	} {
		if _, err := NormalizeScaleToZero(&tc); !errors.Is(err, ErrInvalid) {
			t.Errorf("want ErrInvalid for %+v, got %v", tc, err)
		}
	}
}

func TestValidateServiceScaleToZero(t *testing.T) {
	base := func() Service {
		return Service{
			Kind:        ServiceHTTP,
			Public:      true,
			Port:        8080,
			ScaleToZero: &ScaleToZero{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: 30},
		}
	}
	s := base()
	if err := ValidateServiceScaleToZero(&s); err != nil {
		t.Fatalf("eligible service rejected: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Service)
	}{
		{"private", func(s *Service) { s.Public = false }},
		{"no port", func(s *Service) { s.Port = 0 }},
		{"database", func(s *Service) { s.Source.Type = SourceDatabase }},
		{"background", func(s *Service) { s.Kind = ServiceBackground }},
		{"grpc", func(s *Service) { s.Kind = ServiceGRPC }},
		{"static", func(s *Service) { s.Kind = ServiceKindStatic }},
		{"stateful", func(s *Service) { s.Stateful = true }},
		{"volumes", func(s *Service) { s.Volumes = []Volume{{Name: "data", MountPath: "/data"}} }},
		{"duckdb", func(s *Service) { s.DuckDB = &DuckDB{MountPath: "/data"} }},
		{"platform", func(s *Service) { s.Platform = PlatformValkey }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			tc.mut(&s)
			if err := ValidateServiceScaleToZero(&s); !errors.Is(err, ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
}
