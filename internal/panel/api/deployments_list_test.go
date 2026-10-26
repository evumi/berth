package api

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The deployment list pages with an opaque cursor and filters by environment and status; each
// item says whether retention pruned its logs.
func TestDeploymentListFiltersAndCursor(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	o := "/orgs/" + w.orgA + "/services/" + w.svc2 + "/deployments"
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 7; i++ {
		env := w.prod
		if i%2 == 1 {
			env = w.preview
		}
		// Two share each timestamp: the cursor breaks ties.
		d := &core.Deployment{ServiceID: w.svc2, EnvironmentID: env, Trigger: "push", CreatedAt: base.Add(time.Duration(i/2) * time.Second)}
		if err := os.CreateDeployment(ctx, d); err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			if err := os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployFailed, "boom", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	all := map[string]bool{}
	var pages int
	for next := ""; ; pages++ {
		var page list[core.Deployment]
		q := "?limit=3"
		if next != "" {
			q += "&before=" + url.QueryEscape(next)
		}
		c.must(200, "GET", o+q, nil, &page)
		for _, d := range page.Items {
			if all[d.ID] {
				t.Fatalf("%s listed twice", d.ID)
			}
			all[d.ID] = true
		}
		if page.Next == "" {
			break
		}
		next = page.Next
	}
	// w.svc2 already had one deployment from setupWorld.
	if len(all) != 8 || pages != 2 {
		t.Fatalf("paged %d deployments in %d pages", len(all), pages+1)
	}

	var failed list[core.Deployment]
	c.must(200, "GET", o+"?status=failed,cancelled&environment="+w.prod, nil, &failed)
	if len(failed.Items) != 2 {
		t.Fatalf("failed in production = %d", len(failed.Items))
	}
	for _, d := range failed.Items {
		if d.Status != core.DeployFailed || d.EnvironmentID != w.prod {
			t.Fatalf("filter leaked %+v", d)
		}
	}

	// logs_pruned is always present.
	n, err := os.PruneDeployLogs(ctx, w.svc2, w.prod, store.DeployLogRetention{Keep: 1, Since: time.Now()})
	if err != nil || n == 0 {
		t.Fatalf("prune = %d, %v", n, err)
	}
	r := c.must(200, "GET", o+"?status=failed&environment="+w.prod, nil, nil)
	if !strings.Contains(string(r.body), `"logs_pruned":true`) {
		t.Fatalf("no logs_pruned in %s", r.body)
	}

	for _, bad := range []string{"?status=nope", "?status=failed,", "?before=garbage", "?before=d1.!!"} {
		if r := c.do("GET", o+bad, nil); r.status != 422 {
			t.Fatalf("%s: %d", bad, r.status)
		}
	}
}
