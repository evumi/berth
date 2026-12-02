package agent

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
)

// StorageMeter is the Docker side of the Storage page (*docker.Runtime). Optional: without it
// both storage commands are refused.
type StorageMeter interface {
	StorageUsage(ctx context.Context, req *agentpb.StorageReport, protected []string) (*docker.StorageUsage, error)
	StorageCleanup(ctx context.Context, req *agentpb.StorageCleanup, protected []string) *agentpb.StorageCleanupResult
	BuildkitVolumes(ctx context.Context) ([]docker.BuildkitVolume, error)
}

// CacheMeter measures build leftovers (*buildclient.Client). Optional.
type CacheMeter interface {
	CacheUsage(ctx context.Context) ([]buildwire.CacheUsage, error)
	TempUsage(maxAge time.Duration) (total, reclaimable int64, n int, err error)
}

// storageReportTTL bounds what a report costs: Docker's disk usage walks every volume, so a
// page left open (or several admins) reuse one measurement.
const storageReportTTL = 30 * time.Second

// storageTempAge is the temp dir age the Storage page frees, as scheduled node cleanup does.
const storageTempAge = 24 * time.Hour

// storageCache: measure serializes measurements (concurrent reports wait for one); mu guards
// the fields only and is never held across I/O, so a cleanup never waits for a measurement.
type storageCache struct {
	measure sync.Mutex
	mu      sync.Mutex
	key     string
	at      time.Time
	res     *agentpb.StorageReportResult
	// From the last measurement, whatever its protection lists: the build cache preview and
	// volume sizes use them instead of walking every volume again.
	buildkit []docker.BuildkitVolume
	sizes    map[string]int64
	// gen is bumped by invalidate: a measurement that started before a cleanup does not
	// store its (pre-cleanup) result.
	gen uint64
}

func (c *storageCache) get(key string, fresh bool) *agentpb.StorageReportResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !fresh && c.res != nil && c.key == key && time.Since(c.at) < storageReportTTL {
		return c.res
	}
	return nil
}

func (c *storageCache) invalidate() {
	c.mu.Lock()
	c.gen++
	c.res, c.buildkit, c.sizes = nil, nil, nil
	c.mu.Unlock()
}

// volumeSize is a volume's size from the last measurement (-1: unknown).
func (c *storageCache) volumeSize(name string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n, ok := c.sizes[name]; ok {
		return n
	}
	return -1
}

func (c *storageCache) buildkitVolumes() ([]docker.BuildkitVolume, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buildkit, c.sizes != nil
}

func (d *dispatcher) storageReport(ctx context.Context, req *agentpb.StorageReport) *agentpb.CommandResult {
	sm, ok := d.rt.(StorageMeter)
	if !ok {
		return &agentpb.CommandResult{Error: "storage reports are not available on this node"}
	}
	keyReq := proto.Clone(req).(*agentpb.StorageReport)
	keyReq.Fresh = false
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(keyReq)
	key := string(b)

	c := &d.storage
	if res := c.get(key, req.GetFresh()); res != nil {
		return storageResult(res)
	}
	c.measure.Lock()
	defer c.measure.Unlock()
	if res := c.get(key, false); res != nil && !req.GetFresh() {
		return storageResult(res) // measured while this request waited
	}
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()
	start := time.Now() // the age of what it measures, not of when it finished
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, u, err := d.measureStorage(ctx, sm, req)
	if err != nil {
		return &agentpb.CommandResult{Error: err.Error()}
	}
	sizes := map[string]int64{}
	for _, o := range res.OrphanVolumes {
		sizes[o.Name] = o.SizeBytes
	}
	res.MeasuredAtUnix = start.Unix()
	c.mu.Lock()
	if c.gen == gen {
		c.key, c.at, c.res, c.buildkit, c.sizes = key, start, res, u.BuildkitVolumes, sizes
	}
	c.mu.Unlock()
	return storageResult(res)
}

