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
