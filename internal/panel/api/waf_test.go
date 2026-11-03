package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/waf"
)

// fakeWAFManager is the minimum WAFManager implementation needed to make wafAvailable succeed.
type fakeWAFManager struct{}

func (fakeWAFManager) View(context.Context) (*waf.View, error) {
	return &waf.View{Settings: core.DefaultWAFPlatform(), Nodes: []waf.NodeStatus{}}, nil
}
func (fakeWAFManager) Settings(context.Context) (core.WAFPlatform, error) {
	return core.DefaultWAFPlatform(), nil
}
func (fakeWAFManager) Put(context.Context, core.WAFPlatform) error { return nil }
func (fakeWAFManager) Kick()                                       {}
func (fakeWAFManager) Reinstall()                                  {}

// getWAFEvents and getWAFStats did not call wafAvailable like every other WAF endpoint, so
// hitting them with the platform WAF feature unavailable (d.WAF == nil) skipped the
// "WAF is not available" 503 every other WAF endpoint gives and fell straight through to a
// plain store query.
func TestWAFEventsAndStatsRequireWAFAvailable(t *testing.T) {
	h, w, _ := p2Harness(t)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"

	// d.WAF is nil by default (p2Harness does not wire one): both endpoints must answer the
	// same "WAF is not available" the rest of the WAF API gives, not an empty 200.
	if r := w.owner.do("GET", base+"/events", nil); r.status != 503 {
		t.Fatalf("events with WAF unavailable: %d %s", r.status, r.body)
	}
	if r := w.owner.do("GET", base+"/stats", nil); r.status != 503 {
		t.Fatalf("stats with WAF unavailable: %d %s", r.status, r.body)
	}

	// Once WAF is available, a nonexistent project must still 404 (cross-tenant safety, kept
	// from the store-level check both endpoints already had).
	h.s.d.WAF = fakeWAFManager{}
	otherBase := "/orgs/" + w.orgA + "/projects/proj_does_not_exist/waf"
	if r := w.owner.do("GET", otherBase+"/events", nil); r.status != 404 {
		t.Fatalf("events for a nonexistent project: %d %s", r.status, r.body)
	}
	if r := w.owner.do("GET", otherBase+"/stats", nil); r.status != 404 {
		t.Fatalf("stats for a nonexistent project: %d %s", r.status, r.body)
	}

	// A real project, with WAF available, must still answer normally (no regression).
	var events struct {
		Items []core.WAFEvent `json:"items"`
		Next  string          `json:"next"`
	}
	w.owner.must(200, "GET", base+"/events", nil, &events)
	if events.Items == nil {
		t.Fatal("events should be an empty array, not null")
	}
	var stats core.WAFStats
	w.owner.must(200, "GET", base+"/stats", nil, &stats)
}
