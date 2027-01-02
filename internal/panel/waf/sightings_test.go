package waf

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (w *world) groups(project string) map[string]int {
	out := map[string]int{}
	for _, g := range w.m.ScanGroups("org_a", "prj_"+project) {
		out[g.Class] = g.Clients
	}
	return out
}

// Six addresses over two nodes, two probes each: every node knows all six, also after a restart.
func TestScanGroupAcrossNodes(t *testing.T) {
	w := newWorld(t, "n1", "n2", "n3")
	w.nodes["n3"].noGroups = true
	w.m.det.hello("n3")
	visit := func(from, to int) {
		for i := from; i < to; i++ {
			for range 2 {
				w.get([]string{"n1", "n2"}[i%2], "app.example", fmt.Sprintf("203.0.113.%d", 100+i), "/.env")
			}
			w.tick()
		}
	}
	visit(0, 6)
	gs := w.m.ScanGroups("org_a", "prj_app")
	if len(gs) != 1 || gs[0].Class != core.WAFScanFiles || gs[0].Clients != 6 || gs[0].Nodes != 2 {
		t.Fatalf("%+v", gs)
	}
	if g := w.m.ScanGroups("org_a", "prj_shop"); len(g) != 0 {
		t.Fatalf("another project: %+v", g)
	}
	if w.nodes["n3"].sightings != 0 {
		t.Error("an older agent was told")
	}
	// Three probes reach "observe" only for one of a group.
	noticed := func(node, client string) bool {
		for range 3 {
			w.get(node, "app.example", client, "/.env")
		}
		w.tick()
		for _, d := range w.list("org_a", "app") {
			if d.Client == client {
				return true
			}
		}
		return false
	}
	if !noticed("n1", "203.0.113.120") || !noticed("n2", "203.0.113.121") {
		t.Error("a node does not know the group")
	}
	w.start("n2")
	w.tick()
	if !noticed("n2", "203.0.113.122") {
		t.Error("a restarted node does not know the group")
	}
	sent := w.nodes["n1"].sightings
	w.tick()
	if w.nodes["n1"].sightings != sent {
		t.Error("told again without news")
	}
	w.nowAt = w.nowAt.Add(25 * time.Hour)
	if g := w.groups("app"); len(g) != 0 {
		t.Errorf("a day later: %v", g)
	}
}

// A node cannot put a client into another organization's group.
func TestSightingsAreChecked(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	env := w.env("org_a", "app")
	s := core.WAFSighting{OrgID: "org_a", ProjectID: "prj_app", EnvironmentID: env, Host: "app.example", Class: core.WAFScanFiles, At: w.now()}
	var all []core.WAFSighting
	for i, mod := range []func(*core.WAFSighting){
		func(r *core.WAFSighting) { r.OrgID = "org_b" },
		func(r *core.WAFSighting) { r.ProjectID = "prj_shop" },
		func(r *core.WAFSighting) { r.EnvironmentID = "env_none" },
		func(r *core.WAFSighting) { r.Class = "x" },
	} {
		for j := range 2 {
			r := s
			r.Client = fmt.Sprintf("203.0.113.%d", i*2+j+1)
			mod(&r)
			all = append(all, r)
		}
	}
	b, _ := json.Marshal(core.WAFDetectionReport{SentAt: w.now(), Sightings: all})
	w.m.ingestDetections(w.ctx, batch{node: "n1", data: b})
	w.m.pushBans(w.ctx)
	if len(w.m.det.groups) != 0 || w.nodes["n2"].sightings != 0 {
		t.Fatalf("taken: %+v", w.m.det.groups)
	}
}

// An offline node learns what it missed when it is back.
func TestSightingsReachANodeThatWasAway(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.nodes["n2"].up = false
	for i := range 5 {
		w.get("n1", "app.example", fmt.Sprintf("203.0.113.%d", 100+i), "/.env")
	}
	w.tick()
	if w.nodes["n2"].sightings != 0 {
		t.Fatal("offline")
	}
	w.connect("n2")
	w.tick()
	if w.nodes["n2"].sightings == 0 {
		t.Fatal("not told after reconnecting")
	}
}
