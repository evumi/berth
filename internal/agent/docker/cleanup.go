package docker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// serviceVolumeRE is the form of the volumes the panel names (deploy.dockerVolumeName):
// berth-<org>-<service>-<environment>-<name>. buildkitd state, the registry and headscale use
// other forms and are never reported or removed as orphans.
var serviceVolumeRE = regexp.MustCompile(`^berth-[a-z]+_[a-z0-9]{1,64}-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-.+$`)

// recentImage keeps images created in the last hour: a build or pull that started after the
// panel computed keep_images has an image no container uses yet.
const recentImage = time.Hour

// NormalizeImageRef returns the form keep lists are compared in (docker.io/library/nginx:latest
// for "nginx"); a reference that does not parse is returned as is.
func NormalizeImageRef(ref string) string {
	n, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	return reference.TagNameOnly(n).String()
}

// imageKeys are the normalized forms of keep refs; repo:tag@digest also matches repo@digest.
func imageKeys(refs []string) map[string]bool {
	keys := map[string]bool{}
	for _, r := range refs {
		if r == "" {
			continue
		}
		keys[NormalizeImageRef(r)] = true
		n, err := reference.ParseNormalizedNamed(r)
		if err != nil {
			continue
		}
		if d, ok := n.(reference.Digested); ok {
			if c, err := reference.WithDigest(reference.TrimNamed(n), d.Digest()); err == nil {
				keys[c.String()] = true
			}
		}
	}
	return keys
}

func keptRef(keys map[string]bool, refs ...string) bool {
	for _, r := range refs {
		if r != "" && r != "<none>:<none>" && r != "<none>@<none>" && keys[NormalizeImageRef(r)] {
			return true
		}
	}
	return false
}

// Cleanup runs the Docker steps of NodeCleanup: stopped instance containers, unused images,
// container log retention and the orphan volume report. protected are the agent's own pinned images. Each step's error is a
// warning in the result; the other steps still run.
func (r *Runtime) Cleanup(ctx context.Context, req *agentpb.NodeCleanup, protected []string) *agentpb.NodeCleanupResult {
	res := &agentpb.NodeCleanupResult{}
	warn := func(format string, a ...any) { res.Warnings = append(res.Warnings, fmt.Sprintf(format, a...)) }
	keep := imageKeys(append(slices.Clone(req.GetKeepImages()), protected...))

	if req.GetPruneStoppedContainers() {
		n, err := r.removeStoppedInstances(ctx, keep)
		res.ContainersRemoved = int32(n)
		if err != nil {
			warn("stopped containers: %v", err)
		}
	}
	if req.GetPruneImages() {
		n, bytes, err := r.pruneImages(ctx, keep)
		res.ImagesRemoved, res.ImageBytes = int32(n), bytes
		if err != nil {
			warn("images: %v", err)
		}
	}
	if age, limit := time.Duration(req.GetLogMaxAgeSeconds())*time.Second, req.GetLogMaxBytes(); age > 0 || limit > 0 {
		n, bytes, err := r.pruneContainerLogs(ctx, age, limit)
		res.LogFilesRemoved, res.LogBytes = int32(n), bytes
		if err != nil {
			warn("container logs: %v", err)
		}
	}
	if req.GetReportOrphanVolumes() {
		vols, err := r.orphanVolumes(ctx, req.GetKnownVolumePrefixes())
		res.OrphanVolumes = vols
		if err != nil {
			warn("volumes: %v", err)
		}
	}
	return res
}

// removeStoppedInstances removes exited deployment containers whose image the panel no longer
// keeps (superseded deployments). Jobs are left to their recovery, buildkitd to its reaper, and
// a stopped container of a kept image (a sleeping preview) stays.
func (r *Runtime) removeStoppedInstances(ctx context.Context, keep map[string]bool) (int, error) {
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true,
		Filters: client.Filters{}.Add("label", LabelManaged+"=1").Add("status", "exited").Add("status", "dead")})
	if err != nil {
		return 0, fmt.Errorf("list containers: %w", err)
	}
	n := 0
	var errs []error
	for _, c := range list.Items {
		if !removableStopped(c, keep) {
			continue
		}
		_, err := r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{RemoveVolumes: true})
		switch {
		case err == nil:
			n++
		case cerrdefs.IsNotFound(err), cerrdefs.IsConflict(err):
		default:
			errs = append(errs, fmt.Errorf("remove %s: %w", strings.TrimPrefix(firstName(c.Names), "/"), err))
		}
	}
	return n, errors.Join(errs...)
}

