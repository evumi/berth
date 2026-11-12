package sqlite

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// The project listings return, per service and environment, exactly what the per-pair reads
// return (same row chosen on created_at ties, same domain order), and nothing of the org's
// other projects.
func TestProjectListingsMatchPerPairReads(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	other := buildGraph(t, db, "other", 2) // another org: must never show up
	os := db.Org(g.org.ID)

	api := &core.Service{ProjectID: g.project.ID, Slug: "api", Name: "api", Port: 9000, Source: core.Source{Type: core.SourceImage, Image: "api:1"}}
	api.Defaults()
	must(t, os.CreateService(ctx, api))
	side := &core.Project{Slug: "side", Name: "Side"}
	sideEnv, err := os.CreateProject(ctx, side)
	must(t, err)
	sideSvc := &core.Service{ProjectID: side.ID, Slug: "s", Name: "s", Source: core.Source{Type: core.SourceImage, Image: "s:1"}}
	sideSvc.Defaults()
	must(t, os.CreateService(ctx, sideSvc))

	t0 := time.Unix(1_800_000_000, 0)
	dep := func(svc, env string, st core.DeployStatus, at time.Time) *core.Deployment {
		d := &core.Deployment{ServiceID: svc, EnvironmentID: env, Status: st, Trigger: "manual", CreatedAt: at}
		must(t, os.CreateDeployment(ctx, d))
		return d
	}
	ins := func(d *core.Deployment, st core.InstanceState) {
		must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: d.ID, NodeID: "n", State: st, Weight: 1}))
	}
	// api/prod: an older live, then two failures created in the same second (rowid decides).
	live := dep(api.ID, g.prod.ID, core.DeployLive, t0)
	ins(live, core.InstanceHealthy)
	ins(live, core.InstanceDraining)
	ins(live, core.InstanceStopped)
	dep(api.ID, g.prod.ID, core.DeployFailed, t0.Add(time.Minute))
	dep(api.ID, g.prod.ID, core.DeployFailed, t0.Add(time.Minute))
	// api/preview: two live rows in the same second; the later insert is the live one.
	dep(api.ID, g.preview.ID, core.DeployLive, t0)
	ins(dep(api.ID, g.preview.ID, core.DeployLive, t0), core.InstanceStarting)
	ins(dep(sideSvc.ID, sideEnv.ID, core.DeployLive, t0), core.InstanceHealthy)
	for _, d := range []*core.Domain{
		{ServiceID: api.ID, EnvironmentID: g.prod.ID, Hostname: "z-api.example.com", Generated: true, CreatedAt: t0},
		{ServiceID: api.ID, EnvironmentID: g.prod.ID, Hostname: "a-api.example.com", CreatedAt: t0.Add(time.Second)},
		{ServiceID: api.ID, EnvironmentID: g.preview.ID, Hostname: "pr.example.com", CreatedAt: t0},
		{ServiceID: sideSvc.ID, EnvironmentID: sideEnv.ID, Hostname: "side.example.com", CreatedAt: t0},
	} {
		must(t, os.CreateDomain(ctx, d))
	}

	latest, err := os.ProjectLatestDeployments(ctx, g.project.ID)
	must(t, err)
	lives, err := os.ProjectLiveDeployments(ctx, g.project.ID)
	must(t, err)
	active, err := os.ProjectServiceInstances(ctx, g.project.ID)
	must(t, err)
	domains, err := os.ProjectDomains(ctx, g.project.ID)
	must(t, err)

	type key struct{ svc, env string }
	byPair := func(n int, at func(int) key) map[key][]int {
		m := map[key][]int{}
		for i := 0; i < n; i++ {
			m[at(i)] = append(m[at(i)], i)
		}
		return m
	}
	lat := byPair(len(latest), func(i int) key { return key{latest[i].ServiceID, latest[i].EnvironmentID} })
	liv := byPair(len(lives), func(i int) key { return key{lives[i].ServiceID, lives[i].EnvironmentID} })
	act := byPair(len(active), func(i int) key { return key{active[i].ServiceID, active[i].EnvironmentID} })
	dom := byPair(len(domains), func(i int) key { return key{domains[i].ServiceID, domains[i].EnvironmentID} })
	pairs := 0
	for _, svc := range []string{g.service.ID, api.ID} {
		for _, env := range []string{g.prod.ID, g.preview.ID} {
			k := key{svc, env}
			want, err := os.Deployments(ctx, svc, env, 1)
			must(t, err)
			if len(want) != len(lat[k]) || len(want) == 1 && !reflect.DeepEqual(want[0], latest[lat[k][0]]) {
				t.Fatalf("%v latest %v, want %+v", k, lat[k], want)
			}
			wl, err := os.LiveDeployment(ctx, svc, env)
			switch {
			case errors.Is(err, core.ErrNotFound):
				if len(liv[k]) != 0 {
					t.Fatalf("%v: live listed without one", k)
				}
			case err != nil:
				t.Fatal(err)
			case len(liv[k]) != 1 || !reflect.DeepEqual(*wl, lives[liv[k][0]]):
				t.Fatalf("%v live %v, want %+v", k, liv[k], wl)
			}
			wi, err := os.ServiceInstances(ctx, svc, env)
			must(t, err)
			if len(wi) != len(act[k]) {
				t.Fatalf("%v instances %v, want %+v", k, act[k], wi)
			}
			for n, i := range act[k] {
				if !reflect.DeepEqual(wi[n], active[i]) {
					t.Fatalf("%v instance %d: %+v, want %+v", k, n, active[i], wi[n])
				}
			}
			wd, err := os.Domains(ctx, svc, env)
			must(t, err)
			if len(wd) != len(dom[k]) {
				t.Fatalf("%v domains %v, want %+v", k, dom[k], wd)
			}
			for n, i := range dom[k] {
				if !reflect.DeepEqual(wd[n], domains[i]) {
					t.Fatalf("%v domain %d: %+v, want %+v", k, n, domains[i], wd[n])
				}
			}
			pairs += len(lat[k])
		}
	}
	if pairs != len(latest) || len(latest) != 3 || len(lives) != 3 || len(active) != 4 || len(domains) != 4 {
		t.Fatalf("rows outside the project: latest=%d live=%d active=%d domains=%d", len(latest), len(lives), len(active), len(domains))
	}
	if latest := latest[lat[key{api.ID, g.prod.ID}][0]]; latest.Status != core.DeployFailed {
		t.Fatalf("api/prod latest %+v", latest)
	}
	for _, l := range [][]string{rowIDs(latest), rowIDs(lives), rowIDs(active), rowIDs(domains)} {
		for _, id := range l {
			if id == other.deployment.ID || id == other.instance.ID || id == other.domain.ID {
				t.Fatalf("another org's row %s", id)
			}
		}
	}
}

