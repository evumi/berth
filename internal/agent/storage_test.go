package agent

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/build"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

type storageRuntime struct {
	*fakeRuntime
	during   func() // runs inside StorageUsage (a cleanup overlapping a measurement)
	measured atomic.Int32
	cleanups []*agentpb.StorageCleanup
}

func (s *storageRuntime) StorageUsage(context.Context, *agentpb.StorageReport, []string) (*docker.StorageUsage, error) {
	s.measured.Add(1)
	if s.during != nil {
		s.during()
	}
	return &docker.StorageUsage{
		Categories:      []*agentpb.StorageCategory{{Kind: docker.KindImagesUnused, Bytes: 100, ReclaimableBytes: 60}},
		BuildkitVolumes: []docker.BuildkitVolume{{Org: "org_a", Bytes: 1000}, {Org: "org_a", Preview: true, Bytes: 300}},
		Orphans:         []*agentpb.OrphanVolume{{Name: "berth-org_a-svc_a-env_a-data", SizeBytes: 77}},
	}, nil
}

func (s *storageRuntime) StorageCleanup(_ context.Context, req *agentpb.StorageCleanup, _ []string) *agentpb.StorageCleanupResult {
	s.cleanups = append(s.cleanups, req)
	if req.GetVolume() != "" {
		return &agentpb.StorageCleanupResult{DryRun: req.GetDryRun(), VolumeRemoved: req.GetVolume(), VolumeBytes: -1}
	}
	return &agentpb.StorageCleanupResult{DryRun: req.GetDryRun()}
}

func (s *storageRuntime) BuildkitVolumes(context.Context) ([]docker.BuildkitVolume, error) {
	return []docker.BuildkitVolume{{Org: "org_a", Bytes: 1000}, {Org: "org_a", Preview: true, Bytes: 300}}, nil
}

type storageBuilder struct {
	fakeBuilder
	pruned atomic.Int32
	keep   atomic.Int64
}

// The production daemon runs (BuildKit says 400 of its 900 bytes are unused); the preview
// daemon is stopped, so its whole volume is reclaimable.
func (*storageBuilder) CacheUsage(context.Context) ([]build.CacheUsage, error) {
	return []build.CacheUsage{{Org: "org_a", Running: true, Bytes: 900, Reclaimable: 400}, {Org: "org_a", Preview: true}}, nil
}
func (*storageBuilder) TempUsage(time.Duration) (int64, int64, int, error) { return 50, 20, 1, nil }
func (b *storageBuilder) PruneCache(_ context.Context, keep int64) (int64, error) {
	b.pruned.Add(1)
	b.keep.Store(keep)
	return 700, nil
}
func (*storageBuilder) PruneTempDirs(time.Duration) (int, int64, error) { return 1, 20, nil }

func newStorageDispatcher(t *testing.T) (*dispatcher, *storageRuntime, *storageBuilder) {
	rt := &storageRuntime{fakeRuntime: &fakeRuntime{}}
	b := &storageBuilder{}
	return &dispatcher{log: slog.New(slog.NewTextHandler(io.Discard, nil)), rt: rt, builder: b, dataDir: t.TempDir()}, rt, b
}

func TestStorageReportCombinesAndCaches(t *testing.T) {
	d, rt, _ := newStorageDispatcher(t)
	ctx := context.Background()
	res := d.storageReport(ctx, &agentpb.StorageReport{})
	r := res.GetStorageReport()
	if !res.Ok || r == nil {
		t.Fatalf("report %+v", res)
	}
	kinds := map[string]*agentpb.StorageCategory{}
	for _, c := range r.Categories {
		kinds[c.Kind] = c
	}
	if bc := kinds[docker.KindBuildCache]; bc == nil || bc.Bytes != 1300 || bc.ReclaimableBytes != 400+300 {
		t.Errorf("build cache %+v", bc)
	}
	if tmp := kinds[docker.KindTemp]; tmp == nil || tmp.Bytes != 50 || tmp.ReclaimableBytes != 20 {
		t.Errorf("temp %+v", tmp)
	}
	if r.DiskTotalBytes <= 0 || r.DiskFreeBytes < 0 || r.DiskPath != d.dataDir || kinds[docker.KindOther] == nil {
		t.Errorf("disk %d/%d at %q", r.DiskFreeBytes, r.DiskTotalBytes, r.DiskPath)
	}
	d.storageReport(ctx, &agentpb.StorageReport{})
	if rt.measured.Load() != 1 {
		t.Fatalf("measured %d times, want the cached report", rt.measured.Load())
	}
	d.storageReport(ctx, &agentpb.StorageReport{KeepImages: []string{"x"}}) // other protection lists
	d.storageReport(ctx, &agentpb.StorageReport{KeepImages: []string{"x"}, Fresh: true})
	if rt.measured.Load() != 3 {
		t.Fatalf("measured %d times", rt.measured.Load())
	}
}

