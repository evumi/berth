package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/edgecache"
)

type fakeNodeCache map[string]agentsrv.EdgeCacheStatus

func (f fakeNodeCache) EdgeCacheStatus(id string) (agentsrv.EdgeCacheStatus, bool) {
	s, ok := f[id]
	return s, ok
}

func TestPlatformEdgeCache(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.EdgeCache = edgecache.New(edgecache.Config{Store: h.db})
	ctx := context.Background()
	member := h.login("member@example.com", "member password")
	member.must(403, "GET", "/platform/edge-cache", nil, nil)
	member.must(403, "PUT", "/platform/edge-cache", map[string]any{"enabled": false}, nil)
	var v edgecache.View
	w.owner.must(200, "GET", "/platform/edge-cache", nil, &v)
	if !v.Settings.Enabled || v.Settings.MemoryMB != 256 || v.Settings.DiskMB != 2048 || v.Settings.MaxObjectMB != 8 || v.Nodes == nil {
		t.Fatalf("defaults %+v", v)
	}
	w.owner.must(422, "PUT", "/platform/edge-cache", map[string]any{"enabled": true, "memory_mb": 1, "disk_mb": 0, "max_object_mb": 8}, nil)
	w.owner.must(200, "PUT", "/platform/edge-cache", map[string]any{"enabled": false, "memory_mb": 128, "disk_mb": 0, "max_object_mb": 4}, &v)
	if v.Settings.Enabled || v.Settings.MemoryMB != 128 || v.Settings.DiskMB != 0 || v.Settings.MaxObjectMB != 4 {
		t.Fatalf("saved %+v", v)
	}
	raw, err := h.db.System().SystemSetting(ctx, edgecache.SettingKey)
	must(t, err)
	var saved core.EdgeCachePlatform
	must(t, json.Unmarshal(raw, &saved))
	if saved.Enabled || saved.MemoryMB != 128 {
		t.Fatalf("persisted %+v", saved)
	}
}

func TestServiceEdgeCacheScopedAndPurge(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.EdgeCache = edgecache.New(edgecache.Config{Store: h.db})
	ctx := context.Background()
	svc := &core.Service{ID: "cache-web", ProjectID: w.project, Public: true, Port: 3000, Source: core.Source{Type: core.SourceImage}}
	must(t, h.db.Org(w.orgA).CreateService(ctx, svc))
	for _, hn := range []string{"cache-a.example.net", "cache-b.example.net"} {
		must(t, h.db.Org(w.orgA).CreateDomain(ctx, &core.Domain{ID: "dom-" + hn, OrgID: w.orgA, ServiceID: svc.ID, EnvironmentID: w.prod, Hostname: hn}))
	}
	user, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	must(t, err)
	must(t, h.db.System().CreateOrg(ctx, &core.Org{ID: "cache-other", Name: "Other", Slug: "cacheother"}, user.ID, &core.OrgKey{WrappedDEK: []byte("test"), KEKVersion: 1}))
	path := "/orgs/" + w.orgA + "/services/" + svc.ID + "/cache"
	var v edgecache.ServiceView
	w.owner.must(200, "GET", path, nil, &v)
	if v.Settings.Off || !v.PlatformEnabled {
		t.Fatalf("default %+v", v)
	}
	w.owner.must(200, "PUT", path, map[string]bool{"off": true}, &v)
	if !v.Settings.Off {
		t.Fatalf("off %+v", v)
	}
	other := "/orgs/cache-other/services/" + svc.ID + "/cache"
	w.owner.must(404, "GET", other, nil, nil)
	w.owner.must(404, "PUT", other, map[string]bool{"off": false}, nil)
	w.owner.must(404, "POST", other+"/purge", map[string]string{"prefix": "/"}, nil)
	w.owner.must(422, "POST", path+"/purge", map[string]string{"prefix": "img/"}, nil)
	var res struct {
		Accepted bool `json:"accepted"`
		Hosts    int  `json:"hosts"`
	}
	w.owner.must(202, "POST", path+"/purge", map[string]string{"prefix": "/img/"}, &res)
	if !res.Accepted || res.Hosts != 2 {
		t.Fatalf("purge %+v", res)
	}
	w.owner.must(202, "POST", path+"/purge", nil, &res)
	if res.Hosts != 2 {
		t.Fatalf("whole-host purge %+v", res)
	}
	r := w.owner.must(200, "GET", path, nil, nil)
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("settings must not be cached by the browser")
	}
}

func TestNodesCarryEdgeCache(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "cache-ingress", Name: "ingress", Ingress: true}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "cache-worker", Name: "worker", Worker: true}))
	h.s.d.NodeEdgeCache = fakeNodeCache{"cache-ingress": {Enabled: true, Hits: 9, Misses: 1, MemoryBytes: 2048, Hosts: []agentsrv.EdgeCacheHost{}}}
	var out struct {
		Items []struct {
			ID        string                    `json:"id"`
			EdgeCache *agentsrv.EdgeCacheStatus `json:"edge_cache"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes", nil, &out)
	seen := map[string]*agentsrv.EdgeCacheStatus{}
	for _, n := range out.Items {
		seen[n.ID] = n.EdgeCache
	}
	if c := seen["cache-ingress"]; c == nil || c.Hits != 9 || c.Misses != 1 || c.MemoryBytes != 2048 {
		t.Fatalf("ingress node: %+v", c)
	}
	if seen["cache-worker"] != nil {
		t.Fatal("a node without a cache carries one")
	}
}

type fakeNodeGateway map[string]agentsrv.S3GatewayNode

func (f fakeNodeGateway) S3Gateway(id string) (agentsrv.S3GatewayNode, bool) {
	n, ok := f[id]
	return n, ok
}

func TestNodesCarryS3GatewayTotals(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "gw-worker", Name: "worker", Worker: true}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "gw-idle", Name: "idle", Worker: true}))
	h.s.d.NodeS3Gateway = fakeNodeGateway{"gw-worker": {NodeID: "gw-worker", Envs: []agentsrv.S3GatewayEnv{
		{EnvID: "e1", ActiveConns: 3, Members: []agentsrv.S3GatewayMember{{NodeID: "m1", DialFailures: 2, Up: true}, {NodeID: "m2", DialFailures: 5}}},
		{EnvID: "e2", ActiveConns: 1, Members: []agentsrv.S3GatewayMember{{NodeID: "m2", DialFailures: 1}}},
	}}}
	var out struct {
		Items []struct {
			ID        string `json:"id"`
			S3Gateway *struct {
				Connections  int   `json:"connections"`
				Environments int   `json:"environments"`
				DialFailures int64 `json:"dial_failures"`
				MembersDown  int   `json:"members_down"`
			} `json:"s3_gateway"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes", nil, &out)
	for _, n := range out.Items {
		switch n.ID {
		case "gw-worker":
			if g := n.S3Gateway; g == nil || g.Connections != 4 || g.Environments != 2 || g.DialFailures != 8 || g.MembersDown != 1 {
				t.Fatalf("worker: %+v", g)
			}
		case "gw-idle":
			if n.S3Gateway != nil {
				t.Fatalf("a node without a gateway report carries %+v", n.S3Gateway)
			}
		}
	}
}
