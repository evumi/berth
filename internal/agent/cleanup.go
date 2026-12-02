package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
)

// NodeCleaner runs the Docker steps of NodeCleanup (*docker.Runtime). Optional: without it
// NodeCleanup only prunes the build cache and temp dirs, and RemoveOrphanVolume is refused.
type NodeCleaner interface {
	Cleanup(ctx context.Context, req *agentpb.NodeCleanup, protected []string) *agentpb.NodeCleanupResult
	RemoveOrphanVolume(ctx context.Context, name string) error
}

// VolumeMeasurer reports service volume sizes (*docker.Runtime). Optional: without it
// VolumeUsage is refused and the panel shows usage as unknown.
type VolumeMeasurer interface {
	VolumeUsage(ctx context.Context, names []string) (map[string]int64, time.Time, error)
}

func (d *dispatcher) volumeUsage(ctx context.Context, req *agentpb.VolumeUsage) *agentpb.CommandResult {
	vm, ok := d.rt.(VolumeMeasurer)
	if !ok {
		return &agentpb.CommandResult{Error: "volume usage is not available on this node"}
	}
	sizes, at, err := vm.VolumeUsage(ctx, req.GetVolumes())
	if err != nil {
		return &agentpb.CommandResult{Error: err.Error()}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeUsage{VolumeUsage: &agentpb.VolumeUsageResult{SizeBytes: sizes, MeasuredAtUnix: at.Unix()}}}
}

// CacheCleaner prunes build leftovers (*build.Builder). Optional.
type CacheCleaner interface {
	PruneCache(ctx context.Context, keepBytes int64) (int64, error)
	PruneTempDirs(maxAge time.Duration) (int, int64, error)
}

// minTempDirAge keeps the temp dirs of builds that may still run, whatever the panel asks.
const minTempDirAge = 6 * time.Hour

// platformImages are the agent's own pinned images. They are kept even when no container uses
// them right now (a stopped and removed buildkitd, an east-west proxy not yet started).
var platformImages = []string{buildwire.DefaultBuildkitImage, buildwire.DefaultBuildkitRootlessImage, eastwest.DefaultImage}

func (d *dispatcher) nodeCleanup(ctx context.Context, req *agentpb.NodeCleanup) *agentpb.CommandResult {
	if !d.cleanupMu.TryLock() {
		return &agentpb.CommandResult{Error: "a node cleanup is already running"}
	}
	defer d.cleanupMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	res := &agentpb.NodeCleanupResult{}
	if nc, ok := d.rt.(NodeCleaner); ok {
		res = nc.Cleanup(ctx, req, platformImages)
	} else if req.GetPruneImages() || req.GetPruneStoppedContainers() || req.GetReportOrphanVolumes() || req.GetLogMaxAgeSeconds() > 0 || req.GetLogMaxBytes() > 0 {
		res.Warnings = append(res.Warnings, "image, container and log cleanup is not available on this node")
	}
	cc, _ := d.builder.(CacheCleaner)
	if cc == nil && (req.GetPruneBuildCache() || req.GetTempDirMaxAgeSeconds() > 0) {
		res.Warnings = append(res.Warnings, "build cache and temporary directory cleanup is not available on this node")
	}
	if req.GetPruneBuildCache() && cc != nil {
		n, err := cc.PruneCache(ctx, req.GetBuildCacheKeepBytes())
		res.BuildCacheBytes = n
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("build cache: %v", err))
		}
	}
	if age := time.Duration(req.GetTempDirMaxAgeSeconds()) * time.Second; age > 0 && cc != nil {
		n, bytes, err := cc.PruneTempDirs(max(age, minTempDirAge))
		res.TempDirsRemoved, res.TempBytes = int32(n), bytes
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("temp dirs: %v", err))
		}
	}
	d.log.Info("node cleanup", "containers", res.ContainersRemoved, "images", res.ImagesRemoved,
		"image_bytes", res.ImageBytes, "log_files", res.LogFilesRemoved, "log_bytes", res.LogBytes, "build_cache_bytes", res.BuildCacheBytes, "temp_dirs", res.TempDirsRemoved,
		"orphan_volumes", len(res.OrphanVolumes), "warnings", len(res.Warnings))
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: res}}
}
