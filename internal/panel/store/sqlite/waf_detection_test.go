package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// wafDetectionFor is an environment ban in force on g, as a node of org would report it.
func wafDetectionFor(g *graph, id, org string) core.WAFDetection {
	at := time.Now().UTC().Add(-time.Minute)
	expires := at.Add(time.Hour)
	return core.WAFDetection{ID: id, OrgID: org, ProjectID: g.project.ID, EnvironmentID: g.prod.ID, ServiceID: g.service.ID,
		Host: "app.example.com", Nodes: []string{"n1"}, Client: "203.0.113.7", Level: core.WAFLevelBan,
		Scope: core.WAFBanEnvironment, ScopeID: g.prod.ID, Score: 120,
		Signals: []core.WAFDetectionSignal{{Kind: core.WAFSignalProbe, Count: 10, Points: 80}}, StartedAt: at, UpdatedAt: at, ExpiresAt: &expires}
}

func putWAFBan(t *testing.T, db *DB, g *graph, id string) core.WAFDetection {
	t.Helper()
	d := wafDetectionFor(g, id, g.org.ID)
	must(t, db.Org(g.org.ID).PutWAFDetection(context.Background(), d))
	return d
}

func wafIDs(ds []core.WAFDetection) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

func TestWAFDetectionUpdateHitsAndRelease(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "det", 401)
	s := db.Org(g.org.ID)
	d := wafDetectionFor(g, "wfd_1", g.org.ID)
	d.Blocked = 99
	must(t, s.PutWAFDetection(ctx, d))
	must(t, s.AddWAFDetectionHits(ctx, d.ID, 3))
	must(t, s.AddWAFDetectionHits(ctx, d.ID, 4))
	d.Score = 150
	must(t, s.PutWAFDetection(ctx, d))
	got, err := s.WAFDetection(ctx, d.ID)
	must(t, err)
	if got.Blocked != 7 || got.Score != 150 || got.ReleasedAt != nil || got.Host != d.Host {
		t.Fatalf("after update: %+v", got)
	}

	at := time.Now().UTC()
	rel, err := s.ReleaseWAFDetection(ctx, d.ID, g.user.ID, at)
	must(t, err)
	if rel.Blocked != 7 || rel.ReleasedBy != g.user.ID || rel.ReleasedAt == nil {
		t.Fatalf("released: %+v", rel)
	}
	// A node that has not heard of the release keeps reporting.
	must(t, s.PutWAFDetection(ctx, d))
	got, err = s.WAFDetection(ctx, d.ID)
	must(t, err)
	if got.ReleasedAt == nil || !got.ReleasedAt.Equal(at) || got.ReleasedBy != g.user.ID || got.Blocked != 7 {
		t.Fatalf("release was undone: %+v", got)
	}
	if _, err := s.ReleaseWAFDetection(ctx, d.ID, g.user.ID, at); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second release: %v", err)
	}
	bans, err := s.WAFBans(ctx, at, 10)
	must(t, err)
	history, err := s.WAFClientBans(ctx, d.ScopeID, d.Client, d.StartedAt)
	must(t, err)
	if len(bans) != 0 || len(history) != 1 {
		t.Fatalf("bans %v, history %v", wafIDs(bans), wafIDs(history))
	}
	later, err := s.WAFClientBans(ctx, d.ScopeID, d.Client, d.StartedAt.Add(time.Second))
	must(t, err)
	if len(later) != 0 {
		t.Fatalf("since ignored: %v", wafIDs(later))
	}
	if err := s.AddWAFDetectionHits(ctx, "wfd_none", 1); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("hits for nothing: %v", err)
	}
}

