package api

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeMetricsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	sys := h.db.System()
	for _, id := range []string{"n_new", "n_old", "n_idle", "n_mesh"} {
		if err := sys.UpsertNode(ctx, &core.Node{ID: id, Name: id, Status: core.NodeOnline}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Minute)
	headscale := 35
	if err := sys.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "n_new", At: now.Add(-3 * time.Hour), Detailed: true, TotalMB: 4000, UsedMB: 2000},
		{NodeID: "n_new", At: now.Add(-time.Minute), Detailed: true, TotalMB: 4000, UsedMB: 3000, WorkloadsMB: 1000,
			BuildkitMB: 300, IngressMB: 40, ProxiesMB: 12, RegistryMB: 20, AgentMB: 50, PanelMB: 80, SystemOtherMB: 8},
		{NodeID: "n_old", At: now.Add(-time.Minute), UsedMB: 700},
		{NodeID: "n_mesh", At: now.Add(-time.Minute), Detailed: true, UsedMB: 1000, HeadscaleMB: &headscale},
		{NodeID: "n_idle", At: now.Add(-time.Hour), Detailed: true, UsedMB: 700}, // stale: not current
	}); err != nil {
		t.Fatal(err)
	}

	var list struct {
		Items []struct {
			ID     string      `json:"id"`
			Memory *nodeMemory `json:"memory"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes", nil, &list)
	mem := map[string]*nodeMemory{}
	for _, n := range list.Items {
		mem[n.ID] = n.Memory
	}
	if m := mem["n_new"]; m == nil || !m.Detailed || m.WorkloadsMB != 1000 || m.PanelMB != 80 ||
		m.OtherMB != 3000-1000-300-40-12-20-50-80 {
		t.Fatalf("n_new %+v", m)
	}
	if m := mem["n_old"]; m == nil || m.Detailed || m.UsedMB != 700 || m.OtherMB != 700 {
		t.Fatalf("n_old %+v", m)
	}
	if m := mem["n_mesh"]; m == nil || m.HeadscaleMB == nil || *m.HeadscaleMB != 35 || m.OtherMB != 965 || mem["n_new"].HeadscaleMB != nil {
		t.Fatalf("n_mesh %+v", m)
	}
	// null, not absent or 0: a client tells "none here" from "uses nothing".
	if b := string(w.owner.do("GET", "/nodes/n_new/metrics", nil).body); !strings.Contains(b, `"headscale_mb":null`) {
		t.Fatalf("body %s", b)
	}
	if mem["n_idle"] != nil {
		t.Fatalf("stale point shown as current: %+v", mem["n_idle"])
	}

	var pts struct {
		Points []nodeMemory `json:"points"`
	}
	w.owner.must(200, "GET", "/nodes/n_new/metrics", nil, &pts)
	if len(pts.Points) != 1 {
		t.Fatalf("default hour: %+v", pts.Points)
	}
	w.owner.must(200, "GET", "/nodes/n_new/metrics?since="+url.QueryEscape(now.Add(-30*24*time.Hour).Format(time.RFC3339)), nil, &pts)
	if len(pts.Points) != 2 || !pts.Points[0].At.Before(pts.Points[1].At) {
		t.Fatalf("clamped to retention, oldest first: %+v", pts.Points)
	}
	w.owner.must(422, "GET", "/nodes/n_new/metrics?since=yesterday", nil, nil)
	w.owner.must(404, "GET", "/nodes/nope/metrics", nil, nil)

	m := h.login("member@example.com", "member password")
	m.must(403, "GET", "/nodes/n_new/metrics", nil, nil)
	h.client().must(401, "GET", "/nodes/n_new/metrics", nil, nil)
}

func TestListNodesUsage(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	now := h.s.now()
	recent := now.Add(-5 * time.Second).Truncate(time.Second)
	// Freshness is the panel's LastSeen; the agent's own AtUnix clock is ignored.
	seen := map[string]time.Time{
		"n_live": recent, "n_down": recent, "n_legacy": recent, "n_behind": recent, "n_ahead": recent, "n_zero": recent,
		"n_stalled":      now.Add(-nodeUsageFresh - time.Second), // connected, but its heartbeats stopped
		"n_stalled_skew": now.Add(-nodeUsageFresh - time.Second), // ... with an agent clock running ahead
	}
	for id, at := range seen {
		if err := h.db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, Status: core.NodeOnline, LastSeen: at}); err != nil {
			t.Fatal(err)
		}
	}
	hb := func(at time.Time) *agentpb.Heartbeat {
		return &agentpb.Heartbeat{AtUnix: at.Unix(), CpuUsedMilli: 900, DiskTotalMb: 1000, DiskFreeMb: 10}
	}
	h.s.d.EdgeAgents = fakeEdgeAgents{heartbeats: map[string]*agentpb.Heartbeat{
		"n_live":         {AtUnix: recent.Unix(), CpuUsedMilli: 1250, DiskTotalMb: 80000, DiskFreeMb: 20000},
		"n_legacy":       {AtUnix: recent.Unix(), CpuUsedMilli: -5}, // older agent: no disk size
		"n_behind":       hb(now.Add(-10 * time.Minute)),
		"n_ahead":        hb(now.Add(10 * time.Minute)),
		"n_zero":         {CpuUsedMilli: 900, DiskTotalMb: 1000, DiskFreeMb: 10},
		"n_stalled":      hb(now.Add(-nodeUsageFresh - time.Second)),
		"n_stalled_skew": hb(now.Add(time.Hour)),
	}}
	var list struct {
		Items []struct {
			ID    string     `json:"id"`
			Usage *nodeUsage `json:"usage"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes", nil, &list)
	usage := map[string]*nodeUsage{}
	for _, n := range list.Items {
		usage[n.ID] = n.Usage
	}
	if u := usage["n_live"]; u == nil || u.CPUUsedMilli != 1250 || u.DiskTotalMB != 80000 || u.DiskFreeMB != 20000 || !u.At.Equal(recent) {
		t.Fatalf("n_live %+v", u)
	}
	if u := usage["n_legacy"]; u == nil || u.CPUUsedMilli != 0 || u.DiskTotalMB != 0 {
		t.Fatalf("n_legacy %+v", u)
	}
	if usage["n_down"] != nil {
		t.Fatalf("disconnected node has usage: %+v", usage["n_down"])
	}
	// A skewed or missing agent clock does not hide a fresh heartbeat, and `at` is the panel's time.
	for _, id := range []string{"n_behind", "n_ahead", "n_zero"} {
		if u := usage[id]; u == nil || u.CPUUsedMilli != 900 || !u.At.Equal(recent) {
			t.Fatalf("%s %+v", id, u)
		}
	}
	for _, id := range []string{"n_stalled", "n_stalled_skew"} {
		if usage[id] != nil {
			t.Fatalf("%s: stale heartbeat shown as live: %+v", id, usage[id])
		}
	}
}
