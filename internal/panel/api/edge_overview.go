package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/edgecache"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/waf"
)

// EdgeOverviewAgents is what the edge overview (docs/EDGE-OVERVIEW.md) reads from the live
// agent registry (*agentsrv.Registry). Nothing here is polled: every value comes from the
// node's Hello and heartbeats.
type EdgeOverviewAgents interface {
	Connected(nodeID string) bool
	ControlStatus(nodeID string) (agentsrv.ControlStatus, bool)
	LastHeartbeat(nodeID string) (*agentpb.Heartbeat, bool)
	GeoStatus(nodeID string) ([]byte, bool)
	HTTPRate(nodeID string) (agentsrv.HTTPRate, bool)
}

// Tri-state values of the overview: "on", "off", or "unknown" when the panel has no report
// (the node is not connected, or its agent predates the field).
const (
	edgeStateOn      = "on"
	edgeStateOff     = "off"
	edgeStateUnknown = "unknown"
)

type edgeOverview struct {
	Totals edgeOverviewTotals `json:"totals"`
	Cache  edgeOverviewCache  `json:"cache"`
	// WAF and Geo are the platform settings the per-node rows are read against. Null when
	// the panel runs without that manager.
	WAF   *edgeOverviewWAFPlatform `json:"waf"`
	Geo   *edgeOverviewGeoPlatform `json:"geo"`
	Nodes []edgeOverviewNode       `json:"nodes"`
}

type edgeOverviewTotals struct {
	Ingress    int `json:"ingress"`    // nodes serving ingress
	Activating int `json:"activating"` // nodes being promoted (ingress_phase set, not failed)
	Failed     int `json:"failed"`     // promotions that failed
	Connected  int `json:"connected"`  // listed nodes with a live control stream
}

// edgeOverviewCache sums the response caches of the connected ingress nodes that report one
// (the same nodes the cache tab lists). The limits are the platform setting times those nodes.
type edgeOverviewCache struct {
	Settings         core.EdgeCachePlatform `json:"settings"`
	Nodes            int                    `json:"nodes"`
	Entries          int64                  `json:"entries"`
	MemoryBytes      int64                  `json:"memory_bytes"`
	DiskBytes        int64                  `json:"disk_bytes"`
	MemoryLimitBytes int64                  `json:"memory_limit_bytes"`
	DiskLimitBytes   int64                  `json:"disk_limit_bytes"`
}

type edgeOverviewWAFPlatform struct {
	Enabled bool `json:"enabled"`
}

type edgeOverviewGeoPlatform struct {
	Enabled         bool   `json:"enabled"`
	State           string `json:"state"`
	DatabaseVersion string `json:"database_version"`
	Error           string `json:"error,omitempty"`
}

type edgeOverviewNode struct {
	Node         string `json:"node"`
	Name         string `json:"name"`
	Version      string `json:"version"`
	Connected    bool   `json:"connected"`
	Ingress      bool   `json:"ingress"`
	IngressPhase string `json:"ingress_phase,omitempty"`
	IngressError string `json:"ingress_error,omitempty"`
	// Edge is the edge proxy as the last heartbeat reported it. Null: no report.
	Edge *edgeOverviewEdge `json:"edge"`
	// Control is the live control stream (agentsrv.ControlStatus). Null: not connected.
	Control     *agentsrv.ControlStatus `json:"control"`
	HTTP3       string                  `json:"http3"`
	Compression string                  `json:"compression"`
	// Cache is the node's response cache (as GET /nodes edge_cache). Null: no report.
	Cache *agentsrv.EdgeCacheStatus `json:"cache"`
	WAF   *edgeOverviewWAF          `json:"waf"`
	Geo   *edgeOverviewGeo          `json:"geo"`
	HTTP  *agentsrv.HTTPRate        `json:"http"`
}

type edgeOverviewEdge struct {
	Running bool   `json:"running"`
	Port    int    `json:"port"`
	Error   string `json:"error,omitempty"`
}

// edgeOverviewWAF is the node's row of the WAF view (state and error already classified
// there) with the rolling block count and profile count the agent reports. Blocked24h and
// Profiles are null for an agent that predates them.
type edgeOverviewWAF struct {
	State           string  `json:"state"`
	Version         string  `json:"version"`
	Error           string  `json:"error,omitempty"`
	Blocked         uint64  `json:"blocked"`
	Blocked24h      *uint64 `json:"blocked_24h"`
	Profiles        *int    `json:"profiles"`
	DroppedProfiles int     `json:"dropped_profiles"`
}

// edgeOverviewGeo is the node's row of the geo view (state classified there) with the
// database age. LoadedAt and AgeSeconds are null unless the database is ready on an agent
// that reports when it loaded it.
type edgeOverviewGeo struct {
	State      string     `json:"state"`
	Version    string     `json:"version"`
	Revision   string     `json:"revision"`
	Error      string     `json:"error,omitempty"`
	Bytes      int64      `json:"bytes"`
	Database   string     `json:"database,omitempty"` // the monthly release served ("dbip-city-lite-2026-12")
	City       bool       `json:"city,omitempty"`
	LoadedAt   *time.Time `json:"loaded_at"`
	AgeSeconds *int64     `json:"age_seconds"`
}

// edgeOverviewRow: the overview lists the nodes that serve ingress or were asked to.
func edgeOverviewRow(n core.Node) bool { return n.Ingress || n.IngressPhase != "" }