func TestWAFDetectionPutRejects(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "rej", 402)
	s := db.Org(g.org.ID)
	other := &core.Project{Slug: "other", Name: "other"}
	env, err := s.CreateProject(ctx, other)
	must(t, err)
	for name, tc := range map[string]struct {
		change func(*core.WAFDetection)
		want   error
	}{
		"environment of another project": {func(d *core.WAFDetection) { d.EnvironmentID = env.ID }, core.ErrNotFound},
		"project without the service":    {func(d *core.WAFDetection) { d.ProjectID, d.EnvironmentID = other.ID, env.ID }, core.ErrNotFound},
		"unknown service":                {func(d *core.WAFDetection) { d.ServiceID = "svc_none" }, core.ErrNotFound},
		"too large":                      {func(d *core.WAFDetection) { d.Host = strings.Repeat("a", 8192) }, core.ErrInvalid},
	} {
		d := wafDetectionFor(g, "wfd_bad", g.org.ID)
		tc.change(&d)
		if err := s.PutWAFDetection(ctx, d); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWAFDetectionListAndPrune(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "list", 403)
	s := db.Org(g.org.ID)
	other := &core.Project{Slug: "other", Name: "other"}
	_, err := s.CreateProject(ctx, other)
	must(t, err)
	put := func(id string, change func(*core.WAFDetection)) {
		t.Helper()
		d := wafDetectionFor(g, id, g.org.ID)
		change(&d)
		must(t, s.PutWAFDetection(ctx, d))
	}
	put("d1_env_ban", func(*core.WAFDetection) {})
	put("d2_preview", func(d *core.WAFDetection) {
		d.EnvironmentID, d.ScopeID, d.Level, d.ExpiresAt = g.preview.ID, g.preview.ID, core.WAFLevelLimit, nil
	})
	put("d3_project_ban", func(d *core.WAFDetection) {
		d.EnvironmentID, d.Scope, d.ScopeID = g.preview.ID, core.WAFBanProject, g.project.ID
	})
	put("d4_org_ban", func(d *core.WAFDetection) {
		d.EnvironmentID, d.Scope, d.ScopeID = g.preview.ID, core.WAFBanOrganization, g.org.ID
	})
	put("d5_shadow", func(d *core.WAFDetection) { d.Shadow = true })
	expired := time.Now().Add(-time.Second)
	put("d6_expired", func(d *core.WAFDetection) { d.ExpiresAt = &expired })

	for name, tc := range map[string]struct {
		f    core.WAFDetectionFilter
		want []string
	}{
		"project":       {core.WAFDetectionFilter{ProjectID: g.project.ID, Limit: 200}, []string{"d6_expired", "d5_shadow", "d4_org_ban", "d3_project_ban", "d2_preview", "d1_env_ban"}},
		"environment":   {core.WAFDetectionFilter{ProjectID: g.project.ID, EnvironmentID: g.prod.ID, Limit: 200}, []string{"d6_expired", "d5_shadow", "d4_org_ban", "d3_project_ban", "d1_env_ban"}},
		"level":         {core.WAFDetectionFilter{ProjectID: g.project.ID, Level: core.WAFLevelLimit, Limit: 200}, []string{"d2_preview"}},
		"active":        {core.WAFDetectionFilter{ProjectID: g.project.ID, ActiveAt: time.Now(), Limit: 200}, []string{"d4_org_ban", "d3_project_ban", "d1_env_ban"}},
		"page":          {core.WAFDetectionFilter{ProjectID: g.project.ID, Before: "d3_project_ban", Limit: 1}, []string{"d2_preview"}},
		"limit floor":   {core.WAFDetectionFilter{ProjectID: g.project.ID}, []string{"d6_expired"}},
		"other project": {core.WAFDetectionFilter{ProjectID: other.ID, Limit: 200}, []string{"d4_org_ban"}},
	} {
		got, err := s.WAFDetections(ctx, tc.f)
		must(t, err)
		if !slices.Equal(wafIDs(got), tc.want) {
			t.Errorf("%s: %v, want %v", name, wafIDs(got), tc.want)
		}
	}
	if _, err := s.WAFDetections(ctx, core.WAFDetectionFilter{ProjectID: other.ID, EnvironmentID: g.prod.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign environment: %v", err)
	}
	bans, err := s.WAFBans(ctx, time.Now(), 2)
	must(t, err)
	if !slices.Equal(wafIDs(bans), []string{"d4_org_ban", "d3_project_ban"}) {
		t.Fatalf("bans: %v", wafIDs(bans))
	}
	for _, id := range []string{"d2_preview", "d5_shadow", "d6_expired"} {
		if _, err := s.ReleaseWAFDetection(ctx, id, g.user.ID, time.Now()); !errors.Is(err, core.ErrConflict) {
			t.Errorf("release %s: %v", id, err)
		}
	}

	must(t, s.PruneWAFDetections(ctx, time.Now().Add(-time.Hour)))
	all := core.WAFDetectionFilter{ProjectID: g.project.ID, Limit: 200}
	got, err := s.WAFDetections(ctx, all)
	must(t, err)
	if len(got) != 6 {
		t.Fatalf("pruned recent rows: %v", wafIDs(got))
	}
	must(t, s.PruneWAFDetections(ctx, time.Now().Add(time.Hour)))
	got, err = s.WAFDetections(ctx, all)
	must(t, err)
	if !slices.Equal(wafIDs(got), []string{"d4_org_ban", "d3_project_ban", "d1_env_ban"}) {
		t.Fatalf("after prune: %v", wafIDs(got))
	}

	defer func(n int) { maxDetectionRows = n }(maxDetectionRows)
	maxDetectionRows = 3
	for i := range 5 {
		put(fmt.Sprintf("e%d_limit", i), func(d *core.WAFDetection) { d.Level, d.ExpiresAt = core.WAFLevelLimit, nil })
	}
	must(t, s.PruneWAFDetections(ctx, time.Now().Add(-time.Hour)))
	got, err = s.WAFDetections(ctx, all)
	must(t, err)
	if !slices.Equal(wafIDs(got), []string{"e4_limit", "e3_limit", "e2_limit", "d4_org_ban", "d3_project_ban", "d1_env_ban"}) {
		t.Fatalf("after the row limit: %v", wafIDs(got))
	}
}

// An event without "count" stands for one request.
func TestWAFStatsRequests(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "cnt", 404)
	s := db.Org(g.org.ID)
	event := func(id, action string, count int) core.WAFEvent {
		return core.WAFEvent{ID: id, OrgID: g.org.ID, ProjectID: g.project.ID, EnvironmentID: g.prod.ID, ServiceID: g.service.ID, At: time.Now(), Action: action, Count: count}
	}
	stats, err := s.WAFStats(ctx, g.project.ID)
	must(t, err)
	if stats != (core.WAFStats{}) {
		t.Fatalf("empty: %+v", stats)
	}
	must(t, s.AddWAFEvents(ctx, []core.WAFEvent{event("1", "block", 0), event("2", "block", 40), event("3", "log", 0), event("4", "log", 5)}))
	stats, err = s.WAFStats(ctx, g.project.ID)
	must(t, err)
	if want := (core.WAFStats{Total: 4, Blocked: 2, Logged: 2, BlockedRequests: 41, LoggedRequests: 6}); stats != want {
		t.Fatalf("%+v, want %+v", stats, want)
	}
}

// An older state of a detection never replaces a newer one, whoever writes it.
func TestWAFDetectionRevisions(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "rev", 405)
	s := db.Org(g.org.ID)
	d := wafDetectionFor(g, "wfd_rev", g.org.ID)
	d.Rev = 3
	must(t, s.PutWAFDetection(ctx, d))
	old := d
	old.Rev, old.Level, old.ExpiresAt = 2, core.WAFLevelObserve, nil
	must(t, s.PutWAFDetection(ctx, old))
	got, err := s.WAFDetection(ctx, d.ID)
	must(t, err)
	if got.Level != core.WAFLevelBan || got.Rev != 3 || got.ExpiresAt == nil {
		t.Fatalf("%+v", got)
	}
	d.Rev, d.Score = 4, 200
	must(t, s.PutWAFDetection(ctx, d))
	if got, err = s.WAFDetection(ctx, d.ID); err != nil || got.Score != 200 {
		t.Fatalf("%+v, %v", got, err)
	}
}