func storageResult(r *agentpb.StorageReportResult) *agentpb.CommandResult {
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StorageReport{StorageReport: r}}
}

func (d *dispatcher) measureStorage(ctx context.Context, sm StorageMeter, req *agentpb.StorageReport) (*agentpb.StorageReportResult, *docker.StorageUsage, error) {
	u, err := sm.StorageUsage(ctx, req, platformImages)
	if err != nil {
		return nil, nil, err
	}
	res := &agentpb.StorageReportResult{Services: u.Services, OrphanVolumes: u.Orphans, Warnings: u.Warnings, MeasuredAtUnix: time.Now().Unix()}
	res.Categories = append(res.Categories, u.Categories...)

	cm, _ := d.builder.(CacheMeter)
	bc, bcErr := buildCache(ctx, cm, u.BuildkitVolumes, req.GetBuildCacheKeepBytes())
	if bcErr != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("build cache: %v", bcErr))
	}
	res.Categories = append(res.Categories, bc)
	if cm != nil {
		total, reclaim, n, err := cm.TempUsage(storageTempAge)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("temp dirs: %v", err))
		}
		res.Categories = append(res.Categories, &agentpb.StorageCategory{Kind: docker.KindTemp, Bytes: total, ReclaimableBytes: reclaim, Count: int32(n)})
	}

	path := u.Root
	total, free, ok := statDisk(path)
	if !ok {
		path = d.dataDir
		total, free, ok = statDisk(path)
	}
	if ok {
		res.DiskPath, res.DiskTotalBytes, res.DiskFreeBytes = path, total, free
		res.DiskUsedBytes = total - free
		var counted int64
		for _, c := range res.Categories {
			counted += max(c.Bytes, 0)
		}
		// Measured categories can exceed the filesystem when Docker keeps data elsewhere.
		res.Categories = append(res.Categories, &agentpb.StorageCategory{Kind: docker.KindOther, Bytes: max(res.DiskUsedBytes-counted, 0)})
	} else {
		res.DiskTotalBytes, res.DiskUsedBytes, res.DiskFreeBytes = -1, -1, -1
		res.Warnings = append(res.Warnings, "disk size is not available")
	}
	return res, u, nil
}

// buildCache puts the buildkitd state volumes (what the cache takes on disk) together with
// BuildKit's own reclaimable figure for running daemons; a stopped daemon's volume is all
// reclaimable (no build uses it). keep is what PruneCache keeps per daemon: it prunes unused
// records only until the daemon holds keep bytes.
func buildCache(ctx context.Context, cm CacheMeter, vols []docker.BuildkitVolume, keep int64) (*agentpb.StorageCategory, error) {
	c := &agentpb.StorageCategory{Kind: docker.KindBuildCache}
	type pool struct {
		org     string
		preview bool
	}
	measured := map[pool]buildwire.CacheUsage{}
	var err error
	if cm != nil {
		var us []buildwire.CacheUsage
		us, err = cm.CacheUsage(ctx)
		for _, u := range us {
			if u.Running {
				measured[pool{u.Org, u.Preview}] = u
			}
		}
	}
	onDisk := map[pool]int64{}
	var order []pool
	for _, v := range vols {
		p := pool{v.Org, v.Preview}
		if _, ok := onDisk[p]; !ok {
			order = append(order, p)
		}
		onDisk[p] += v.Bytes
		c.Bytes += v.Bytes
		c.Count++
	}
	for _, p := range order {
		size, unused := onDisk[p], onDisk[p]
		if u, ok := measured[p]; ok {
			size, unused = max(u.Bytes, 0), min(u.Reclaimable, max(u.Bytes, 0))
		}
		c.ReclaimableBytes += prunedBytes(size, unused, keep)
	}
	c.ReclaimableBytes = min(c.ReclaimableBytes, c.Bytes)
	return c, err
}

