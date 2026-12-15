package core

import "fmt"

// TriggerWake is the Deployment.Trigger of a zero-rebuild wake deployment for a sleeping
// preview environment or Scale-to-Zero service.
const TriggerWake = "wake"

// Scale-to-Zero validation bounds and defaults.
const (
	ScaleToZeroMinIdleMinutes     = 5
	ScaleToZeroMaxIdleMinutes     = 10080 // 7 days
	ScaleToZeroDefaultIdleMinutes = 30
	ScaleToZeroMinWakeTimeout     = 5
	ScaleToZeroMaxWakeTimeout     = 120
	ScaleToZeroDefaultWakeTimeout = 30
)

// ScaleToZero configures automatic idle sleep and on-demand HTTP wake for a stateless HTTP service.
type ScaleToZero struct {
	Enabled         bool `json:"enabled"`
	IdleMinutes     int  `json:"idle_minutes,omitempty"`
	WakeTimeoutSecs int  `json:"wake_timeout_secs,omitempty"`
}

// NormalizeScaleToZero validates and fills defaults on s. Nil or disabled returns nil when
// unset; disabled configurations are preserved with normalized defaults so UI toggles keep values.
func NormalizeScaleToZero(s *ScaleToZero) (*ScaleToZero, error) {
	if s == nil {
		return nil, nil
	}
	out := *s
	if out.IdleMinutes == 0 {
		out.IdleMinutes = ScaleToZeroDefaultIdleMinutes
	}
	if out.WakeTimeoutSecs == 0 {
		out.WakeTimeoutSecs = ScaleToZeroDefaultWakeTimeout
	}
	if out.IdleMinutes < ScaleToZeroMinIdleMinutes || out.IdleMinutes > ScaleToZeroMaxIdleMinutes {
		return nil, fmt.Errorf("scale_to_zero.idle_minutes must be between %d and %d: %w",
			ScaleToZeroMinIdleMinutes, ScaleToZeroMaxIdleMinutes, ErrInvalid)
	}
	if out.WakeTimeoutSecs < ScaleToZeroMinWakeTimeout || out.WakeTimeoutSecs > ScaleToZeroMaxWakeTimeout {
		return nil, fmt.Errorf("scale_to_zero.wake_timeout_secs must be between %d and %d: %w",
			ScaleToZeroMinWakeTimeout, ScaleToZeroMaxWakeTimeout, ErrInvalid)
	}
	return &out, nil
}

// ValidateServiceScaleToZero enforces that Scale-to-Zero is only enabled on eligible stateless,
// public HTTP application services.
func ValidateServiceScaleToZero(svc *Service) error {
	if svc == nil || svc.ScaleToZero == nil || !svc.ScaleToZero.Enabled {
		return nil
	}
	if svc.Platform != "" {
		return fmt.Errorf("platform-managed services cannot enable scale_to_zero: %w", ErrInvalid)
	}
	if svc.Source.Type == SourceDatabase {
		return fmt.Errorf("database services cannot enable scale_to_zero: %w", ErrInvalid)
	}
	kind := svc.Kind
	if kind == "" {
		kind = ServiceHTTP
	}
	if kind != ServiceHTTP {
		return fmt.Errorf("scale_to_zero is only supported for http services: %w", ErrInvalid)
	}
	if !svc.Public || svc.Port <= 0 {
		return fmt.Errorf("scale_to_zero requires a public http service with an exposed port: %w", ErrInvalid)
	}
	if svc.Stateful || len(svc.Volumes) > 0 || svc.DuckDB != nil {
		return fmt.Errorf("scale_to_zero is only supported for stateless services without persistent volumes: %w", ErrInvalid)
	}
	return nil
}

// ScaleToZeroActive reports whether svc currently has Scale-to-Zero enabled and is eligible.
func (s *Service) ScaleToZeroActive() bool {
	return s != nil && s.ScaleToZero != nil && s.ScaleToZero.Enabled && ValidateServiceScaleToZero(s) == nil
}
