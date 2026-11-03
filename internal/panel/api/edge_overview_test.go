package api

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/edgecache"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/waf"
	"google.golang.org/protobuf/proto"
)

// fakeEdgeAgents stands in for the registry: a node is connected when it has a heartbeat.
// The control path is what the registry would compute for the peer address, so the test
// checks that the overview carries the registry's classification, not its own.
type fakeEdgeAgents struct {
	heartbeats map[string]*agentpb.Heartbeat
	remote     map[string]string
	geo        map[string][]byte
	rates      map[string]agentsrv.HTTPRate
}

func (f fakeEdgeAgents) Connected(id string) bool { return f.heartbeats[id] != nil }
func (f fakeEdgeAgents) ControlStatus(id string) (agentsrv.ControlStatus, bool) {
	r, ok := f.remote[id]
	if !ok || !f.Connected(id) {
		return agentsrv.ControlStatus{}, false
	}
	return agentsrv.ControlStatus{Path: agentsrv.ControlPathOf(r), RemoteAddr: r}, true
}
func (f fakeEdgeAgents) LastHeartbeat(id string) (*agentpb.Heartbeat, bool) {
	hb, ok := f.heartbeats[id]
	return hb, ok
}
func (f fakeEdgeAgents) GeoStatus(id string) ([]byte, bool) {
	b, ok := f.geo[id]
	return b, ok
}
func (f fakeEdgeAgents) HTTPRate(id string) (agentsrv.HTTPRate, bool) {
	r, ok := f.rates[id]
	return r, ok
}