// prunedBytes is what a prune keeping keep bytes frees from a cache of size bytes, unused of
// them prunable.
func prunedBytes(size, unused, keep int64) int64 {
	if keep <= 0 {
		return unused
	}
	return min(unused, max(size-keep, 0))
}

func statDisk(path string) (total, free int64, ok bool) {
	if path == "" {
		return 0, 0, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	bs := int64(st.Bsize)
	// As df: used + available, without the blocks reserved for root.
	return (int64(st.Blocks) - int64(st.Bfree) + int64(st.Bavail)) * bs, int64(st.Bavail) * bs, true
}

// storageCleanup frees space for the Storage page. A real run takes the node cleanup guard
// (one cleanup at a time); a dry run does not and changes nothing.
func (d *dispatcher) storageCleanup(ctx context.Context, req *agentpb.StorageCleanup) *agentpb.CommandResult {
	sm, ok := d.rt.(StorageMeter)
	if !ok {
		return &agentpb.CommandResult{Error: "storage cleanup is not available on this node"}
	}
	scoped := req.GetServiceId() != "" || req.GetOrgId() != ""
	if scoped && (req.GetBuildCache() || req.GetTempDirs()) {
		return &agentpb.CommandResult{Error: "build cache and temporary directories cannot be cleaned up per service"}
	}
	if !req.GetDryRun() {
		// TryLock: never wait here, holding nothing else either (reports do not take it).
		if !d.cleanupMu.TryLock() {
			return &agentpb.CommandResult{Error: "a node cleanup is already running"}
		}
		defer d.cleanupMu.Unlock()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	res := sm.StorageCleanup(ctx, req, platformImages)
	cm, _ := d.builder.(CacheMeter)
	cc, _ := d.builder.(CacheCleaner)
	if (req.GetBuildCache() || req.GetTempDirs()) && (cm == nil || cc == nil) {
		res.Warnings = append(res.Warnings, "build cache and temporary directory cleanup is not available on this node")
	}
	if req.GetBuildCache() && cm != nil && cc != nil {
		if req.GetDryRun() {
			vols, ok := d.storage.buildkitVolumes()
			if !ok {
				var err error
				if vols, err = sm.BuildkitVolumes(ctx); err != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("build cache: %v", err))
				}
			}
			c, err := buildCache(ctx, cm, vols, req.GetBuildCacheKeepBytes())
			res.BuildCacheBytes = c.ReclaimableBytes
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("build cache: %v", err))
			}
		} else {
			n, err := cc.PruneCache(ctx, req.GetBuildCacheKeepBytes())
			res.BuildCacheBytes = n
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("build cache: %v", err))
			}
		}
	}
	if req.GetTempDirs() && cm != nil && cc != nil {
		if req.GetDryRun() {
			_, reclaim, n, err := cm.TempUsage(storageTempAge)
			res.TempDirs, res.TempBytes = int32(n), reclaim
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("temp dirs: %v", err))
			}
		} else {
			n, bytes, err := cc.PruneTempDirs(max(storageTempAge, minTempDirAge))
			res.TempDirs, res.TempBytes = int32(n), bytes
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("temp dirs: %v", err))
			}
		}
	}
	if res.VolumeRemoved != "" && res.VolumeBytes < 0 {
		res.VolumeBytes = d.storage.volumeSize(res.VolumeRemoved)
	}
	if !req.GetDryRun() {
		d.storage.invalidate() // the next report measures again
		d.log.Info("storage cleanup", "org", req.GetOrgId(), "service", req.GetServiceId(), "images", res.Images, "image_bytes", res.ImageBytes,
			"log_files", res.LogFiles, "log_bytes", res.LogBytes, "build_cache_bytes", res.BuildCacheBytes, "temp_dirs", res.TempDirs,
			"volume", res.VolumeRemoved, "warnings", len(res.Warnings))
	}
	res.Warnings = slices.Compact(res.Warnings)
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StorageCleanup{StorageCleanup: res}}
}