// assembleEdgeOverview builds the overview from the node list and the views the plugin pages
// already use (nil views: that manager is not configured). It classifies nothing itself: the
// control path comes from the registry, the WAF and geo states from their managers.
func assembleEdgeOverview(nodes []core.Node, agents EdgeOverviewAgents, cache *edgecache.View, wv *waf.View, gv *georouting.View, now time.Time) edgeOverview {
	out := edgeOverview{Nodes: []edgeOverviewNode{}}
	cacheByNode := map[string]agentsrv.EdgeCacheStatus{}
	if cache != nil {
		out.Cache.Settings = cache.Settings
		out.Cache.Nodes = len(cache.Nodes)
		for _, c := range cache.Nodes {
			cacheByNode[c.Node] = c.EdgeCacheStatus
			out.Cache.Entries += c.Entries
			out.Cache.MemoryBytes += c.MemoryBytes
			out.Cache.DiskBytes += c.DiskBytes
		}
		out.Cache.MemoryLimitBytes = int64(cache.Settings.MemoryMB) << 20 * int64(len(cache.Nodes))
		out.Cache.DiskLimitBytes = int64(cache.Settings.DiskMB) << 20 * int64(len(cache.Nodes))
	}
	wafByNode := map[string]core.WAFPluginStatus{}
	if wv != nil {
		out.WAF = &edgeOverviewWAFPlatform{Enabled: wv.Settings.Enabled}
		for _, n := range wv.Nodes {
			wafByNode[n.Node] = n.WAFPluginStatus
		}
	}
	geoByNode := map[string]core.GeoStatus{}
	if gv != nil {
		out.Geo = &edgeOverviewGeoPlatform{Enabled: gv.Settings.Enabled, State: gv.State, DatabaseVersion: gv.DatabaseVersion, Error: gv.Error}
		for _, n := range gv.Nodes {
			geoByNode[n.Node] = n.GeoStatus
		}
	}
	for _, n := range nodes {
		if !edgeOverviewRow(n) {
			continue
		}
		switch {
		case n.Ingress:
			out.Totals.Ingress++
		case n.PreparingIngress():
			out.Totals.Activating++
		default:
			out.Totals.Failed++
		}
		row := edgeOverviewNode{Node: n.ID, Name: n.Name, Version: n.Version, Ingress: n.Ingress, IngressPhase: n.IngressPhase, IngressError: n.IngressError,
			HTTP3: edgeStateUnknown, Compression: edgeStateUnknown}
		row.Connected = agents.Connected(n.ID)
		if row.Connected {
			out.Totals.Connected++
		}
		if c, ok := agents.ControlStatus(n.ID); ok {
			row.Control = &c
		}
		if hb, ok := agents.LastHeartbeat(n.ID); ok && row.Connected {
			if e := hb.GetEdge(); e != nil {
				row.Edge = &edgeOverviewEdge{Running: e.GetRunning(), Port: int(e.GetPort()), Error: e.GetError()}
				if e.Http3 != nil {
					row.HTTP3 = onOff(e.GetHttp3())
				}
			}
		}
		if row.Connected && n.Ingress {
			// The node holds the table the panel renders, every router of which compresses.
			row.Compression = onOff(routing.CompressionEnabled)
		}
		if c, ok := cacheByNode[n.ID]; ok {
			row.Cache = &c
		}
		if s, ok := wafByNode[n.ID]; ok {
			row.WAF = &edgeOverviewWAF{State: s.State, Version: s.Version, Error: s.Error, Blocked: s.Blocked, Blocked24h: s.Blocked24h, Profiles: s.Profiles, DroppedProfiles: len(s.DroppedProfiles)}
		}
		if s, ok := geoByNode[n.ID]; ok {
			g := &edgeOverviewGeo{State: s.State, Version: s.Version, Revision: s.Revision, Error: s.Error, Bytes: s.Bytes, Database: s.Database, City: s.City}
			if s.State == "ready" {
				if raw, ok := agents.GeoStatus(n.ID); ok {
					var rep struct {
						LoadedAtUnix int64 `json:"loaded_at_unix"`
					}
					if json.Unmarshal(raw, &rep) == nil && rep.LoadedAtUnix > 0 {
						at := time.Unix(rep.LoadedAtUnix, 0).UTC()
						age := max(int64(now.Sub(at).Seconds()), 0)
						g.LoadedAt, g.AgeSeconds = &at, &age
					}
				}
			}
			row.Geo = g
		}
		if r, ok := agents.HTTPRate(n.ID); ok {
			row.HTTP = &r
		}
		out.Nodes = append(out.Nodes, row)
	}
	return out
}

func onOff(b bool) string {
	if b {
		return edgeStateOn
	}
	return edgeStateOff
}

func (s *server) getEdgeOverview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.EdgeAgents == nil {
		s.writeError(w, r, unavailable("edge overview"))
		return
	}
	ctx := r.Context()
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var cache *edgecache.View
	if s.d.EdgeCache != nil {
		if cache, err = s.d.EdgeCache.View(ctx); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	var wv *waf.View
	if s.d.WAF != nil {
		if wv, err = s.d.WAF.View(ctx); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	var gv *georouting.View
	if s.d.Geo != nil {
		if gv, err = s.d.Geo.View(ctx); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, assembleEdgeOverview(nodes, s.d.EdgeAgents, cache, wv, gv, s.now()))
}
