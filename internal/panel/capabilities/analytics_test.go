package capabilities

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestAnalyticsCapabilityTogglesOnlyWithoutBindings(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", core.CapabilityAnalytics, true, "", "owner"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	must(os.CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: "prj1", Name: "a", Slug: "a"}))
	must(os.CreateService(ctx, &core.Service{ID: "svc_b", ProjectID: "prj1", Name: "b", Slug: "b"}))
	must(os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "bnd_a", OrgID: "org1", ServiceID: "svc_a", EnvironmentID: f.prod.ID}))

	_, _, err := f.m.Set(ctx, "org1", "prj1", core.CapabilityAnalytics, false, "", "owner")
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != "analytics_in_use" || ce.Status != 409 {
		t.Fatalf("disable with a binding: %v", err)
	}
	if caps, _ := os.ProjectCapabilities(ctx, "prj1"); !slices.Contains(caps, core.CapabilityAnalytics) {
		t.Fatal("refused disable changed the capability")
	}

	must(os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "bnd_b", OrgID: "org1", ServiceID: "svc_b", EnvironmentID: f.prod.ID}))
	if err := os.DeleteAnalyticsBinding(ctx, "svc_a", f.prod.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", core.CapabilityAnalytics, false, "", "owner"); err == nil {
		t.Fatal("another service's binding still blocks the disable")
	}
	must(os.DeleteAnalyticsBinding(ctx, "svc_b", f.prod.ID))
	if _, _, err := f.m.Set(ctx, "org1", "prj1", core.CapabilityAnalytics, false, "", "owner"); err != nil {
		t.Fatalf("disable without bindings: %v", err)
	}
}

func TestAnalyticsInUseIgnoresOtherProjects(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", core.CapabilityAnalytics, true, "", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_x", ProjectID: "prj1", Name: "x", Slug: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "bnd_x", OrgID: "org1", ServiceID: "svc_x", EnvironmentID: f.prod.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.CreateProject(ctx, &core.Project{ID: "prj3", Name: "three"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj3", core.CapabilityAnalytics, true, "", "owner"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj3", core.CapabilityAnalytics, false, "", "owner"); err != nil {
		t.Fatalf("disable a project with no bindings while another project has one: %v", err)
	}
}
