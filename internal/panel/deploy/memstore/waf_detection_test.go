package memstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestWAFDetectionsAndStats(t *testing.T) {
	ctx := context.Background()
	db := New()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	must(db.System().CreateOrg(ctx, &core.Org{ID: "a"}, "u", nil))
	must(db.System().CreateOrg(ctx, &core.Org{ID: "b"}, "u", nil))
	s := db.Org("a")
	env, e := s.CreateProject(ctx, &core.Project{ID: "pa", Slug: "pa"})
	must(e)
	svc := &core.Service{ProjectID: "pa", Name: "web"}
	must(s.CreateService(ctx, svc))

	at := time.Now().UTC()
	expires := at.Add(time.Hour)
	d := core.WAFDetection{ID: "d1", OrgID: "a", ProjectID: "pa", EnvironmentID: env.ID, ServiceID: svc.ID, Client: "203.0.113.7",
		Level: core.WAFLevelBan, Scope: core.WAFBanEnvironment, ScopeID: env.ID, StartedAt: at, UpdatedAt: at, ExpiresAt: &expires}
	must(s.PutWAFDetection(ctx, d))
	must(s.AddWAFDetectionHits(ctx, "d1", 2))
	_, e = s.ReleaseWAFDetection(ctx, "d1", "u", at)
	must(e)
	must(s.PutWAFDetection(ctx, d))
	got, e := s.WAFDetection(ctx, "d1")
	must(e)
	if got.Blocked != 2 || got.ReleasedAt == nil || got.ReleasedBy != "u" {
		t.Fatalf("%+v", got)
	}
	if _, e := s.ReleaseWAFDetection(ctx, "d1", "u", at); !errors.Is(e, core.ErrConflict) {
		t.Fatalf("second release: %v", e)
	}
	if _, e := db.Org("b").WAFDetection(ctx, "d1"); !errors.Is(e, core.ErrNotFound) {
		t.Fatalf("other org: %v", e)
	}
	must(s.PruneWAFDetections(ctx, at.Add(time.Hour)))
	list, e := s.WAFDetections(ctx, core.WAFDetectionFilter{ProjectID: "pa", Limit: 10})
	must(e)
	if len(list) != 0 {
		t.Fatalf("released ban kept: %+v", list)
	}

	event := func(action string, count int) core.WAFEvent {
		return core.WAFEvent{OrgID: "a", ProjectID: "pa", EnvironmentID: env.ID, ServiceID: svc.ID, Action: action, Count: count}
	}
	must(s.AddWAFEvents(ctx, []core.WAFEvent{event("block", 0), event("block", 40), event("log", 0)}))
	stats, e := s.WAFStats(ctx, "pa")
	must(e)
	if want := (core.WAFStats{Total: 3, Blocked: 2, Logged: 1, BlockedRequests: 41, LoggedRequests: 1}); stats != want {
		t.Fatalf("%+v, want %+v", stats, want)
	}
}
