package sqlite

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type depSpec struct {
	env    string // "prod" or "preview"
	status core.DeployStatus
	age    time.Duration
}

// seedDeps creates a second service of g ("api", so the graph's own live deployment does not
// count) and its deployments, each with a build log and an event; it returns the service id
// and the deployment ids in spec order.
func seedDeps(t *testing.T, db *DB, g *graph, now time.Time, specs []depSpec) (string, []string) {
	t.Helper()
	ctx := context.Background()
	os := db.Org(g.org.ID)
	svc := &core.Service{ProjectID: g.project.ID, Slug: "api", Name: "api", Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
	svc.Defaults()
	must(t, os.CreateService(ctx, svc))
	out := make([]string, len(specs))
	for i, sp := range specs {
		env := g.prod.ID
		if sp.env == "preview" {
			env = g.preview.ID
		}
		d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env, Trigger: "push", CreatedAt: now.Add(-sp.age)}
		must(t, os.CreateDeployment(ctx, d))
		must(t, os.AppendBuildLog(ctx, d.ID, []byte(fmt.Sprintf("log %d\n", i))))
		must(t, os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, Message: "queued"}))
		if sp.status != core.DeployQueued {
			must(t, os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, sp.status, "", now))
		}
		out[i] = d.ID
	}
	return svc.ID, out
}

func repeat(n int, s depSpec, step time.Duration) []depSpec {
	out := make([]depSpec, n)
	for i := range out {
		out[i] = s
		out[i].age = s.age + time.Duration(n-1-i)*step // later entries are newer
	}
	return out
}

func TestPruneDeployLogs(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now().UTC()
	sup := core.DeploySuperseded
	cases := []struct {
		name   string
		specs  []depSpec
		pruned []int // indexes into specs pruned after pruning both environments
	}{
		{"under both limits", repeat(5, depSpec{"prod", sup, time.Hour}, time.Minute), nil},
		{"exactly ten recent", repeat(10, depSpec{"prod", sup, time.Hour}, time.Minute), nil},
		{"twelve recent: two oldest go", repeat(12, depSpec{"prod", sup, time.Hour}, time.Minute), []int{0, 1}},
		{"old ones go even under ten", append(repeat(3, depSpec{"prod", core.DeployFailed, 6 * day}, time.Minute),
			repeat(2, depSpec{"prod", sup, time.Hour}, time.Minute)...), []int{0, 1, 2}},
		{"just inside five days stays", []depSpec{{"prod", sup, 5*day - time.Hour}, {"prod", sup, time.Hour}}, nil},
		{"live is kept however old", append([]depSpec{{"prod", core.DeployLive, 30 * day}},
			repeat(12, depSpec{"prod", core.DeployFailed, time.Hour}, time.Minute)...), []int{1, 2}},
		{"running is kept however old", []depSpec{{"prod", core.DeployBuilding, 9 * day}, {"prod", core.DeployQueued, 8 * day},
			{"prod", core.DeployCancelled, 7 * day}}, []int{2}},
		{"every terminal status but live is prunable", []depSpec{{"prod", core.DeployFailed, 6 * day}, {"prod", core.DeployRolledBack, 6 * day},
			{"prod", core.DeploySuperseded, 6 * day}, {"prod", core.DeployCancelled, 6 * day}, {"prod", core.DeployLive, 6 * day}}, []int{0, 1, 2, 3}},
		// The live and running ones still count towards the ten newest.
		{"live counts towards ten", append(repeat(10, depSpec{"prod", sup, 2 * time.Hour}, time.Minute),
			depSpec{"prod", core.DeployLive, time.Hour}), []int{0}},
		{"previews do not evict production", append(repeat(3, depSpec{"prod", sup, 2 * day}, time.Minute),
			repeat(15, depSpec{"preview", sup, time.Hour}, time.Minute)...), []int{3, 4, 5, 6, 7}},
		{"production does not evict previews", append(repeat(3, depSpec{"preview", sup, 2 * day}, time.Minute),
			repeat(15, depSpec{"prod", sup, time.Hour}, time.Minute)...), []int{3, 4, 5, 6, 7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := openTest(t)
			g := buildGraph(t, db, "alpha", 1)
			os := db.Org(g.org.ID)
			svc, ids := seedDeps(t, db, g, now, tc.specs)
			r := store.DeployLogRetention{Keep: 10, Since: now.Add(-5 * day), Batch: 2}
			n := 0
			for _, env := range []string{g.prod.ID, g.preview.ID} {
				k, err := os.PruneDeployLogs(ctx, svc, env, r)
				must(t, err)
				n += k
			}
			if n != len(tc.pruned) {
				t.Fatalf("pruned %d, want %d", n, len(tc.pruned))
			}
			want := map[int]bool{}
			for _, i := range tc.pruned {
				want[i] = true
			}
			for i, id := range ids {
				d, err := os.Deployment(ctx, id)
				must(t, err)
				log, err := os.BuildLog(ctx, id)
				must(t, err)
				ev, err := os.DeployEvents(ctx, id)
				must(t, err)
				gone := len(log) == 0 && len(ev) == 0
				if d.LogsPruned != want[i] || gone != want[i] {
					t.Errorf("deployment %d (%s, %s): logs_pruned=%v log=%q events=%d, want pruned=%v", i, tc.specs[i].status, tc.specs[i].env, d.LogsPruned, log, len(ev), want[i])
				}
			}
			// Idempotent, and the original deployment of the graph (live) is untouched.
			for _, env := range []string{g.prod.ID, g.preview.ID} {
				k, err := os.PruneDeployLogs(ctx, svc, env, r)
				must(t, err)
				n += k
			}
			if n != len(tc.pruned) {
				t.Fatalf("second prune pruned %d", n)
			}
			if l, _ := os.BuildLog(ctx, g.deployment.ID); string(l) != "log alpha" {
				t.Fatalf("graph deployment log = %q", l)
			}
		})
	}
}

