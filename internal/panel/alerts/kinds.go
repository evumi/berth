// Package alerts evaluates org alert rules on a ticker and notifies the org's channels when a
// rule starts firing for a target and when it resolves (ARCHITECTURE "Alerts and uptime
// monitors"). Incidents are persisted, so a panel restart never repeats a notice.
package alerts

import (
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// Rule kinds.
const (
	KindCrashLoop        = "crash_loop"
	KindOOM              = "oom"
	KindHealthCheck      = "health_check"
	KindHTTP5xx          = "http_5xx"
	KindCPU              = "cpu"
	KindMemory           = "memory"
	KindAutoscaleBlocked = "autoscale_blocked"
	KindAutoscaleAtMax   = "autoscale_at_max"
	KindNodeDisk         = "node_disk"
	// Connectivity kinds (connectivity.go). node_offline and node_flapping watch the nodes'
	// control connections; edge_no_backend watches what the ingress nodes can reach.
	KindNodeOffline   = "node_offline"
	KindNodeFlapping  = "node_flapping"
	KindEdgeNoBackend = "edge_no_backend"
	// waf_ban watches the edge's automatic bans (waf.go).
	KindWAFBan         = "waf_ban"
	KindUptime         = "uptime"
	KindOTelErrorRate  = "otel_error_rate"
	KindOTelP95Latency = "otel_p95_latency"
	KindOTelDropped    = "otel_dropped"
	KindErrorNew       = "error_new"
	KindErrorSpike     = "error_spike"
	// Object storage cluster kinds (storage.go): org-wide, one target per cluster or member.
	KindStorageMemberOffline = "storage_member_offline"
	KindStorageNoQuorum      = "storage_no_quorum"
	KindStorageNoLeader      = "storage_no_leader"
	KindStorageRepair        = "storage_repair"
	KindStorageDisk          = "storage_disk"
	KindStorageAmplification = "storage_amplification"
	// Mesh control plane kinds (mesh.go): about the Headscale the nodes join through.
	KindMeshControlDown     = "mesh_control_down"
	KindMeshVersionConflict = "mesh_version_conflict"
	KindMeshCertExpiring    = "mesh_cert_expiring"
	KindMeshAPIKeyExpiring  = "mesh_api_key_expiring"
	KindMeshUpgradeFailed   = "mesh_upgrade_failed"
)

// spec describes one kind: its notification event, which parameters it uses with their
// bounds, and its built-in default.
type spec struct {
	event string
	// threshold: count (crash loop), percent, ms or days; 0 bounds mean the kind has none.
	tMin, tMax, tDefault float64
	integer              bool   // the threshold is a whole number
	unit                 string // optional explicit unit ("ms", "days"); empty uses count/percent
	wMin, wMax, wDefault int    // window in seconds; 0 bounds mean none
	wStep                int    // the window is a multiple of this many seconds; 0 means 60
	minRequests          int    // default; 0 means the kind has none
	enabled              bool   // default
	platform             bool   // only the platform admins' org has it, org-wide only
	serviceScoped        bool   // targets are services (scopes allowed)
}

var specs = map[string]spec{
	KindCrashLoop:        {event: notify.ContainerCrashLoop, tMin: 1, tMax: 100, tDefault: 3, integer: true, wMin: 60, wMax: 3600, wDefault: 300, enabled: true, serviceScoped: true},
	KindOOM:              {event: notify.ContainerOOM, wMin: 60, wMax: 86400, wDefault: 600, enabled: true, serviceScoped: true},
	KindHealthCheck:      {event: notify.HealthFailing, wMin: 60, wMax: 7200, wDefault: 180, enabled: true, serviceScoped: true},
	KindHTTP5xx:          {event: notify.HTTPErrors, tMin: 0.1, tMax: 100, tDefault: 5, wMin: 60, wMax: 3600, wDefault: 300, minRequests: 100, serviceScoped: true},
	KindCPU:              {event: notify.ServiceCPUHigh, tMin: 1, tMax: 100, tDefault: 90, wMin: 120, wMax: 7200, wDefault: 600, serviceScoped: true},
	KindMemory:           {event: notify.ServiceMemoryHigh, tMin: 1, tMax: 100, tDefault: 90, wMin: 120, wMax: 7200, wDefault: 600, serviceScoped: true},
	KindAutoscaleBlocked: {event: notify.AutoscaleBlocked, wMin: 60, wMax: 3600, wDefault: 300, enabled: true, serviceScoped: true},
	KindAutoscaleAtMax:   {event: notify.AutoscaleAtMax, wMin: 60, wMax: 7200, wDefault: 900, enabled: true, serviceScoped: true},
	KindNodeDisk:         {event: notify.NodeDiskHigh, tMin: 1, tMax: 99, tDefault: 90, platform: true},
	// The window is how long the node's control connection must be down. Short on purpose:
	// the links that hurt drop for under a minute, well inside the two-minute offline grace
	// after which the existing node.offline notice and the failover start.
	KindNodeOffline: {event: notify.NodeUnreachable, wMin: 15, wMax: 3600, wDefault: 30, wStep: 15, enabled: true, platform: true},
	// Threshold: unclean disconnects within the window.
	KindNodeFlapping: {event: notify.NodeFlapping, tMin: 2, tMax: 100, tDefault: 3, integer: true, wMin: 600, wMax: 7 * 86400, wDefault: 86400, enabled: true, platform: true},
	// The window is how long an ingress node must have had no usable backend for the service.
	KindEdgeNoBackend: {event: notify.EdgeNoBackend, wMin: 15, wMax: 3600, wDefault: 30, wStep: 15, enabled: true, serviceScoped: true},
	// Threshold: addresses banned at once. Bans exist only where enforcement was turned on.
	KindWAFBan:         {event: notify.WAFBan, tMin: 1, tMax: core.WAFMaxOrgBans, tDefault: 1, integer: true, enabled: true, serviceScoped: true},
	KindUptime:         {event: notify.UptimeDown, enabled: true, serviceScoped: true},
	KindOTelErrorRate:  {event: notify.OTelErrorRate, tMin: 0.1, tMax: 100, tDefault: 5, wMin: 60, wMax: 3600, wDefault: 300, minRequests: 20, serviceScoped: true},
	KindOTelP95Latency: {event: notify.OTelP95Latency, tMin: 50, tMax: 60000, tDefault: 1000, unit: "ms", wMin: 60, wMax: 3600, wDefault: 300, minRequests: 20, serviceScoped: true},
	KindOTelDropped:    {event: notify.OTelDropped, tMin: 1, tMax: 1_000_000, tDefault: 10, integer: true, wMin: 60, wMax: 3600, wDefault: 300, serviceScoped: true},
	KindErrorNew:       {event: notify.ErrorNew, wMin: 60, wMax: 86400, wDefault: 300, serviceScoped: true},
	KindErrorSpike:     {event: notify.ErrorSpike, tMin: 1, tMax: 1_000_000, tDefault: 50, integer: true, wMin: 60, wMax: 3600, wDefault: 300, serviceScoped: true},
	// The window is the grace period: the condition must hold that long before it fires.
	KindStorageMemberOffline: {event: notify.StorageMemberOffline, wMin: 60, wMax: 3600, wDefault: 300, enabled: true},
	KindStorageNoQuorum:      {event: notify.StorageNoQuorum, wMin: 60, wMax: 3600, wDefault: 60, enabled: true},
	KindStorageNoLeader:      {event: notify.StorageNoLeader, wMin: 60, wMax: 3600, wDefault: 120, enabled: true},
	KindStorageRepair:        {event: notify.StorageRepairLost, wMin: 60, wMax: 86400, wDefault: 600, enabled: true},
	// Threshold: the free share of the member's disk, in percent, below which it fires.
	KindStorageDisk: {event: notify.StorageDiskLow, tMin: 1, tMax: 50, tDefault: 10, wMin: 60, wMax: 3600, wDefault: 300, enabled: true},
	// Threshold: how far above the replica count the stored-to-object ratio may be, in percent.
	KindStorageAmplification: {event: notify.StorageAmplification, tMin: 10, tMax: 1000, tDefault: 50, wMin: 300, wMax: 86400, wDefault: 1800},
	// The window is how long Headscale must have been unavailable.
	KindMeshControlDown:     {event: notify.MeshControlDown, wMin: 60, wMax: 3600, wDefault: 120, enabled: true, platform: true},
	KindMeshVersionConflict: {event: notify.MeshVersionConflict, enabled: true, platform: true},
	// Threshold: the days left below which it fires.
	KindMeshCertExpiring:   {event: notify.MeshCertExpiring, tMin: 1, tMax: 60, tDefault: 14, integer: true, unit: "days", enabled: true, platform: true},
	KindMeshAPIKeyExpiring: {event: notify.MeshAPIKeyExpiring, tMin: 1, tMax: 60, tDefault: 14, integer: true, unit: "days", enabled: true, platform: true},
	KindMeshUpgradeFailed:  {event: notify.MeshUpgradeFailed, enabled: true, platform: true},
}

// Kinds lists the rule kinds in display order.
var Kinds = []string{KindCrashLoop, KindOOM, KindHealthCheck, KindEdgeNoBackend, KindUptime, KindHTTP5xx, KindWAFBan, KindCPU, KindMemory, KindAutoscaleBlocked, KindAutoscaleAtMax, KindOTelErrorRate, KindOTelP95Latency, KindOTelDropped, KindErrorNew, KindErrorSpike, KindNodeDisk, KindNodeOffline, KindNodeFlapping,
	KindMeshControlDown, KindMeshVersionConflict, KindMeshCertExpiring, KindMeshAPIKeyExpiring, KindMeshUpgradeFailed,
	KindStorageMemberOffline, KindStorageNoQuorum, KindStorageNoLeader, KindStorageRepair, KindStorageDisk, KindStorageAmplification}

// windowStep is the granularity of a kind's window in seconds.
func (s spec) windowStep() int {
	if s.wStep > 0 {
		return s.wStep
	}
	return 60
}

// Event is the notification event kind of a rule kind ("" for an unknown kind).
func Event(kind string) string { return specs[kind].event }

// Reminder intervals are 0 (off) or within these bounds.
const (
	minRepeat = 5 * 60
	maxRepeat = 7 * 24 * 3600
)

// maxEventWindow bounds how long container events are remembered (the largest window).
const maxEventWindow = 24 * time.Hour

// Defaults are the org-wide built-in rules. platform adds the node and mesh rules of the
// platform admins' org.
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
	Unit    string  `json:"unit,omitempty"` // threshold: count | percent | ms | days
	// Step: a window is a multiple of this many seconds. Absent: whole minutes.
	Step int `json:"step,omitempty"`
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
			unit := s.unit
			if unit == "" {
				unit = "percent"
				if s.integer {
					unit = "count"
				}
			}
			info.Threshold = &Bounds{Min: s.tMin, Max: s.tMax, Default: s.tDefault, Integer: s.integer, Unit: unit}
		}
		if s.wMax > 0 {
			info.Window = &Bounds{Min: float64(s.wMin), Max: float64(s.wMax), Default: float64(s.wDefault), Integer: true, Step: s.wStep}
		}
		if s.minRequests > 0 {
			info.MinRequests = &Bounds{Min: 1, Max: 1_000_000, Default: float64(s.minRequests), Integer: true}
		}
		out = append(out, info)
	}
	return out
}
