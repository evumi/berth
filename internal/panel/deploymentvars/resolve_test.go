package deploymentvars_test

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/deploymentvars"
)

func TestProductionURLScopeAndFallback(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org_a")
	prod, err := os.CreateProject(ctx, &core.Project{ID: "project_a"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc_a", ProjectID: prod.ProjectID, Public: true}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	preview := &core.Environment{ID: "preview_a", ProjectID: prod.ProjectID, Kind: core.EnvPreview}
	if err := os.CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	d := &core.Deployment{ID: "deployment_a", OrgID: "org_a"}
	add := func(id, service, env, host string, generated bool) {
		t.Helper()
		if err := os.CreateDomain(ctx, &core.Domain{ID: id, ServiceID: service, EnvironmentID: env, Hostname: host, Generated: generated}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(env *core.Environment, want string) {
		t.Helper()
		vars, err := deploymentvars.Resolve(ctx, os, d, svc, env)
		if err != nil {
			t.Fatal(err)
		}
		if got := vars["BERTH_PROJECT_PRODUCTION_URL"]; got != want {
			t.Fatalf("production URL = %q, want %q", got, want)
		}
		if want == "" {
			if _, ok := vars["BERTH_PROJECT_PRODUCTION_URL"]; ok {
				t.Fatal("absent URL should be unset")
			}
		}
	}
	// Other services and projects cannot supply this service's production URL.
	other, err := os.CreateProject(ctx, &core.Project{ID: "project_other"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_other", ProjectID: prod.ProjectID}); err != nil {
		t.Fatal(err)
	}
	add("other_service", "svc_other", prod.ID, "other.example.com", false)
	add("other_project", svc.ID, other.ID, "other-project.example.com", false)
	check(preview, "")
	add("generated", svc.ID, prod.ID, "generated.example.com", true)
	// No preview domain is needed to obtain the production URL.
	check(preview, "https://generated.example.com")
	check(prod, "https://generated.example.com")
	add("custom", svc.ID, prod.ID, "app.example.com", false)
	check(preview, "https://app.example.com")
	check(prod, "https://app.example.com")
	add("preview", svc.ID, preview.ID, "pr.example.com", true)
	vars, err := deploymentvars.Resolve(ctx, os, d, svc, preview)
	if err != nil || vars["BERTH_PUBLIC_URL"] != "https://pr.example.com" || vars["BERTH_PROJECT_PRODUCTION_URL"] != "https://app.example.com" {
		t.Fatalf("metadata = %v, err = %v", vars, err)
	}
	vars, err = deploymentvars.Resolve(ctx, st.Org("org_other"), d, svc, preview)
	if err != nil {
		t.Fatal(err)
	}
	if vars["BERTH_PROJECT_PRODUCTION_URL"] != "" || vars["BERTH_PUBLIC_URL"] != "" {
		t.Fatal("cross-org domain exposed")
	}
	svc.Public = false
	check(preview, "")
}

type failingStore struct{}

func (failingStore) Domains(context.Context, string, string) ([]core.Domain, error) {
	return nil, errors.New("unavailable")
}
func (failingStore) Environments(context.Context, string) ([]core.Environment, error) {
	return nil, errors.New("unavailable")
}

func TestLookupFailureRetainsIdentity(t *testing.T) {
	vars, err := deploymentvars.Resolve(context.Background(), failingStore{}, &core.Deployment{ID: "dep_a"}, &core.Service{Public: true}, &core.Environment{Kind: core.EnvPreview})
	if err == nil || vars["BERTH_DEPLOYMENT_ID"] != "dep_a" || vars["BERTH_PROJECT_PRODUCTION_URL"] != "" {
		t.Fatalf("%v, %v", vars, err)
	}
}
