// Package alerts evaluates org alert rules on a ticker and notifies the org's channels when a
// rule starts firing for a target and when it resolves (ARCHITECTURE "Alerts and uptime
// monitors"). Incidents are persisted, so a panel restart never repeats a notice.
package alerts

import (
	"time"

	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// Rule kinds.
const (
	KindCrashLoop   = "crash_loop"
	KindOOM         = "oom"
	KindHealthCheck = "health_check"
	KindHTTP5xx     = "http_5xx"
	KindCPU         = "cpu"
	KindMemory      = "memory"
	KindNodeDisk    = "node_disk"
	KindUptime      = "uptime"
)

// spec describes one kind: its notification event, which parameters it uses with their
// bounds, and its built-in default.
type spec struct {
	event string
	// threshold: count (crash loop) or percent; 0 bounds mean the kind has none.
	tMin, tMax, tDefault float64
	integer              bool // the threshold is a count
	wMin, wMax, wDefault int  // window in seconds; 0 bounds mean none
	minRequests          int  // default; 0 means the kind has none
	enabled              bool // default
	platform             bool // only the platform admins' org has it, org-wide only
	serviceScoped        bool // targets are services (scopes allowed)
}

var specs = map[string]spec{
	KindCrashLoop:   {event: notify.ContainerCrashLoop, tMin: 1, tMax: 100, tDefault: 3, integer: true, wMin: 60, wMax: 3600, wDefault: 300, enabled: true, serviceScoped: true},
	KindOOM:         {event: notify.ContainerOOM, wMin: 60, wMax: 86400, wDefault: 600, enabled: true, serviceScoped: true},
	KindHealthCheck: {event: notify.HealthFailing, wMin: 60, wMax: 7200, wDefault: 180, enabled: true, serviceScoped: true},
	KindHTTP5xx:     {event: notify.HTTPErrors, tMin: 0.1, tMax: 100, tDefault: 5, wMin: 60, wMax: 3600, wDefault: 300, minRequests: 100, serviceScoped: true},
	KindCPU:         {event: notify.ServiceCPUHigh, tMin: 1, tMax: 100, tDefault: 90, wMin: 120, wMax: 7200, wDefault: 600, serviceScoped: true},
	KindMemory:      {event: notify.ServiceMemoryHigh, tMin: 1, tMax: 100, tDefault: 90, wMin: 120, wMax: 7200, wDefault: 600, serviceScoped: true},
	KindNodeDisk:    {event: notify.NodeDiskHigh, tMin: 1, tMax: 99, tDefault: 90, platform: true},
	KindUptime:      {event: notify.UptimeDown, enabled: true, serviceScoped: true},
}

// Kinds lists the rule kinds in display order.
var Kinds = []string{KindCrashLoop, KindOOM, KindHealthCheck, KindUptime, KindHTTP5xx, KindCPU, KindMemory, KindNodeDisk}

// Event is the notification event kind of a rule kind ("" for an unknown kind).
func Event(kind string) string { return specs[kind].event }

// Reminder intervals are 0 (off) or within these bounds.
const (
	minRepeat = 5 * 60
	maxRepeat = 7 * 24 * 3600
)

// maxEventWindow bounds how long container events are remembered (the largest window).
const maxEventWindow = 24 * time.Hour

// Defaults are the org-wide built-in rules. platform adds the node rules of the platform
// admins' org.
func Defaults(platform bool) []store.AlertRule {
	var out []store.AlertRule
	for _, k := range Kinds {
		s := specs[k]
		if s.platform && !platform {
			continue
		}
		out = append(out, store.AlertRule{Kind: k, Enabled: s.enabled, Builtin: true, Threshold: s.tDefault,
			WindowSeconds: s.wDefault, MinRequests: s.minRequests})
	}
	return out
}

// Bounds is a parameter's range and default.
type Bounds struct {
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	Default float64 `json:"default"`
	Integer bool    `json:"integer,omitempty"`
	Unit    string  `json:"unit,omitempty"` // threshold: count | percent
}

// KindInfo describes a rule kind for clients (GET .../alerts/kinds).
type KindInfo struct {
	Kind           string  `json:"kind"`
	Event          string  `json:"event"`
	Threshold      *Bounds `json:"threshold"`
	Window         *Bounds `json:"window"`
	MinRequests    *Bounds `json:"min_requests"`
	DefaultEnabled bool    `json:"default_enabled"`
	Scopable       bool    `json:"scopable"`
}

// KindInfos lists the kinds an org has, in display order.
func KindInfos(platform bool) []KindInfo {
	var out []KindInfo
	for _, k := range Kinds {
		s := specs[k]
		if s.platform && !platform {
			continue
		}
		info := KindInfo{Kind: k, Event: s.event, DefaultEnabled: s.enabled, Scopable: s.serviceScoped}
		if s.tMax > 0 {
			unit := "percent"
			if s.integer {
				unit = "count"
			}
			info.Threshold = &Bounds{Min: s.tMin, Max: s.tMax, Default: s.tDefault, Integer: s.integer, Unit: unit}
		}
		if s.wMax > 0 {
			info.Window = &Bounds{Min: float64(s.wMin), Max: float64(s.wMax), Default: float64(s.wDefault), Integer: true}
		}
		if s.minRequests > 0 {
			info.MinRequests = &Bounds{Min: 1, Max: 1_000_000, Default: float64(s.minRequests), Integer: true}
		}
		out = append(out, info)
	}
	return out
}