func removableStopped(c container.Summary, keep map[string]bool) bool {
	l := c.Labels
	if l[LabelManaged] != "1" || l[LabelInstance] == "" || l[LabelJob] != "" || l["berth.buildkit"] != "" {
		return false
	}
	if c.State != container.StateExited && c.State != container.StateDead {
		return false
	}
	return !keptRef(keep, c.Image, l[LabelImageRef])
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// pruneImages removes every image no container uses (running or not) that is neither kept nor
// recent. Docker refuses an image a container still uses or one with children; those are
// skipped. Reclaimed bytes are the drop in Docker's image disk usage.
func (r *Runtime) pruneImages(ctx context.Context, keep map[string]bool) (int, int64, error) {
	return r.pruneImagesScoped(ctx, keep, ServiceScope{}, false)
}

// panelMoveImageRepo is the repository a panel move-in tags Headscale's image under.
const panelMoveImageRepo = "berth-panel-move/headscale"

// prunable reports whether node cleanup removes a local image: unused, not recent, not kept by
// the panel or the agent, and not a copy of a pinned platform image under any name (pinnedLocal).
func prunable(im image.Summary, used map[string]bool, cutoff int64, keep map[string]bool) bool {
	// The image of a Headscale that moves here with the panel: loaded before the switch,
	// used by no container until after it (panelmove.HeadscaleImageRepo).
	if slices.ContainsFunc(im.RepoTags, func(t string) bool { return strings.HasPrefix(t, panelMoveImageRepo+":") }) {
		return false
	}
	return !used[im.ID] && im.Created <= cutoff && !keptRef(keep, im.RepoTags...) && !keptRef(keep, im.RepoDigests...) &&
		!pinnedLocal(localImage{ID: im.ID, RepoDigests: im.RepoDigests})
}

func (r *Runtime) imageBytes(ctx context.Context) int64 {
	du, err := r.cli.DiskUsage(ctx, client.DiskUsageOptions{Images: true})
	if err != nil {
		return -1
	}
	return du.Images.TotalSize
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (r *Runtime) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

// orphanVolumes lists service volumes that no container mounts and whose service and
// environment the panel no longer knows. Nothing is removed.
func (r *Runtime) orphanVolumes(ctx context.Context, known []string) ([]*agentpb.OrphanVolume, error) {
	inUse, err := r.mountedVolumes(ctx)
	if err != nil {
		return nil, err
	}
	// Verbose: API 1.52 and later return the volume list only on request.
	du, err := r.cli.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true, Verbose: true})
	if err != nil {
		return nil, fmt.Errorf("volume disk usage: %w", err)
	}
	now := r.now()
	var out []*agentpb.OrphanVolume
	for _, v := range du.Volumes.Items {
		if orphan(v, inUse, known) || anonymousOrphan(v, inUse, now) {
			out = append(out, &agentpb.OrphanVolume{Name: v.Name, SizeBytes: volumeSize(v), CreatedAt: v.CreatedAt})
		}
	}
	slices.SortFunc(out, func(a, b *agentpb.OrphanVolume) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (r *Runtime) mountedVolumes(ctx context.Context) (map[string]bool, error) {
	cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	used := map[string]bool{}
	for _, c := range cs.Items {
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume && m.Name != "" {
				used[m.Name] = true
			}
		}
	}
	return used, nil
}

// RemoveOrphanVolume removes one service or anonymous orphan volume an admin confirmed.
// Anything that is not a service volume or a qualifying anonymous orphan (age >= 1h, not
// buildkit state), or that a container (running or stopped) mounts, is refused.
func (r *Runtime) RemoveOrphanVolume(ctx context.Context, name string) error {
	anon := anonymousVolumeRE.MatchString(name)
	if !serviceVolumeRE.MatchString(name) && !anon {
		return invalid("not a service volume")
	}
	unlock := r.locks.lock("vol:" + name)
	defer unlock()
	inUse, err := r.mountedVolumes(ctx)
	if err != nil {
		return err
	}
	if inUse[name] {
		return fmt.Errorf("volume %s is used by a container", name)
	}
	if anon {
		ins, err := r.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect volume %s: %w", name, err)
		}
		v := ins.Volume
		v.Name = name
		if !anonymousOrphan(v, inUse, r.now()) {
			return invalid("volume %s is not an orphan anonymous volume", name)
		}
	}
	_, err = r.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	switch {
	case err == nil, cerrdefs.IsNotFound(err):
		return nil
	case cerrdefs.IsConflict(err):
		return fmt.Errorf("volume %s is used by a container", name)
	default:
		return fmt.Errorf("remove volume %s: %w", name, err)
	}
}
