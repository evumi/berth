package api

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

// volume_overlap is cleared for a service without volumes ("nothing to share"), but only after
// Defaults() already dropped Stateful for it: a 200 that silently turns a stateful service into
// a bluegreen one.
func TestOverlapWithoutVolumesKeepsStateful(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var svc core.Service
	c.must(201, "POST", base, map[string]any{"name": "app", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80,
		"stateful": true}, &svc)
	if !svc.Stateful {
		t.Fatalf("created %+v", svc)
	}
	var got core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+svc.ID, map[string]any{"volume_overlap": true}, &got)
	if !got.Stateful || got.Strategy != core.StrategyRecreate {
		t.Errorf("after a no-op volume_overlap on a service without volumes: stateful=%v strategy=%s overlap=%v",
			got.Stateful, got.Strategy, got.VolumeOverlap)
	}
}

// A service with volumes is stateful unless volume_overlap is on: it can never deploy
// blue-green with two copies on one volume by leaving both flags off.
func TestVolumesWithoutOverlapAreStateful(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var svc core.Service
	c.must(201, "POST", base, map[string]any{"name": "files", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80,
		"stateful": false, "strategy": "bluegreen", "volumes": []map[string]any{{"name": "data", "mount_path": "/data"}}}, &svc)
	if !svc.Stateful || svc.Strategy != core.StrategyRecreate {
		t.Fatalf("created stateful=%v strategy=%s", svc.Stateful, svc.Strategy)
	}
	var got core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+svc.ID, map[string]any{"volume_overlap": true}, &got)
	if got.Stateful || got.Strategy == core.StrategyRecreate {
		t.Fatalf("overlap on: stateful=%v strategy=%s", got.Stateful, got.Strategy)
	}
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+svc.ID, map[string]any{"volume_overlap": false, "stateful": false}, &got)
	if !got.Stateful || got.Strategy != core.StrategyRecreate || got.Replicas != 1 {
		t.Fatalf("overlap off: stateful=%v strategy=%s replicas=%d", got.Stateful, got.Strategy, got.Replicas)
	}
}
