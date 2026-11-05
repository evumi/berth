package templates

import (
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
)

// A release is reviewed once for both lists; a digest only one of them knows would let the
// upgrade configure analytics that deployment then refuses.
func TestEvumiReleasesAreReviewedLeaseImages(t *testing.T) {
	for _, r := range EvumiMultiNodeReleases {
		if !slices.Contains(duckdb.ReviewedLeaseImages, r.Analytics) || r.App == "" || r.Version == "" {
			t.Errorf("release %+v is not reviewed for the lease", r)
		}
		// Both run the lease across nodes: they advertise an instance alias, and deployment
		// admits a lease app only on these images.
		if !slices.Contains(duckdb.InstanceAliasImages, r.App) || !slices.Contains(duckdb.InstanceAliasImages, r.Analytics) {
			t.Errorf("release %+v is not reviewed for instance aliases", r)
		}
	}
}

func TestLeaseAnalyticsKeepsObjectStorage(t *testing.T) {
	r2 := &core.DuckDBR2{Bucket: "evumi-data", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "evumi"}
	cur := &core.Service{Replicas: 1, Strategy: core.StrategyBlueGreen, VolumeOverlap: true,
		DuckDB:  &core.DuckDB{Handoff: "evumi-v1", Storage: core.DuckDBStorageR2, R2: r2, MountPath: "/data/analytics"},
		Volumes: []core.Volume{{Name: "evumi-analytics", MountPath: "/data/analytics"}}}
	next := LeaseAnalytics(cur, &EvumiRelease{Analytics: "img"}, cur.DuckDB.R2)
	if !duckdb.LeaseUpgrade(cur.DuckDB, next.DuckDB) || duckdb.Locked(&core.DuckDB{Storage: core.DuckDBStorageR2, R2: r2, MountPath: "/data/analytics"}, &core.DuckDB{Storage: core.DuckDBStorageR2, R2: next.DuckDB.R2, MountPath: next.DuckDB.MountPath}) {
		t.Fatal("an R2 installation must keep its bucket, prefix and mount path")
	}
	if cur.DuckDB.Handoff != "evumi-v1" || len(cur.Volumes) != 1 {
		t.Fatal("the current service was modified")
	}
	if len(next.Volumes) != 0 || next.Replicas != 2 || next.VolumeOverlap {
		t.Fatalf("next %+v", next)
	}
}

func TestLeaseRedisNeverShrinks(t *testing.T) {
	for _, tc := range []struct{ cur, want int }{{1, 3}, {2, 3}, {3, 3}, {5, 5}} {
		cur := &core.Service{Replicas: tc.cur}
		if got := LeaseRedis(cur).Replicas; got != tc.want || cur.Replicas != tc.cur {
			t.Errorf("%d members: got %d, want %d", tc.cur, got, tc.want)
		}
	}
}

// The seed runs one writer whatever the app ran on its overlapping volume.
func TestLeaseAppSeedsWithOneWriter(t *testing.T) {
	cur := &core.Service{Replicas: 2, VolumeOverlap: true, Strategy: core.StrategyBlueGreen, Volumes: []core.Volume{{Name: "control", MountPath: "/data/control"}}}
	r := &EvumiRelease{App: "app@sha256:1"}
	seed := LeaseApp(cur, r, StepAppSeed)
	seed.Defaults()
	if seed.Replicas != 1 || !seed.Stateful || seed.Strategy != core.StrategyRecreate || len(seed.Volumes) != 1 {
		t.Fatalf("seed %+v", seed)
	}
	if spread := LeaseApp(&seed, r, StepAppSpread); spread.Replicas != 2 || len(spread.Volumes) != 0 {
		t.Fatalf("spread %+v", spread)
	}
}