func TestStorageCleanupGuards(t *testing.T) {
	d, rt, b := newStorageDispatcher(t)
	ctx := context.Background()
	if res := d.storageCleanup(ctx, &agentpb.StorageCleanup{OrgId: "org_a", ServiceId: "svc_a", BuildCache: true}); res.Ok {
		t.Fatal("per-service build cache cleanup was accepted")
	}
	d.cleanupMu.Lock()
	dry := d.storageCleanup(ctx, &agentpb.StorageCleanup{DryRun: true, BuildCache: true, TempDirs: true})
	if !dry.Ok || dry.GetStorageCleanup().BuildCacheBytes != 700 || dry.GetStorageCleanup().TempBytes != 20 || b.pruned.Load() != 0 {
		t.Fatalf("dry run during a cleanup %+v", dry)
	}
	if res := d.storageCleanup(ctx, &agentpb.StorageCleanup{BuildCache: true}); res.Ok {
		t.Fatal("a second cleanup ran concurrently")
	}
	d.cleanupMu.Unlock()
	d.storageReport(ctx, &agentpb.StorageReport{})
	res := d.storageCleanup(ctx, &agentpb.StorageCleanup{BuildCache: true, Images: true})
	if !res.Ok || res.GetStorageCleanup().BuildCacheBytes != 700 || b.pruned.Load() != 1 || len(rt.cleanups) != 2 {
		t.Fatalf("cleanup %+v", res)
	}
	d.storageReport(ctx, &agentpb.StorageReport{})
	if rt.measured.Load() != 2 {
		t.Fatal("a cleanup must invalidate the cached report")
	}
}

// An agent without the storage commands answers like an older agent would not: an explicit
// error, never a cleanup.
func TestStorageCommandsUnavailable(t *testing.T) {
	d := &dispatcher{log: slog.New(slog.NewTextHandler(io.Discard, nil)), rt: &fakeRuntime{}, builder: fakeBuilder{}}
	if res := d.storageReport(context.Background(), &agentpb.StorageReport{}); res.Ok {
		t.Fatal("report without a storage meter")
	}
	if res := d.storageCleanup(context.Background(), &agentpb.StorageCleanup{DryRun: true}); res.Ok {
		t.Fatal("cleanup without a storage meter")
	}
}

// The per-daemon keep capacity of node maintenance applies to the preview and the prune.
func TestStorageBuildCacheKeep(t *testing.T) {
	d, _, b := newStorageDispatcher(t)
	ctx := context.Background()
	// Running daemon: 900 bytes, 400 unused, keep 200 -> 400. Stopped preview daemon: its
	// 300-byte volume, keep 200 -> 100.
	dry := d.storageCleanup(ctx, &agentpb.StorageCleanup{DryRun: true, BuildCache: true, BuildCacheKeepBytes: 200})
	if got := dry.GetStorageCleanup().BuildCacheBytes; got != 500 {
		t.Fatalf("preview %d", got)
	}
	rep := d.storageReport(ctx, &agentpb.StorageReport{BuildCacheKeepBytes: 200})
	for _, c := range rep.GetStorageReport().Categories {
		if c.Kind == docker.KindBuildCache && c.ReclaimableBytes != 500 {
			t.Fatalf("report %+v", c)
		}
	}
	d.storageCleanup(ctx, &agentpb.StorageCleanup{BuildCache: true, BuildCacheKeepBytes: 200})
	if b.keep.Load() != 200 {
		t.Fatalf("pruned keeping %d", b.keep.Load())
	}
	if prunedBytes(1000, 600, 500) != 500 || prunedBytes(1000, 300, 500) != 300 || prunedBytes(100, 100, 500) != 0 || prunedBytes(100, 80, 0) != 80 {
		t.Fatal("prunedBytes")
	}
}

// A measurement in progress never holds up a cleanup (which holds cleanupMu), and a removed
// volume's size comes from the last report.
func TestStorageCleanupDoesNotWaitForAMeasurement(t *testing.T) {
	d, _, _ := newStorageDispatcher(t)
	ctx := context.Background()
	d.storageReport(ctx, &agentpb.StorageReport{})
	d.storage.measure.Lock()
	done := make(chan *agentpb.CommandResult, 1)
	go func() { done <- d.storageCleanup(ctx, &agentpb.StorageCleanup{Volume: "berth-org_a-svc_a-env_a-data"}) }()
	select {
	case res := <-done:
		if res.GetStorageCleanup().VolumeBytes != 77 {
			t.Fatalf("volume size %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the cleanup waited for the measurement")
	}
	d.storage.measure.Unlock()
}

// A report that was measuring while a cleanup ran is answered but not cached: the next report
// measures again instead of serving pre-cleanup numbers for 30 s.
func TestStorageMeasurementOverlappingCleanup(t *testing.T) {
	d, rt, _ := newStorageDispatcher(t)
	ctx := context.Background()
	rt.during = func() { d.storageCleanup(ctx, &agentpb.StorageCleanup{Images: true}) }
	d.storageReport(ctx, &agentpb.StorageReport{})
	rt.during = nil
	d.storageReport(ctx, &agentpb.StorageReport{})
	if rt.measured.Load() != 2 {
		t.Fatalf("measured %d times: the overlapping report was cached", rt.measured.Load())
	}
	if _, ok := d.storage.buildkitVolumes(); !ok {
		t.Fatal("the second report was not cached")
	}
	d.storageCleanup(ctx, &agentpb.StorageCleanup{Images: true})
	if _, ok := d.storage.buildkitVolumes(); ok {
		t.Fatal("invalidate kept the buildkit volumes")
	}
}
