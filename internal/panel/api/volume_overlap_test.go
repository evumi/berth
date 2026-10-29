package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// A service with volumes can opt into zero-downtime deploys; turning it on and off keeps the
// strategy, replicas and stateful flag coherent, and the change is audited.
func TestVolumeOverlap(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	vols := []map[string]string{{"name": "uploads", "mount_path": "/data"}}
	var svc core.Service
	c.must(201, "POST", base, map[string]any{"name": "app", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80,
		"stateful": true, "volumes": vols}, &svc)
	if !svc.Stateful || svc.Strategy != core.StrategyRecreate || svc.VolumeOverlap {
		t.Fatalf("created %+v", svc)
	}
	path := "/orgs/" + w.orgA + "/services/" + svc.ID

	var on core.Service
	c.must(200, "PATCH", path, map[string]any{"volume_overlap": true}, &on)
	if !on.VolumeOverlap || on.Stateful || on.Strategy != core.StrategyBlueGreen {
		t.Fatalf("overlap on: %+v", on)
	}
	var more core.Service
	c.must(200, "PATCH", path, map[string]any{"replicas": 3, "strategy": "rolling"}, &more)
	if more.Replicas != 3 || more.Strategy != core.StrategyRolling || more.Stateful || !more.VolumeOverlap {
		t.Fatalf("replicas with overlap: %+v", more)
	}
	var hints list[Hint]
	c.must(200, "GET", path+"/check", nil, &hints)
	codes := map[string]bool{}
	for _, x := range hints.Items {
		codes[x.Code] = true
	}
	if !codes["volume_overlap"] || codes["volumes_not_stateful"] || codes["stateful_recreate"] {
		t.Fatalf("hints %+v", hints.Items)
	}

	var off core.Service
	c.must(200, "PATCH", path, map[string]any{"volume_overlap": false}, &off)
	if off.VolumeOverlap || !off.Stateful || off.Strategy != core.StrategyRecreate || off.Replicas != 1 {
		t.Fatalf("overlap off: %+v", off)
	}

	es, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	var news []any
	for _, e := range es {
		if e.Action != "service.update" || e.Meta == "" {
			continue
		}
		var m struct {
			Changes map[string]struct {
				Old any `json:"old"`
				New any `json:"new"`
			} `json:"changes"`
		}
		if err := json.Unmarshal([]byte(e.Meta), &m); err != nil {
			t.Fatal(err)
		}
		if ch, ok := m.Changes["volume_overlap"]; ok {
			news = append(news, ch.New)
		}
	}
	if len(news) != 2 || news[0] != false || news[1] != true { // newest first
		t.Fatalf("audited volume_overlap changes %v", news)
	}

	// Without volumes there is nothing to share.
	var plain core.Service
	c.must(201, "POST", base, map[string]any{"name": "plain", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "volume_overlap": true}, &plain)
	if plain.VolumeOverlap {
		t.Fatalf("overlap kept without volumes: %+v", plain)
	}
}

// Database data directories must never be mounted twice.
func TestVolumeOverlapRejectedForDatabases(t *testing.T) {
	_, w, _ := p2Harness(t)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	r := c.do("POST", base, map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres"}, "volume_overlap": true})
	var e errorBody
	_ = json.Unmarshal(r.body, &e)
	if r.status != 422 || e.Error.Field != "volume_overlap" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	var db databaseView
	c.must(201, "POST", base, map[string]any{"name": "redis", "source": map[string]any{"type": "database", "database_kind": "redis"}}, &db)
	r = c.do("PATCH", "/orgs/"+w.orgA+"/services/"+db.ID, map[string]any{"volume_overlap": true, "replicas": 2})
	e = errorBody{}
	_ = json.Unmarshal(r.body, &e)
	if r.status != 422 || e.Error.Field != "volume_overlap" || !strings.Contains(e.Error.Message, "database") {
		t.Fatalf("patch: %d %s", r.status, r.body)
	}
	var got core.Service
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+db.ID, nil, &got)
	if got.VolumeOverlap || !got.Stateful || got.Strategy != core.StrategyRolling || got.Replicas != 1 {
		t.Fatalf("database changed: %+v", got)
	}
}