func TestAssembleEdgeOverview(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	loaded := now.Add(-36 * time.Hour)
	nodes := []core.Node{
		{ID: "new", Name: "tokyo-1", Version: "0.5.0", Ingress: true},
		{ID: "old", Name: "osaka-1", Version: "0.4.0", Ingress: true},
		{ID: "off", Name: "singapore-1", Version: "0.4.2", Ingress: true},
		{ID: "prep", Name: "frankfurt-1", IngressPhase: "preparing"},
		{ID: "bad", Name: "paris-1", IngressPhase: "failed", IngressError: "ports busy"},
		{ID: "worker", Name: "home-nas"},
	}
	blocks, profiles := uint64(7), 3
	agents := fakeEdgeAgents{
		heartbeats: map[string]*agentpb.Heartbeat{
			"new":  {Edge: &agentpb.EdgeStatus{Running: true, Port: 8090, Http3: proto.Bool(true), Cache: &agentpb.EdgeCacheStatus{Enabled: true}}},
			"old":  {Edge: &agentpb.EdgeStatus{Running: false, Port: 8090, Error: "port busy"}},
			"prep": {},
		},
		remote: map[string]string{"new": "100.64.0.5:41000", "old": "203.0.113.9:5000", "off": "100.64.0.9:1"},
		geo: map[string][]byte{
			"new": []byte(`{"state":"ready","version":"v1","revision":"r2","bytes":4096,"loaded_at_unix":` + strconv.FormatInt(loaded.Unix(), 10) + `}`),
			"old": []byte(`{"state":"ready","version":"v1","revision":"r2","bytes":4096}`),
		},
		rates: map[string]agentsrv.HTTPRate{"new": {RequestsPerSecond: 12.5, At: now}},
	}
	cache := &edgecache.View{Settings: core.EdgeCachePlatform{Enabled: true, MemoryMB: 256, DiskMB: 2048, MaxObjectMB: 8}, Nodes: []edgecache.NodeStatus{
		{Node: "new", Name: "tokyo-1", EdgeCacheStatus: agentsrv.EdgeCacheStatus{Enabled: true, Hits: 9, Misses: 1, Entries: 40, MemoryBytes: 1 << 20, DiskBytes: 3 << 20, Hosts: []agentsrv.EdgeCacheHost{}}},
	}}
	wv := &waf.View{Settings: core.WAFPlatform{Enabled: true}, Nodes: []waf.NodeStatus{
		{Node: "new", WAFPluginStatus: core.WAFPluginStatus{State: "running", Version: "0.5.0", Blocked: 100, Blocked24h: &blocks, Profiles: &profiles, DroppedProfiles: []string{"p9"}}},
		{Node: "old", WAFPluginStatus: core.WAFPluginStatus{State: "running", Version: "0.4.0", Blocked: 5}},
		{Node: "off", WAFPluginStatus: core.WAFPluginStatus{State: "offline"}},
		{Node: "prep", WAFPluginStatus: core.WAFPluginStatus{State: "failed", Error: "download failed"}},
	}}
	gv := &georouting.View{Settings: core.GeoPlatform{Enabled: true, Revision: "r2"}, State: "active", DatabaseVersion: "v1", Nodes: []georouting.NodeStatus{
		{Node: "new", GeoStatus: core.GeoStatus{State: "ready", Version: "v1", Revision: "r2", Bytes: 4096}},
		{Node: "old", GeoStatus: core.GeoStatus{State: "ready", Version: "v1", Revision: "r2", Bytes: 4096}},
		{Node: "off", GeoStatus: core.GeoStatus{State: "offline"}},
	}}
	v := assembleEdgeOverview(nodes, agents, cache, wv, gv, now)

	if v.Totals != (edgeOverviewTotals{Ingress: 3, Activating: 1, Failed: 1, Connected: 3}) {
		t.Fatalf("totals %+v", v.Totals)
	}
	if len(v.Nodes) != 5 || v.Nodes[4].Node != "bad" {
		t.Fatalf("rows %+v", v.Nodes)
	}
	if v.Cache.Nodes != 1 || v.Cache.Entries != 40 || v.Cache.MemoryBytes != 1<<20 || v.Cache.DiskBytes != 3<<20 || v.Cache.MemoryLimitBytes != 256<<20 || v.Cache.DiskLimitBytes != 2048<<20 {
		t.Fatalf("cache totals %+v", v.Cache)
	}
	if v.WAF == nil || !v.WAF.Enabled || v.Geo == nil || v.Geo.State != "active" || v.Geo.DatabaseVersion != "v1" {
		t.Fatalf("platform %+v %+v", v.WAF, v.Geo)
	}
	byID := map[string]edgeOverviewNode{}
	for _, n := range v.Nodes {
		byID[n.Node] = n
	}

	// A current agent: everything known.
	n := byID["new"]
	if !n.Connected || n.Edge == nil || !n.Edge.Running || n.Edge.Port != 8090 || n.HTTP3 != "on" || n.Compression != "on" {
		t.Fatalf("new %+v edge %+v", n, n.Edge)
	}
	if n.Control == nil || n.Control.Path != "mesh" || n.Control.RemoteAddr != "100.64.0.5:41000" {
		t.Fatalf("new control %+v", n.Control)
	}
	if n.Cache == nil || n.Cache.Hits != 9 || n.WAF == nil || n.WAF.Blocked24h == nil || *n.WAF.Blocked24h != 7 || *n.WAF.Profiles != 3 || n.WAF.DroppedProfiles != 1 {
		t.Fatalf("new cache/waf %+v %+v", n.Cache, n.WAF)
	}
	if n.Geo == nil || n.Geo.State != "ready" || n.Geo.LoadedAt == nil || !n.Geo.LoadedAt.Equal(loaded) || n.Geo.AgeSeconds == nil || *n.Geo.AgeSeconds != 36*3600 {
		t.Fatalf("new geo %+v", n.Geo)
	}
	if n.HTTP == nil || n.HTTP.RequestsPerSecond != 12.5 {
		t.Fatalf("new http %+v", n.HTTP)
	}

	// An older agent: connected, but the fields it never sends are unknown, not zero.
	o := byID["old"]
	if !o.Connected || o.Edge == nil || o.Edge.Running || o.Edge.Error != "port busy" || o.HTTP3 != "unknown" || o.Compression != "on" {
		t.Fatalf("old %+v edge %+v", o, o.Edge)
	}
	if o.Control == nil || o.Control.Path != "public" {
		t.Fatalf("old control %+v", o.Control)
	}
	if o.Cache != nil || o.WAF == nil || o.WAF.Blocked != 5 || o.WAF.Blocked24h != nil || o.WAF.Profiles != nil {
		t.Fatalf("old cache/waf %+v %+v", o.Cache, o.WAF)
	}
	if o.Geo == nil || o.Geo.State != "ready" || o.Geo.LoadedAt != nil || o.Geo.AgeSeconds != nil || o.HTTP != nil {
		t.Fatalf("old geo/http %+v %+v", o.Geo, o.HTTP)
	}

	// A disconnected ingress node: nothing live, and no control row even with a stale peer.
	f := byID["off"]
	if f.Connected || f.Edge != nil || f.Control != nil || f.HTTP3 != "unknown" || f.Compression != "unknown" || f.Cache != nil || f.HTTP != nil {
		t.Fatalf("off %+v", f)
	}
	if f.WAF == nil || f.WAF.State != "offline" || f.Geo == nil || f.Geo.State != "offline" {
		t.Fatalf("off waf/geo %+v %+v", f.WAF, f.Geo)
	}

	// Being promoted: connected, listed, no edge table yet so compression is unknown.
	p := byID["prep"]
	if !p.Connected || p.Ingress || p.IngressPhase != "preparing" || p.Compression != "unknown" || p.WAF == nil || p.WAF.State != "failed" || p.Geo != nil {
		t.Fatalf("prep %+v", p)
	}
	if b := byID["bad"]; b.IngressError != "ports busy" || b.Connected {
		t.Fatalf("bad %+v", b)
	}

	// Without the plugin managers the platform blocks are null and the rows carry no plugin
	// data, but the node list and the control stream are still there.
	bare := assembleEdgeOverview(nodes, agents, nil, nil, nil, now)
	if bare.WAF != nil || bare.Geo != nil || bare.Cache.Nodes != 0 || bare.Nodes[0].WAF != nil || bare.Nodes[0].Geo != nil || bare.Nodes[0].Cache != nil || bare.Nodes[0].Control == nil {
		t.Fatalf("bare %+v", bare)
	}
	// The JSON contract: unknown tri-states are strings, missing blocks are null.
	b, _ := json.Marshal(v)
	var raw struct {
		Nodes []map[string]json.RawMessage `json:"nodes"`
	}
	must(t, json.Unmarshal(b, &raw))
	if string(raw.Nodes[1]["http3"]) != `"unknown"` || string(raw.Nodes[1]["cache"]) != "null" {
		t.Fatalf("json %s", raw.Nodes[1])
	}
	var oldWAF map[string]json.RawMessage
	must(t, json.Unmarshal(raw.Nodes[1]["waf"], &oldWAF))
	if string(oldWAF["blocked_24h"]) != "null" || string(oldWAF["profiles"]) != "null" {
		t.Fatalf("old waf json %s", raw.Nodes[1]["waf"])
	}
}

