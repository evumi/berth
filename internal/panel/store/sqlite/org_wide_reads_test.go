package sqlite

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestOrgWideReadsCrossTenant(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "beta", 2)
	// A second project, so the org-wide read has more than one to cover.
	os := db.Org(a.org.ID)
	second := &core.Project{Slug: "second", Name: "Second"}
	_, err := os.CreateProject(ctx, second)
	must(t, err)
	extra := &core.Service{ProjectID: second.ID, Slug: "api", Name: "api", Source: core.Source{Type: core.SourceImage, Image: "example.com/api"}}
	extra.Defaults()
	must(t, os.CreateService(ctx, extra))

	for _, g := range []*graph{a, b} {
		os := db.Org(g.org.ID)
		projects, err := os.Projects(ctx)
		must(t, err)
		var services []core.Service
		var envs []core.Environment
		for _, p := range projects {
			s, err := os.Services(ctx, p.ID)
			must(t, err)
			services = append(services, s...)
			e, err := os.Environments(ctx, p.ID)
			must(t, err)
			envs = append(envs, e...)
		}
		gotServices, err := os.OrgServices(ctx)
		must(t, err)
		gotEnvs, err := os.OrgEnvironments(ctx)
		must(t, err)
		byID := func(a, b core.Service) int { return strings.Compare(a.ID, b.ID) }
		slices.SortFunc(services, byID)
		slices.SortFunc(gotServices, byID)
		envID := func(a, b core.Environment) int { return strings.Compare(a.ID, b.ID) }
		slices.SortFunc(envs, envID)
		slices.SortFunc(gotEnvs, envID)
		if !reflect.DeepEqual(gotServices, services) {
			t.Fatalf("%s services:\ngot  %+v\nwant %+v", g.org.Slug, gotServices, services)
		}
		if !reflect.DeepEqual(gotEnvs, envs) {
			t.Fatalf("%s environments:\ngot  %+v\nwant %+v", g.org.Slug, gotEnvs, envs)
		}
	}
}