func TestPrunedDeploymentIgnoresLateWrites(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	svc, ids := seedDeps(t, db, g, time.Now(), []depSpec{{"prod", core.DeploySuperseded, 10 * 24 * time.Hour}})
	n, err := os.PruneDeployLogs(ctx, svc, g.prod.ID, store.DeployLogRetention{Keep: 10, Since: time.Now().Add(-time.Hour)})
	must(t, err)
	if n != 1 {
		t.Fatalf("pruned %d", n)
	}
	must(t, os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: ids[0], Message: "drained"}))
	must(t, os.AppendBuildLog(ctx, ids[0], []byte("late")))
	ev, _ := os.DeployEvents(ctx, ids[0])
	log, _ := os.BuildLog(ctx, ids[0])
	if len(ev) != 0 || len(log) != 0 {
		t.Fatalf("late writes stored: %d events, log %q", len(ev), log)
	}
	// The row itself keeps everything rollback needs.
	d, err := os.Deployment(ctx, ids[0])
	must(t, err)
	if !d.LogsPruned || d.Status != core.DeploySuperseded {
		t.Fatalf("deployment = %+v", d)
	}
}

func TestDeployLogScopes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	c := buildGraph(t, db, "charlie", 3)
	aSvc, _ := seedDeps(t, db, a, now, []depSpec{{"prod", core.DeployFailed, 6 * 24 * time.Hour}})                    // too old
	bSvc, _ := seedDeps(t, db, b, now, repeat(12, depSpec{"preview", core.DeploySuperseded, time.Hour}, time.Minute)) // too many
	seedDeps(t, db, c, now, repeat(3, depSpec{"prod", core.DeploySuperseded, time.Hour}, time.Minute))                // fine
	r := store.DeployLogRetention{Keep: 10, Since: now.Add(-5 * 24 * time.Hour)}
	scopes, err := db.System().DeployLogScopes(ctx, r)
	must(t, err)
	got := map[store.DeployScope]bool{}
	for _, s := range scopes {
		got[s] = true
	}
	want := []store.DeployScope{{OrgID: a.org.ID, ServiceID: aSvc, EnvironmentID: a.prod.ID}, {OrgID: b.org.ID, ServiceID: bSvc, EnvironmentID: b.preview.ID}}
	if len(scopes) != len(want) {
		t.Fatalf("scopes = %+v", scopes)
	}
	for _, w := range want {
		if !got[w] {
			t.Fatalf("missing scope %+v in %+v", w, scopes)
		}
	}
	for _, s := range scopes {
		_, err := db.Org(s.OrgID).PruneDeployLogs(ctx, s.ServiceID, s.EnvironmentID, r)
		must(t, err)
	}
	scopes, err = db.System().DeployLogScopes(ctx, r)
	must(t, err)
	// b keeps 12 deployments (two pruned), so it is still listed but has nothing to prune.
	for _, s := range scopes {
		n, err := db.Org(s.OrgID).PruneDeployLogs(ctx, s.ServiceID, s.EnvironmentID, r)
		must(t, err)
		if n != 0 || s.OrgID == a.org.ID {
			t.Fatalf("after the sweep, scope %+v pruned %d", s, n)
		}
	}
}

