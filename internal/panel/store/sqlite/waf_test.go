package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestWAFPersistenceFiltersAndStats(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "waf", 333)
	s := db.Org(g.org.ID)
	v := core.DefaultWAFSettings()
	v.Production.Enabled = true
	must(t, s.PutWAFSettings(ctx, g.project.ID, v))
	got, e := s.WAFSettings(ctx, g.project.ID)
	must(t, e)
	if !got.Production.Enabled {
		t.Fatal("settings lost")
	}
	for i, action := range []string{"log", "block"} {
		must(t, s.AddWAFEvents(ctx, []core.WAFEvent{{ID: []string{"001", "002"}[i], OrgID: g.org.ID, ProjectID: g.project.ID, EnvironmentID: g.prod.ID, ServiceID: g.service.ID, At: time.Now(), Action: action, Matches: []core.WAFMatch{{RuleID: 942100}}}}))
	}
	es, e := s.WAFEvents(ctx, core.WAFEventFilter{ProjectID: g.project.ID, Action: "block", RuleID: 942100, Limit: 10})
	must(t, e)
	if len(es) != 1 || es[0].ID != "002" {
		t.Fatal(es)
	}
	stats, e := s.WAFStats(ctx, g.project.ID)
	must(t, e)
	if stats.Total != 2 || stats.Blocked != 1 || stats.Logged != 1 {
		t.Fatal(stats)
	}
	must(t, s.PruneWAFEvents(ctx, time.Now().Add(time.Hour)))
	stats, e = s.WAFStats(ctx, g.project.ID)
	must(t, e)
	if stats.Total != 0 {
		t.Fatal("retention failed")
	}
}