func rowIDs[T any](l []T) []string {
	var out []string
	for _, v := range l {
		out = append(out, reflect.ValueOf(v).FieldByName("ID").String())
	}
	return out
}

// LiveInstance is the system lookup of the agent event path: any org, live states only.
func TestLiveInstance(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	sys := db.System()
	for _, g := range []*graph{a, b} {
		got, err := sys.LiveInstance(ctx, g.instance.ID)
		must(t, err)
		if got.ID != g.instance.ID || got.OrgID != g.org.ID || got.DeploymentID != g.deployment.ID || got.State != core.InstanceHealthy {
			t.Fatalf("live instance %+v", got)
		}
	}
	os := db.Org(a.org.ID)
	for _, st := range []core.InstanceState{core.InstanceStarting, core.InstanceDraining} {
		must(t, os.UpdateInstanceRouting(ctx, a.instance.ID, "", st, 0))
		if got, err := sys.LiveInstance(ctx, a.instance.ID); err != nil || got.State != st {
			t.Fatalf("%s: %+v, %v", st, got, err)
		}
	}
	for _, st := range []core.InstanceState{core.InstanceStopped, core.InstanceFailed} {
		must(t, os.UpdateInstanceRouting(ctx, a.instance.ID, "", st, 0))
		if _, err := sys.LiveInstance(ctx, a.instance.ID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s instance: %v", st, err)
		}
	}
	if _, err := sys.LiveInstance(ctx, "ins_missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if got, err := sys.LiveInstance(ctx, b.instance.ID); err != nil || got.OrgID != b.org.ID {
		t.Fatalf("other org's instance after A's changes: %+v, %v", got, err)
	}
}
