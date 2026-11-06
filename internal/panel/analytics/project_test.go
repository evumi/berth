package analytics

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func addProjectService(e *testEnv, id string, mutate func(*core.Service)) {
	svc := core.Service{ID: id, ProjectID: "prj_1", Source: core.Source{Type: core.SourceGit}, Port: 8080, Public: true}
	if mutate != nil {
		mutate(&svc)
	}
	e.org.services[id] = &svc
}

func TestTrackedListsOnlyTrackedWebServices(t *testing.T) {
	e := newTestEnv(t)
	addProjectService(e, "svc_2", nil)
	ctx := context.Background()

	rows, err := e.svc.Tracked(ctx, "org_1", "prj_1")
	if err != nil {
		t.Fatalf("tracked: %v", err)
	}
	if len(rows) != 1 || rows[0].ServiceID != "svc_1" {
		t.Fatalf("tracked = %+v", rows)
	}
	cands, err := e.svc.Candidates(ctx, "org_1", "prj_1")
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != "svc_2" {
		t.Fatalf("candidates = %+v", cands)
	}
}

func TestTrackedAndCandidatesEmptyWithoutCapability(t *testing.T) {
	e := newTestEnv(t)
	addProjectService(e, "svc_2", nil)
	e.org.projectCaps = map[string][]string{"prj_1": {}}
	ctx := context.Background()

	rows, err := e.svc.Tracked(ctx, "org_1", "prj_1")
	if err != nil || len(rows) != 0 {
		t.Fatalf("tracked = %+v, %v", rows, err)
	}
	cands, err := e.svc.Candidates(ctx, "org_1", "prj_1")
	if err != nil || len(cands) != 0 {
		t.Fatalf("candidates = %+v, %v", cands, err)
	}
}

func TestTrackedServiceSeesOnlyItsOwnConnection(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	addProjectService(e, "svc_2", nil)
	if err := e.svc.Track(context.Background(), "org_1", "usr_1", "svc_2", "env_1"); err != nil {
		t.Fatalf("track svc_2: %v", err)
	}

	rows, err := e.svc.Tracked(context.Background(), "org_1", "prj_1")
	if err != nil {
		t.Fatalf("tracked: %v", err)
	}
	byID := map[string]TrackedService{}
	for _, r := range rows {
		byID[r.ServiceID] = r
	}
	if byID["svc_1"].ConnectionStatus == "" || byID["svc_1"].DataStatus != dataStatusEmpty {
		t.Fatalf("svc_1 lost its connection or data status: %+v", byID["svc_1"])
	}
	other := byID["svc_2"]
	if other.ConnectionStatus != "" || other.DataStatus != "" || other.SiteID != "" {
		t.Fatalf("svc_2 sees another service's connection or site: %+v", other)
	}
}

func TestTrackRefusesServicesOutsideTheScope(t *testing.T) {
	e := newTestEnv(t)
	addProjectService(e, "svc_db", func(s *core.Service) { s.Source.Type = core.SourceDatabase })
	addProjectService(e, "svc_worker", func(s *core.Service) { s.Source.Type = core.SourceWorker })
	addProjectService(e, "svc_port0", func(s *core.Service) { s.Port = 0 })
	addProjectService(e, "svc_private", func(s *core.Service) { s.Public = false })
	addProjectService(e, "svc_platform", func(s *core.Service) { s.Platform = "postgres" })
	e.org.services["svc_other"] = &core.Service{ID: "svc_other", ProjectID: "prj_2", Source: core.Source{Type: core.SourceGit}, Port: 8080, Public: true}
	e.org.projectCaps = map[string][]string{"prj_1": {core.CapabilityAnalytics}, "prj_2": {}}
	e.org.envs["env_2"] = &core.Environment{ID: "env_2", ProjectID: "prj_2", Kind: core.EnvProduction}

	for _, tc := range []struct{ svc, env string }{
		{"svc_db", "env_1"}, {"svc_worker", "env_1"}, {"svc_port0", "env_1"},
		{"svc_private", "env_1"}, {"svc_platform", "env_1"}, {"svc_other", "env_2"},
		{"svc_missing", "env_1"},
	} {
		err := e.svc.Track(context.Background(), "org_1", "usr_1", tc.svc, tc.env)
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("track %s: err = %v, want not found", tc.svc, err)
		}
	}
}

func TestUntrackedSiblingGetsNoAnalyticsEntryPoint(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	addProjectService(e, "svc_2", nil)
	ctx := context.Background()

	if _, err := e.svc.Connect(ctx, ConnectRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_2", EnvironmentID: "env_1",
		ProviderID: "anp_1", ReturnTo: testReturnTo, DataDomain: "example.com",
	}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("connect: %v", err)
	}
	if _, err := e.svc.Report(ctx, ReportRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_2", EnvironmentID: "env_1",
		DataDomain: "example.com", Card: "breakdown/browser",
	}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("report: %v", err)
	}
	if _, err := e.svc.Site(ctx, "org_1", "usr_1", "svc_2", "env_1", "example.com"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("site: %v", err)
	}
}

// A binding row outside production does not track a service.
func TestTrackedIgnoresNonProductionBindings(t *testing.T) {
	e := newTestEnv(t)
	addProjectService(e, "svc_2", nil)
	e.org.bindings["svc_2|env_preview"] = &core.AnalyticsBinding{ID: "ab_p", OrgID: "org_1", ServiceID: "svc_2", EnvironmentID: "env_preview", SiteID: "site_x"}
	ctx := context.Background()

	rows, err := e.svc.Tracked(ctx, "org_1", "prj_1")
	if err != nil || len(rows) != 1 || rows[0].ServiceID != "svc_1" {
		t.Fatalf("tracked = %+v, %v", rows, err)
	}
	cands, err := e.svc.Candidates(ctx, "org_1", "prj_1")
	if err != nil || len(cands) != 1 || cands[0].ID != "svc_2" {
		t.Fatalf("candidates = %+v, %v", cands, err)
	}
}
