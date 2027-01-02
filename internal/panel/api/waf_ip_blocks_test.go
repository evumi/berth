package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
)

func TestWAFIPBlocks(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = waf.New(waf.Config{Store: h.db})
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf/ip-blocks"
	in := func(m map[string]any) map[string]any {
		out := map[string]any{"address": "203.0.113.7", "scope": "project"}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	var b blockResult
	w.owner.must(201, "POST", base, in(map[string]any{"scope": "environment", "environment_id": w.prod, "reason": "scan"}), &b)
	if b.ExpiresAt == nil || b.ExpiresAt.Sub(b.CreatedAt) != time.Hour || b.EnvironmentID != w.prod || b.CreatedBy == "" || b.Reason != "scan" {
		t.Fatalf("the default is an hour: %+v", b)
	}
	w.owner.must(409, "POST", base, in(map[string]any{"scope": "environment", "environment_id": w.prod}), nil)
	for name, m := range map[string]map[string]any{
		"address": {"address": "10.0.0.1"}, "scope": {"scope": "platform"}, "duration_minutes": {"duration_minutes": 0},
		"permanent": {"permanent": true, "duration_minutes": 5}, "reason": {"reason": "a\nb"},
	} {
		if r := w.owner.do("POST", base, in(m)); r.status != 422 || !strings.Contains(string(r.body), `"field":"`+name+`"`) {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// A wide range asks first.
	wide := in(map[string]any{"address": "203.0.0.0/20", "permanent": true})
	if r := w.owner.do("POST", base, wide); r.status != 409 || !strings.Contains(string(r.body), codeIPBlockConfirm) || !strings.Contains(string(r.body), `"kind":"wide"`) {
		t.Fatalf("%d %s", r.status, r.body)
	}
	wide["confirm"] = true
	var p blockResult
	w.owner.must(201, "POST", base, wide, &p)
	if p.ExpiresAt != nil || p.Address != "203.0.0.0/20" {
		t.Fatalf("%+v", p)
	}
	// Confirming does not open what can never be right.
	if r := w.owner.do("POST", base, in(map[string]any{"address": "173.245.48.1", "confirm": true})); r.status != 409 || !strings.Contains(string(r.body), codeIPBlockRefused) {
		t.Fatalf("%d %s", r.status, r.body)
	}

	var org blockResult
	w.owner.must(201, "POST", base, in(map[string]any{"scope": "organization", "address": "203.0.113.8"}), &org)
	var other struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &other)
	otherBase := "/orgs/" + w.orgA + "/projects/" + other.Project.ID + "/waf/ip-blocks"
	var page struct {
		Items []core.WAFIPBlock `json:"items"`
	}
	w.owner.must(200, "GET", otherBase+"?active=1", nil, &page)
	if len(page.Items) != 1 || page.Items[0].ID != org.ID {
		t.Fatalf("%+v", page)
	}
	w.owner.must(404, "DELETE", otherBase+"/"+b.ID, nil, nil)
	w.owner.must(404, "POST", otherBase, in(map[string]any{"scope": "environment", "environment_id": w.prod}), nil)

	// The platform's list is an administrator's, and apart from the organizations'.
	var all blockResult
	w.owner.must(201, "POST", "/platform/waf/ip-blocks", map[string]any{"address": "203.0.113.9", "permanent": true}, &all)
	if all.Scope != core.WAFBlockPlatform {
		t.Fatalf("%+v", all)
	}
	w.owner.must(404, "DELETE", base+"/"+all.ID, nil, nil)
	w.owner.must(404, "DELETE", "/platform/waf/ip-blocks/"+b.ID, nil, nil)
	page.Items = nil
	w.owner.must(200, "GET", base, nil, &page)
	if len(page.Items) != 3 {
		t.Fatalf("%+v", page)
	}
	w.owner.must(200, "DELETE", "/platform/waf/ip-blocks/"+all.ID, nil, nil)
	w.owner.must(200, "DELETE", base+"/"+b.ID, nil, &b)
	if b.RemovedAt == nil || b.RemovedBy == "" {
		t.Fatalf("%+v", b)
	}
	w.owner.must(409, "DELETE", base+"/"+b.ID, nil, nil)
	log, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := json.Marshal(log)
	if !strings.Contains(string(s), "project.waf.ip_block_add") || !strings.Contains(string(s), "project.waf.ip_block_remove") || !strings.Contains(string(s), "203.0.113.7") {
		t.Fatalf("%s", s)
	}
}
