package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestBrowserCheckCounts(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "checks", 333)
	o := db.Org(g.org.ID)
	other := &core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-8", PRNumber: 8, PRRepoID: 333}
	must(t, o.CreateEnvironment(ctx, other))
	hour := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	count := func(env, kind string, at time.Time, n int64) core.BrowserCheckCount {
		return core.BrowserCheckCount{EnvironmentID: env, Hour: at, Kind: kind, Count: n}
	}
	render := func(kind core.EnvKind, from, to time.Time) string {
		t.Helper()
		got, err := o.BrowserCheckCounts(ctx, g.project.ID, kind, from, to)
		must(t, err)
		out := ""
		for _, c := range got {
			out += fmt.Sprintf("%d %s=%d;", c.Hour.Hour(), c.Kind, c.Count)
		}
		return out
	}

	since, err := o.BrowserCheckSince(ctx, g.project.ID, core.EnvProduction)
	must(t, err)
	if !since.IsZero() {
		t.Fatalf("since without counts: %v", since)
	}
	must(t, o.AddBrowserCheckCounts(ctx, []core.BrowserCheckCount{
		count(g.prod.ID, core.CheckPages, hour, 10),
		count(g.prod.ID, core.CheckLight, hour.Add(time.Hour), 1),
		count(g.preview.ID, core.CheckPages, hour, 2),
		count(other.ID, core.CheckPages, hour, 3),
	}))
	// Added to what is there.
	must(t, o.AddBrowserCheckCounts(ctx, []core.BrowserCheckCount{count(g.prod.ID, core.CheckPages, hour, 5)}))

	for _, tt := range []struct {
		name     string
		kind     core.EnvKind
		from, to time.Time
		want     string
	}{
		{"production", core.EnvProduction, hour, hour.Add(2 * time.Hour), "10 pages=15;11 light=1;"},
		{"previews are summed", core.EnvPreview, hour, hour.Add(2 * time.Hour), "10 pages=5;"},
		{"to is exclusive", core.EnvProduction, hour, hour.Add(time.Hour), "10 pages=15;"},
		{"from", core.EnvProduction, hour.Add(time.Hour), hour.Add(2 * time.Hour), "11 light=1;"},
	} {
		if got := render(tt.kind, tt.from, tt.to); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
	if since, err = o.BrowserCheckSince(ctx, g.project.ID, core.EnvProduction); err != nil || !since.Equal(hour) {
		t.Fatalf("since = %v %v", since, err)
	}
	for _, bad := range []core.BrowserCheckCount{count(g.prod.ID, "people", hour, 1), count(g.prod.ID, core.CheckPages, hour, 0), count("", core.CheckPages, hour, 1)} {
		if err := o.AddBrowserCheckCounts(ctx, []core.BrowserCheckCount{bad}); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}

	must(t, db.System().PruneBrowserCheckCounts(ctx, hour.Add(time.Hour)))
	if got := render(core.EnvProduction, hour, hour.Add(2*time.Hour)); got != "11 light=1;" {
		t.Errorf("after pruning: %q", got)
	}
	// Deleting the project takes its counts with it.
	must(t, o.DeleteProject(ctx, g.project.ID))
	var left int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM browser_check_hourly`).Scan(&left))
	if left != 0 {
		t.Errorf("%d rows left", left)
	}
}