func TestDeploymentPage(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	svc, _ := seedDeps(t, db, g, time.Now(), nil)
	base := time.Now().Add(-time.Hour).UTC()
	// 24 deployments; pairs share a created_at so the cursor must break ties.
	for i := 0; i < 24; i++ {
		env := g.prod.ID
		if i%3 == 0 {
			env = g.preview.ID
		}
		d := &core.Deployment{ServiceID: svc, EnvironmentID: env, Trigger: "push", CreatedAt: base.Add(time.Duration(i/2) * time.Second)}
		must(t, os.CreateDeployment(ctx, d))
		if i%4 == 0 {
			must(t, os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployFailed, "", time.Now()))
		}
	}
	page := func(f store.DeploymentFilter) []core.Deployment {
		var out []core.Deployment
		for {
			l, err := os.DeploymentPage(ctx, svc, f)
			must(t, err)
			out = append(out, l...)
			if len(l) < f.Limit {
				return out
			}
			last := l[len(l)-1]
			f.Before = store.DeploymentCursor{At: last.CreatedAt, ID: last.ID}
		}
	}
	got := page(store.DeploymentFilter{Limit: 5})
	if len(got) != 24 {
		t.Fatalf("paged %d deployments, want 24", len(got))
	}
	seen := map[string]bool{}
	for i, d := range got {
		if seen[d.ID] {
			t.Fatalf("deployment %s listed twice", d.ID)
		}
		seen[d.ID] = true
		if i > 0 && d.CreatedAt.After(got[i-1].CreatedAt) {
			t.Fatal("not newest first")
		}
	}
	prod := page(store.DeploymentFilter{Limit: 4, EnvironmentID: g.prod.ID})
	for _, d := range prod {
		if d.EnvironmentID != g.prod.ID {
			t.Fatal("environment filter leaked")
		}
	}
	if len(prod) != 16 {
		t.Fatalf("prod = %d", len(prod))
	}
	failed := page(store.DeploymentFilter{Limit: 3, Statuses: []core.DeployStatus{core.DeployFailed, core.DeployLive}})
	if len(failed) != 6 {
		t.Fatalf("failed or live = %d", len(failed))
	}
	none := page(store.DeploymentFilter{Limit: 3, EnvironmentID: g.preview.ID, Statuses: []core.DeployStatus{core.DeployLive}})
	// Another service's deployments never show up.
	if other, _ := os.DeploymentPage(ctx, g.service.ID, store.DeploymentFilter{}); len(other) != 1 {
		t.Fatalf("graph service = %d", len(other))
	}
	if len(none) != 0 {
		t.Fatalf("preview live = %d", len(none))
	}
}
