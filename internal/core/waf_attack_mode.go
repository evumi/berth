package core

import (
	"fmt"
	"strings"
)

// Edge Proof-of-Work Attack Mode bounds and defaults.
const (
	AttackModeMinDifficulty     = 14
	AttackModeMaxDifficulty     = 22
	AttackModeDefaultDifficulty = 18
	AttackModeMinTTLMinutes     = 5
	AttackModeMaxTTLMinutes     = 1440 // 24 hours
	AttackModeDefaultTTLMinutes = 30
	AttackModeMaxBypassPaths    = 32
	AttackModeMaxPathLen        = 256
	AttackModeMinAutoTriggerRPS = 10
	AttackModeMaxAutoTriggerRPS = 100000
)

// WAFAttackMode configures Berth Edge's zero-dependency browser SHA-256 Proof-of-Work challenge
// gate ("Under Attack Mode"). Evaluated by Berth Edge in Go before WAF inspection or app proxying,
// so toggling it never recompiles Coraza CRS and works even without the berth-waf plugin.
type WAFAttackMode struct {
	Enabled        bool     `json:"enabled"`
	Difficulty     int      `json:"difficulty,omitempty"`       // leading zero bits: 14..22 (default 18)
	TTLMinutes     int      `json:"ttl_minutes,omitempty"`      // clearance cookie TTL: 5..1440 (default 30)
	AutoTriggerRPS int      `json:"auto_trigger_rps,omitempty"` // 0 = manual only; 10..100000 req/s per ingress node auto-engages PoW for 10m
	BypassPaths    []string `json:"bypass_paths,omitempty"`     // literal path prefixes starting with "/"
	// Adaptive checks a visitor by what attack detection makes of them (AttackModeAdaptive*).
	// Enabled, which checks everyone, goes before it.
	Adaptive string `json:"adaptive,omitempty"`
}

// The values of WAFAttackMode.Adaptive. Off is stored as "".
const (
	AttackModeAdaptiveOff     = "off"
	AttackModeAdaptiveObserve = "observe" // count what would be asked, ask nothing
	AttackModeAdaptiveOn      = "on"
)

// AttackModeProfile is the compact wire profile encoded in EdgeHost.attack_mode_json.
type AttackModeProfile struct {
	Enabled        bool     `json:"enabled"`
	Difficulty     int      `json:"difficulty"`
	TTLSeconds     int      `json:"ttl_seconds"`
	AutoTriggerRPS int      `json:"auto_trigger_rps,omitempty"`
	BypassPaths    []string `json:"bypass_paths,omitempty"`
	// Adaptive is only sent together with V2.
	Adaptive string `json:"adaptive,omitempty"`
	// V2: every ingress node takes each other's challenges of any difficulty and renewable
	// clearances bound to an IPv6 /64 (Hello.edge_check_v2).
	V2 bool `json:"v2,omitempty"`
}

// EdgePoWStats aggregates Attack Mode Proof-of-Work counters across connected ingress nodes.
type EdgePoWStats struct {
	Issued            uint64 `json:"issued"`
	Passed            uint64 `json:"passed"`
	Failed            uint64 `json:"failed"`
	BlockedNonBrowser uint64 `json:"blocked_non_browser"`
	AutoTriggered     uint64 `json:"auto_triggered"`
}

// NormalizeAttackMode validates and normalizes a WAFAttackMode configuration.
func NormalizeAttackMode(a *WAFAttackMode) (*WAFAttackMode, error) {
	if a == nil {
		return nil, nil
	}
	out := *a
	if out.Difficulty == 0 {
		out.Difficulty = AttackModeDefaultDifficulty
	}
	if out.TTLMinutes == 0 {
		out.TTLMinutes = AttackModeDefaultTTLMinutes
	}
	switch out.Adaptive {
	case AttackModeAdaptiveOff:
		out.Adaptive = ""
	case "", AttackModeAdaptiveObserve, AttackModeAdaptiveOn:
	default:
		return nil, fmt.Errorf("attack_mode.adaptive must be off, observe or on: %w", ErrInvalid)
	}
	if out.Difficulty < AttackModeMinDifficulty || out.Difficulty > AttackModeMaxDifficulty {
		return nil, fmt.Errorf("attack_mode.difficulty must be between %d and %d: %w",
			AttackModeMinDifficulty, AttackModeMaxDifficulty, ErrInvalid)
	}
	if out.TTLMinutes < AttackModeMinTTLMinutes || out.TTLMinutes > AttackModeMaxTTLMinutes {
		return nil, fmt.Errorf("attack_mode.ttl_minutes must be between %d and %d: %w",
			AttackModeMinTTLMinutes, AttackModeMaxTTLMinutes, ErrInvalid)
	}
	if out.AutoTriggerRPS != 0 && (out.AutoTriggerRPS < AttackModeMinAutoTriggerRPS || out.AutoTriggerRPS > AttackModeMaxAutoTriggerRPS) {
		return nil, fmt.Errorf("attack_mode.auto_trigger_rps must be 0 or between %d and %d: %w",
			AttackModeMinAutoTriggerRPS, AttackModeMaxAutoTriggerRPS, ErrInvalid)
	}
	if len(out.BypassPaths) > AttackModeMaxBypassPaths {
		return nil, fmt.Errorf("attack_mode.bypass_paths supports at most %d paths: %w",
			AttackModeMaxBypassPaths, ErrInvalid)
	}
	if len(out.BypassPaths) > 0 {
		seen := make(map[string]bool, len(out.BypassPaths))
		paths := make([]string, 0, len(out.BypassPaths))
		for _, raw := range out.BypassPaths {
			p := strings.TrimSpace(raw)
			if p == "" {
				continue
			}
			if !strings.HasPrefix(p, "/") || p == "/" || len(p) > AttackModeMaxPathLen ||
				strings.ContainsAny(p, "\r\n\x00\\*?") || strings.Contains(p, "..") {
				return nil, fmt.Errorf("attack_mode.bypass_paths entry %q must be a non-root literal path prefix starting with '/': %w", p, ErrInvalid)
			}
			if !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
		out.BypassPaths = paths
	} else {
		out.BypassPaths = nil
	}
	return &out, nil
}

// Active reports whether the setting does anything.
func (a *WAFAttackMode) Active() bool {
	return a != nil && (a.Enabled || a.AutoTriggerRPS > 0 || a.Adaptive == AttackModeAdaptiveObserve || a.Adaptive == AttackModeAdaptiveOn)
}

// EffectiveAttackMode returns the edge profile for kind when Attack Mode is manually enabled,
// graded, or configured with an automatic RPS trigger, or nil when inactive.
func EffectiveAttackMode(s WAFSettings, kind EnvKind) *AttackModeProfile {
	e := s.Previews
	if kind == EnvProduction {
		e = s.Production
	}
	if !e.AttackMode.Active() {
		return nil
	}
	norm, err := NormalizeAttackMode(e.AttackMode)
	if err != nil || !norm.Active() {
		return nil
	}
	return &AttackModeProfile{
		Enabled:        norm.Enabled,
		Difficulty:     norm.Difficulty,
		TTLSeconds:     norm.TTLMinutes * 60,
		AutoTriggerRPS: norm.AutoTriggerRPS,
		BypassPaths:    append([]string(nil), norm.BypassPaths...),
		Adaptive:       norm.Adaptive,
	}
}
