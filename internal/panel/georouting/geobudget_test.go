package georouting

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// Every host carries the full rule list, so the profiles of enough opted-in domains would push
// a message past the control stream's 16 MiB limit. The geo share of one push stays bounded,
// by the same hosts every time, and a small rule list keeps every host.
func TestEdgeInputBoundsGeoProfileBytes(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	if err := mem.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil); err != nil {
		t.Fatal(err)
	}
	env, err := mem.Org("org").CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	if err != nil {
		t.Fatal(err)
	}
	geoService(t, mem, "org", "project", "svc")
	var rules []core.GeoRule
	for a := 'A'; a <= 'Z' && len(rules) < 249; a++ {
		for b := 'A'; b <= 'Z' && len(rules) < 249; b++ {
			if c := string(a) + string(b); c != "ZZ" && c != "XX" {
				rules = append(rules, core.GeoRule{Country: c, Regions: []string{"us", "eu", "asia"}})
			}
		}
	}
	var ds []core.Domain
	for i := range 1500 {
		ds = append(ds, core.Domain{ID: fmt.Sprintf("dom_%04d", i), OrgID: "org", ServiceID: "svc", EnvironmentID: env.ID})
	}
	for _, tc := range []struct {
		name  string
		rules []core.GeoRule
		all   bool
	}{
		{"every country", rules, false},
		{"a few countries", rules[:3], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := readyGeo(t, mem, tc.rules)
			var first []string
			for range 2 {
				// A reverse order must not change which hosts keep geo routing.
				slices.Reverse(ds)
				input, err := m.EdgeInput(ctx, ds)
				if err != nil {
					t.Fatal(err)
				}
				var with []string
				total := 0
				for id, h := range input.Hosts {
					if h.Geo != nil {
						b, _ := json.Marshal(h.Geo)
						total += len(b)
						with = append(with, id)
					}
				}
				slices.Sort(with)
				if total > maxGeoBytes {
					t.Fatalf("%d bytes of geo profiles, budget %d", total, maxGeoBytes)
				}
				if tc.all != (len(with) == len(ds)) || len(with) == 0 {
					t.Fatalf("%d of %d hosts kept geo routing (%d bytes)", len(with), len(ds), total)
				}
				if first != nil && !slices.Equal(first, with) {
					t.Fatal("a different set of hosts kept geo routing on the second push")
				}
				first = with
			}
		})
	}
}

// Truncation must keep the oldest domains (by CreatedAt, ID tie-breaker) so adding a new domain
// with a lexicographically smaller random dom_ ID never evicts an existing domain, and View()
// must surface the degraded state instead of silently reporting active.
func TestEdgeInputTruncatesOldestFirstAndSurfacesDegradedView(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	if err := mem.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil); err != nil {
		t.Fatal(err)
	}
	env, err := mem.Org("org").CreateProject(ctx, &core.Project{ID: "project", Slug: "project"})
	if err != nil {
		t.Fatal(err)
	}
	geoService(t, mem, "org", "project", "svc")
	var rules []core.GeoRule
	for a := 'A'; a <= 'Z' && len(rules) < 249; a++ {
		for b := 'A'; b <= 'Z' && len(rules) < 249; b++ {
			if c := string(a) + string(b); c != "ZZ" && c != "XX" {
				rules = append(rules, core.GeoRule{Country: c, Regions: []string{"us", "eu", "asia"}})
			}
		}
	}
	m := readyGeo(t, mem, rules)
	m.c.Routes = routesFunc(func(context.Context) error { return nil })
	m.sync(ctx)

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var ds []core.Domain
	// Old domains have lexicographically large IDs ("dom_zzz_*"); newer domains have small IDs ("dom_000_*").
	for i := range 1400 {
		ds = append(ds, core.Domain{
			ID:            fmt.Sprintf("dom_zzz_%04d", i),
			OrgID:         "org",
			ServiceID:     "svc",
			EnvironmentID: env.ID,
			CreatedAt:     base.Add(time.Duration(i) * time.Second),
		})
	}
	for i := range 100 {
		ds = append(ds, core.Domain{
			ID:            fmt.Sprintf("dom_000_%04d", i),
			OrgID:         "org",
			ServiceID:     "svc",
			EnvironmentID: env.ID,
			CreatedAt:     base.Add(24*time.Hour + time.Duration(i)*time.Second),
		})
	}
	input, err := m.EdgeInput(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for _, d := range ds {
		if input.Hosts[d.ID].Geo != nil {
			kept++
		}
	}
	if kept == 0 || kept >= len(ds) {
		t.Fatalf("expected partial truncation, kept %d of %d", kept, len(ds))
	}
	// The oldest domain (dom_zzz_0000) MUST keep geo routing; the newest (dom_000_0099) MUST be dropped.
	if input.Hosts["dom_zzz_0000"].Geo == nil {
		t.Fatal("oldest domain dom_zzz_0000 was evicted by a newer domain with a smaller ID")
	}
	if input.Hosts["dom_000_0099"].Geo != nil {
		t.Fatal("newest domain dom_000_0099 kept geo routing ahead of older domains")
	}

	view, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantDropped := len(ds) - kept
	if view.State != "degraded" || view.DroppedHosts != wantDropped || !strings.Contains(view.Error, fmt.Sprintf("%d", wantDropped)) {
		t.Fatalf("View() while truncated = {State:%q DroppedHosts:%d Error:%q}, want degraded with %d dropped", view.State, view.DroppedHosts, view.Error, wantDropped)
	}

	// Once domains fit within budget again, View() recovers to active without dropped error.
	if _, err := m.EdgeInput(ctx, ds[:10]); err != nil {
		t.Fatal(err)
	}
	view, err = m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if view.State != "active" || view.DroppedHosts != 0 || view.Error != "" {
		t.Fatalf("View() after recovery = {State:%q DroppedHosts:%d Error:%q}, want active", view.State, view.DroppedHosts, view.Error)
	}
}
