package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/georouting"
)

func TestPlatformGeoEmptyRulesRemainArray(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.Geo = georouting.New(georouting.Config{Store: h.db})
	ctx := context.Background()
	for _, body := range []map[string]any{{"enabled": false}, {"enabled": false, "rules": nil}} {
		var v georouting.View
		w.owner.must(200, "PUT", "/platform/geo", body, &v)
		if v.Settings.Rules == nil {
			t.Fatal("PUT returned null rules")
		}
		raw, err := h.db.System().SystemSetting(ctx, "geo_routing")
		must(t, err)
		var saved core.GeoPlatform
		must(t, json.Unmarshal(raw, &saved))
		if saved.Rules == nil {
			t.Fatal("PUT persisted null rules")
		}
	}
	// A previously stored null must be readable without breaking the settings form.
	must(t, h.db.System().PutSystemSetting(ctx, "geo_routing", []byte(`{"enabled":false,"rules":null}`)))
	var v georouting.View
	w.owner.must(200, "GET", "/platform/geo", nil, &v)
	if v.Settings.Rules == nil {
		t.Fatal("legacy null rules were not normalized")
	}
}

// G10: GET/PUT /platform/geo must stay platform-admin only.
func TestPlatformGeoRequiresPlatformAdmin(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.Geo = georouting.New(georouting.Config{Store: h.db})
	member := h.login("member@example.com", "member password")
	member.must(403, "GET", "/platform/geo", nil, nil)
	member.must(403, "PUT", "/platform/geo", map[string]any{"enabled": false}, nil)
	var v georouting.View
	w.owner.must(200, "GET", "/platform/geo", nil, &v)
}
func TestNodeRegionAdminValidation(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "geo-node", Name: "node", Worker: true}))
	member := h.login("member@example.com", "member password")
	member.must(403, "PATCH", "/nodes/geo-node", map[string]any{"region": "hk"}, nil)
	for _, v := range []string{"HK", "us west", "-hk", "hk/../../", "123"} {
		w.owner.must(422, "PATCH", "/nodes/geo-node", map[string]any{"region": v}, nil)
	}
	var n core.Node
	w.owner.must(200, "PATCH", "/nodes/geo-node", map[string]any{"region": "sg"}, &n)
	if n.Region != "sg" {
		t.Fatal(n.Region)
	}
	w.owner.must(200, "PATCH", "/nodes/geo-node", map[string]any{"region": ""}, &n)
	if n.Region != "" {
		t.Fatal(n.Region)
	}
}
func TestServiceGeoScopedAndStateless(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	svc := &core.Service{ID: "geo-web", ProjectID: w.project, Public: true, Port: 3000, Source: core.Source{Type: core.SourceImage}}
	must(t, h.db.Org(w.orgA).CreateService(ctx, svc))
	user, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	must(t, err)
	must(t, h.db.System().CreateOrg(ctx, &core.Org{ID: "geo-other", Name: "Other", Slug: "geoother"}, user.ID, &core.OrgKey{WrappedDEK: []byte("test"), KEKVersion: 1}))
	path := "/orgs/" + w.orgA + "/services/" + svc.ID + "/geo"
	w.owner.must(200, "PUT", path, map[string]bool{"production": true}, nil)
	var v struct {
		Settings core.ServiceGeoRouting `json:"settings"`
	}
	w.owner.must(200, "GET", path, nil, &v)
	if !v.Settings.Production || v.Settings.Previews {
		t.Fatal(v)
	}
	w.owner.must(404, "GET", "/orgs/"+"geo-other"+"/services/"+svc.ID+"/geo", nil, nil)
	w.owner.must(404, "PUT", "/orgs/"+"geo-other"+"/services/"+svc.ID+"/geo", map[string]bool{"production": true}, nil)
	svc.Stateful = true
	must(t, h.db.Org(w.orgA).UpdateService(ctx, svc))
	w.owner.must(422, "PUT", path, map[string]bool{"production": true}, nil)
	w.owner.must(200, "PUT", path, map[string]bool{"production": false}, nil)
}
