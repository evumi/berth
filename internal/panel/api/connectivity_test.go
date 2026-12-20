package api

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/store"
)

// The node list carries what the incident could not be read from: how often the control
// connection dropped and how long the node was away.
func TestListNodesConnectivity(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	sys := h.db.System()
	now := h.s.now()
	for _, n := range []core.Node{
		{ID: "n_kr", Name: "seoul-1", Status: core.NodeOnline, LastSeen: now},
		{ID: "n_away", Name: "away", Status: core.NodeOffline, LastSeen: now.Add(-40 * time.Second)},
		{ID: "n_quiet", Name: "quiet", Status: core.NodeOnline, LastSeen: now},
	} {
		if err := sys.UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	add := func(node string, ago, lasted time.Duration, clean bool) {
		t.Helper()
		d := store.NodeDisconnect{NodeID: node, LeftAt: now.Add(-ago), Reason: "DeadlineExceeded: missed heartbeats", Path: "public", Clean: clean}
		if lasted > 0 {
			d.BackAt = d.LeftAt.Add(lasted)
		}
		if err := sys.AddNodeDisconnect(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	add("n_kr", 3*24*time.Hour, 55*time.Second, false) // listed, outside the 24 h count
	add("n_kr", 10*time.Hour, 52*time.Second, false)
	add("n_kr", 2*time.Hour, 4*time.Second, true) // an agent update
	add("n_kr", time.Hour, 57*time.Second, false)
	add("n_away", 40*time.Second, 0, false)

	var list struct {
		Items []struct {
			ID           string           `json:"id"`
			Connectivity nodeConnectivity `json:"connectivity"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes", nil, &list)
	got := map[string]nodeConnectivity{}
	for _, n := range list.Items {
		got[n.ID] = n.Connectivity
	}
	kr := got["n_kr"]
	if kr.WindowSeconds != 86400 || kr.Drops != 2 || kr.AwaySince != nil || len(kr.Recent) != 4 {
		t.Fatalf("n_kr %+v", kr)
	}
	if last := kr.Recent[0]; last.AwaySeconds != 57 || last.BackAt == nil || last.Clean || last.Path != "public" || last.Reason == "" {
		t.Fatalf("newest first: %+v", kr.Recent)
	}
	if !kr.Recent[1].Clean || kr.Recent[3].AwaySeconds != 55 {
		t.Fatalf("recent %+v", kr.Recent)
	}
	away := got["n_away"]
	if away.Drops != 1 || away.AwaySince == nil || len(away.Recent) != 1 || away.Recent[0].BackAt != nil || away.Recent[0].AwaySeconds < 40 {
		t.Fatalf("n_away %+v", away)
	}
	if q := got["n_quiet"]; q.Drops != 0 || q.Recent == nil || len(q.Recent) != 0 || q.WindowSeconds != 86400 {
		t.Fatalf("n_quiet %+v", q)
	}
}

// A service whose containers are healthy shows the ingress nodes that cannot reach it.
func TestServiceSummaryIngressOutages(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	now := h.s.now()
	if err := h.db.System().UpsertNode(ctx, &core.Node{ID: "n_us", Name: "us-west-1", Region: "us-west", Status: core.NodeOnline, Ingress: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.System().SetNodeRegion(ctx, "n_us", "us-west"); err != nil { // admin-owned: not part of UpsertNode
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployLive, "", now); err != nil {
		t.Fatal(err)
	}
	svc, _ := os.Service(ctx, w.svc)
	env, _ := os.Environment(ctx, w.prod)
	doms, err := os.Domains(ctx, w.svc, w.prod)
	if err != nil || len(doms) == 0 {
		t.Fatalf("world has no domain: %v", err)
	}
	host := doms[0].Hostname
	h.s.d.IngressOutages = func() []agentsrv.EdgeBackendOutage {
		return []agentsrv.EdgeBackendOutage{
			{NodeID: "n_us", ServiceID: w.svc, EnvironmentID: w.prod, Host: host, Backends: 1, Since: now.Add(-50 * time.Second), Responses: 24, Reason: "timeout"},
			{NodeID: "n_us", ServiceID: w.svc, EnvironmentID: w.prod, Host: host, Since: now.Add(-5 * time.Minute), Until: now.Add(-5*time.Minute + 5*time.Second)}, // a deploy's blip
			{NodeID: "n_us", ServiceID: w.svc, EnvironmentID: w.prod, Host: "someone-else.example.com", Since: now.Add(-time.Minute)},                               // not this service's name
			{NodeID: "n_us", ServiceID: w.svc2, EnvironmentID: w.prod, Host: host, Since: now.Add(-time.Minute)},
		}
	}
	// No healthy instance yet: the status already says unhealthy, the outage adds nothing.
	st, err := h.s.envSummary(ctx, os, svc, env)
	if err != nil || len(st.IngressOutages) != 0 {
		t.Fatalf("without instances: %+v %v", st, err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{DeploymentID: w.dep, State: core.InstanceHealthy, Weight: 100}); err != nil {
		t.Fatal(err)
	}
	st, err = h.s.envSummary(ctx, os, svc, env)
	if err != nil || len(st.IngressOutages) != 1 {
		t.Fatalf("summary %+v %v", st, err)
	}
	o := st.IngressOutages[0]
	if o.NodeName != "us-west-1" || o.Region != "us-west" || o.Host != host || o.Until != nil || o.Responses != 24 || o.Reason != "timeout" || o.Backends != 1 {
		t.Fatalf("outage %+v", o)
	}
	// The project listing says the same.
	var listed struct {
		Items []struct {
			ID           string `json:"id"`
			Environments []struct {
				EnvironmentID  string          `json:"environment_id"`
				IngressOutages []ingressOutage `json:"ingress_outages"`
			} `json:"environments"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, &listed)
	found := false
	for _, s := range listed.Items {
		for _, e := range s.Environments {
			n := len(e.IngressOutages)
			if s.ID == w.svc && e.EnvironmentID == w.prod {
				found = n == 1 && e.IngressOutages[0].NodeID == "n_us"
			} else if n != 0 {
				t.Fatalf("outage on %s/%s", s.ID, e.EnvironmentID)
			}
		}
	}
	if !found {
		t.Fatalf("listing %+v", listed)
	}
}