func TestEdgeOverviewEndpoint(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	member := h.login("member@example.com", "member password")
	member.must(403, "GET", "/platform/edge/overview", nil, nil)
	w.owner.must(503, "GET", "/platform/edge/overview", nil, nil)
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "n-edge", Name: "edge-1", Ingress: true, Version: "0.5.0"}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "n-work", Name: "work-1"}))
	h.s.d.EdgeAgents = fakeEdgeAgents{heartbeats: map[string]*agentpb.Heartbeat{"n-edge": {Edge: &agentpb.EdgeStatus{Running: true, Port: 8090}}}, remote: map[string]string{"n-edge": "100.64.0.3:9"}}
	h.s.d.EdgeCache = edgecache.New(edgecache.Config{Store: h.db})
	var v struct {
		Totals edgeOverviewTotals `json:"totals"`
		Cache  edgeOverviewCache  `json:"cache"`
		WAF    *json.RawMessage   `json:"waf"`
		Nodes  []edgeOverviewNode `json:"nodes"`
	}
	r := w.owner.must(200, "GET", "/platform/edge/overview", nil, &v)
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control %q", r.header.Get("Cache-Control"))
	}
	if v.Totals.Ingress != 1 || v.Totals.Connected != 1 || len(v.Nodes) != 1 || v.Nodes[0].Node != "n-edge" || v.Nodes[0].HTTP3 != "unknown" || v.Nodes[0].Compression != "on" {
		t.Fatalf("overview %+v", v)
	}
	if v.Cache.Settings.MemoryMB != 256 || v.Cache.Nodes != 0 || v.WAF != nil {
		t.Fatalf("cache/waf %+v %v", v.Cache, v.WAF)
	}
}
