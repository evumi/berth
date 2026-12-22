package georouting

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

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
