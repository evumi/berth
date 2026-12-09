package docker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// LabelService is the service label the panel sets on instance and job containers.
const LabelService = "berth.service"

// Storage categories (agentpb.StorageCategory.kind).
const (
	KindImagesInUse     = "images_in_use"
	KindImagesUnused    = "images_unused"
	KindImagesDangling  = "images_dangling"
	KindBuildCache      = "build_cache"
	KindContainers      = "containers"
	KindContainerLogs   = "container_logs"
	KindVolumesService  = "volumes_service"
	KindVolumesOrphaned = "volumes_orphaned"
	KindVolumesPlatform = "volumes_platform"
	KindTemp            = "temp"
	KindOther           = "other"
)

var idRE = regexp.MustCompile(`^[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?$`)

// ServiceScope limits cleanup to one service's images, container logs and volumes. The zero
// value is the whole node.
type ServiceScope struct{ Org, Service string }

func (s ServiceScope) all() bool { return s.Service == "" }

// Valid: whole node, or both ids in the panel's id form (they are compared with labels and
// volume name prefixes).
func (s ServiceScope) Valid() bool {
	return s.Org == "" && s.Service == "" || idRE.MatchString(s.Org) && idRE.MatchString(s.Service)
}

func (s ServiceScope) container(l map[string]string) bool {
	return s.all() || l[LabelOrg] == s.Org && l[LabelService] == s.Service
}

func (s ServiceScope) image(im image.Summary) bool {
	if s.all() {
		return true
	}
	if im.Labels[LabelOrg] != s.Org {
		return false
	}
	return slices.Contains(localServices(im.RepoTags), s.Service)
}

func (s ServiceScope) volume(name string) bool {
	return s.all() || strings.HasPrefix(name, "berth-"+s.Org+"-"+s.Service+"-")
}

// tagService extracts the Berth service id from a local image tag ("berth/<svc>:<dep>" or
// "docker.io/berth/<svc>:<dep>").
func tagService(t string) (string, bool) {
	t = strings.TrimPrefix(t, "docker.io/")
	rest, ok := strings.CutPrefix(t, LocalImagePrefix)
	if !ok {
		return "", false
	}
	svc, _, ok := strings.Cut(rest, ":")
	if !ok || !idRE.MatchString(svc) {
		return "", false
	}
	return svc, true
}

func matchesService(ref, svc string) bool {
	s, ok := tagService(ref)
	return ok && s == svc
}

// localServices are the services of the berth/<service>:<deployment> tags of an image built
// on this node.
func localServices(tags []string) []string {
	var out []string
	for _, t := range tags {
		if svc, ok := tagService(t); ok && !slices.Contains(out, svc) {
			out = append(out, svc)
		}
	}
	return out
}

// ownedVolumeRE is serviceVolumeRE with three-part environment ids too (the project resources
// environment env_resources_prj_<id>). It only attributes bytes: such a volume is never an
// orphan candidate, so cleanup can never delete it.
var ownedVolumeRE = regexp.MustCompile(`^berth-[a-z]+_[a-z0-9]{1,64}-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64}){0,2}-.+$`)

// volumeOwner splits berth-<org>-<service>-<environment>-<name> (ids never contain '-').
func volumeOwner(name string) (org, service string, ok bool) {
	if !ownedVolumeRE.MatchString(name) {
		return "", "", false
	}
	parts := strings.SplitN(name, "-", 5)
	return parts[1], parts[2], true
}

func dangling(tags []string) bool {
	return !slices.ContainsFunc(tags, func(t string) bool { return t != "" && t != "<none>:<none>" })
}

// uniqueSize is what removing the image alone frees: its layers no other image shares.
func uniqueSize(im image.Summary) int64 {
	if im.SharedSize > 0 && im.SharedSize <= im.Size {
		return im.Size - im.SharedSize
	}
	return im.Size
}

// BuildkitVolume is one buildkitd state volume: the build cache of an org's daemon.
type BuildkitVolume struct {
	Org     string
	Preview bool
	Bytes   int64
}

// StorageUsage is the Docker side of a StorageReport. Build cache reclaimable bytes and temp
// dirs come from the builder; the agent puts them together.
type StorageUsage struct {
	Root            string // Docker's data root ("" if unknown)
	Categories      []*agentpb.StorageCategory
	Services        []*agentpb.ServiceStorage
	Orphans         []*agentpb.OrphanVolume
	BuildkitVolumes []BuildkitVolume
	Warnings        []string
}

type svcKey struct{ org, svc string }

// StorageUsage measures images, containers, their logs and volumes with one Docker disk usage
// call, one container list and one inspect per container (for the log path). protected are
// the agent's pinned images; reclaimable bytes use the same rules as cleanup.
func (r *Runtime) StorageUsage(ctx context.Context, req *agentpb.StorageReport, protected []string) (*StorageUsage, error) {
	out := &StorageUsage{}
	warn := func(format string, a ...any) { out.Warnings = append(out.Warnings, fmt.Sprintf(format, a...)) }
	if info, err := r.cli.Info(ctx, client.InfoOptions{}); err == nil {
		out.Root = info.Info.DockerRootDir
	}
	du, err := r.cli.DiskUsage(ctx, client.DiskUsageOptions{Containers: true, Images: true, Volumes: true, Verbose: true})
	if err != nil {
		return nil, fmt.Errorf("docker disk usage: %w", err)
	}
	cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	keep := imageKeys(append(slices.Clone(req.GetKeepImages()), protected...))
	services := map[svcKey]*agentpb.ServiceStorage{}
	svc := func(org, id string) *agentpb.ServiceStorage {
		k := svcKey{org, id}
		if services[k] == nil {
			services[k] = &agentpb.ServiceStorage{OrgId: org, ServiceId: id}
		}
		return services[k]
	}
	owned := func(l map[string]string) (*agentpb.ServiceStorage, bool) {
		if idRE.MatchString(l[LabelOrg]) && idRE.MatchString(l[LabelService]) {
			return svc(l[LabelOrg], l[LabelService]), true
		}
		return nil, false
	}

	// Writable layers come from disk usage; image users and mounts from the container list.
	cat := map[string]*agentpb.StorageCategory{}
	get := func(kind string) *agentpb.StorageCategory {
		if cat[kind] == nil {
			cat[kind] = &agentpb.StorageCategory{Kind: kind}
		}
		return cat[kind]
	}
	for _, kind := range []string{KindImagesInUse, KindImagesUnused, KindImagesDangling, KindContainers, KindContainerLogs, KindVolumesService, KindVolumesOrphaned, KindVolumesPlatform} {
		get(kind)
	}
	for _, c := range du.Containers.Items {
		get(KindContainers).Count++
		get(KindContainers).Bytes += max(c.SizeRw, 0)
		if s, ok := owned(c.Labels); ok {
			s.ContainerBytes += max(c.SizeRw, 0)
		}
	}
	users := map[string][]*agentpb.ServiceStorage{} // image id -> services running it
	used := map[string]bool{}
	mounted := map[string]bool{}
	for _, c := range cs.Items {
		used[c.ImageID] = true
		if s, ok := owned(c.Labels); ok && !slices.Contains(users[c.ImageID], s) {
			users[c.ImageID] = append(users[c.ImageID], s)
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume && m.Name != "" {
				mounted[m.Name] = true
			}
		}
	}

	// Images: unique sizes per image; in use is the rest of Docker's layer total, so shared
	// layers are counted once.
	cutoff := time.Now().Add(-recentImage).Unix()
	var notInUse int64
	for _, im := range du.Images.Items {
		size := uniqueSize(im)
		reclaim := prunable(im, used, cutoff, keep)
		var kind string
		switch {
		case used[im.ID]:
			kind = KindImagesInUse
		case dangling(im.RepoTags):
			kind = KindImagesDangling
		default:
			kind = KindImagesUnused
		}
		c := get(kind)
		c.Count++
		if kind != KindImagesInUse {
			c.Bytes += size
			notInUse += size
		}
		if reclaim {
			c.ReclaimableBytes += size
		}
		owners := slices.Clone(users[im.ID])
		if org := im.Labels[LabelOrg]; idRE.MatchString(org) {
			for _, id := range localServices(im.RepoTags) {
				if s := svc(org, id); !slices.Contains(owners, s) {
					owners = append(owners, s)
				}
			}
		}
		for _, s := range owners {
			s.ImageBytes += size
			if reclaim {
				s.ReclaimableBytes += size
			}
		}
	}
	if total := du.Images.TotalSize; total > 0 {
		get(KindImagesInUse).Bytes = max(total-notInUse, 0)
	}

	// Container logs: every container's json-file; what retention frees only for the
	// containers cleanup trims (instances and jobs).
	age, limit := time.Duration(req.GetLogMaxAgeSeconds())*time.Second, req.GetLogMaxBytes()
	now := time.Now()
	unreachable := 0
	for _, c := range cs.Items {
		ins, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		total, reclaim, err := logUsage(ins.Container.LogPath, age, limit, now)
		if err != nil {
			unreachable++
			continue
		}
		if !logRetained(c.Labels) {
			reclaim = 0
		}
		lc := get(KindContainerLogs)
		lc.Bytes += total
		lc.ReclaimableBytes += reclaim
		if total > 0 {
			lc.Count++
		}
		if s, ok := owned(c.Labels); ok {
			s.LogBytes += total
			s.ReclaimableBytes += reclaim
		}
	}
	if unreachable > 0 {
		warn("the log files of %d containers are not reachable from the agent", unreachable)
	}

	// Volumes.
	for _, v := range du.Volumes.Items {
		size := volumeSize(v)
		switch {
		case v.Labels[labelBuildkit] != "":
			out.BuildkitVolumes = append(out.BuildkitVolumes, buildkitVolume(v))
			continue
		case anonymousOrphan(v, mounted, now):
			c := get(KindVolumesOrphaned)
			c.Count++
			c.Bytes += max(size, 0)
			c.ReclaimableBytes += max(size, 0)
			out.Orphans = append(out.Orphans, &agentpb.OrphanVolume{Name: v.Name, SizeBytes: size, CreatedAt: v.CreatedAt})
			continue
		case !ownedVolumeRE.MatchString(v.Name):
			c := get(KindVolumesPlatform)
			c.Count++
			c.Bytes += max(size, 0)
			continue
		}
		org, id, _ := volumeOwner(v.Name)
		s := svc(org, id)
		s.VolumeBytes += max(size, 0)
		if orphan(v, mounted, req.GetKnownVolumePrefixes()) {
			c := get(KindVolumesOrphaned)
			c.Count++
			c.Bytes += max(size, 0)
			c.ReclaimableBytes += max(size, 0)
			s.OrphanVolumeBytes += max(size, 0)
			out.Orphans = append(out.Orphans, &agentpb.OrphanVolume{Name: v.Name, SizeBytes: size, CreatedAt: v.CreatedAt})
			continue
		}
		c := get(KindVolumesService)
		c.Count++
		c.Bytes += max(size, 0)
	}
	slices.SortFunc(out.Orphans, func(a, b *agentpb.OrphanVolume) int { return strings.Compare(a.Name, b.Name) })
	for _, kind := range []string{KindImagesInUse, KindImagesUnused, KindImagesDangling, KindContainers, KindContainerLogs, KindVolumesService, KindVolumesOrphaned, KindVolumesPlatform} {
		out.Categories = append(out.Categories, cat[kind])
	}
	for _, s := range services {
		out.Services = append(out.Services, s)
	}
	slices.SortFunc(out.Services, func(a, b *agentpb.ServiceStorage) int {
		return strings.Compare(a.OrgId+"/"+a.ServiceId, b.OrgId+"/"+b.ServiceId)
	})
	return out, nil
}

func buildkitVolume(v volume.Volume) BuildkitVolume {
	return BuildkitVolume{Org: v.Labels[LabelOrg], Preview: v.Labels["berth.buildkit.pool"] == "preview", Bytes: max(volumeSize(v), 0)}
}

// BuildkitVolumes are the buildkitd state volumes with their sizes.
func (r *Runtime) BuildkitVolumes(ctx context.Context) ([]BuildkitVolume, error) {
	du, err := r.cli.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true, Verbose: true})
	if err != nil {
		return nil, fmt.Errorf("volume disk usage: %w", err)
	}
	var out []BuildkitVolume
	for _, v := range du.Volumes.Items {
		if v.Labels[labelBuildkit] != "" {
			out = append(out, buildkitVolume(v))
		}
	}
	return out, nil
}

func volumeSize(v volume.Volume) int64 {
	if v.UsageData != nil {
		return v.UsageData.Size
	}
	return -1
}

// orphan: a service volume no container mounts (running or stopped) whose service and
// environment the panel no longer knows.
func orphan(v volume.Volume, mounted map[string]bool, known []string) bool {
	if !serviceVolumeRE.MatchString(v.Name) || mounted[v.Name] || v.Labels[labelBuildkit] != "" {
		return false
	}
	return !slices.ContainsFunc(known, func(p string) bool { return p != "" && strings.HasPrefix(v.Name, p) })
}

// logRetained: the containers whose logs cleanup trims (pruneContainerLogs).
func logRetained(l map[string]string) bool {
	return l[LabelManaged] == "1" && (l[LabelInstance] != "" || l[LabelJob] != "") && l[LabelSystem] == "" && l["berth.buildkit"] == ""
}

// logUsage is the size of a json-file log with its rotated files and what retention would free.
func logUsage(path string, maxAge time.Duration, maxBytes int64, now time.Time) (total, reclaim int64, err error) {
	if path == "" {
		return 0, 0, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	total = fi.Size()
	matches, _ := filepath.Glob(path + ".*")
	for _, m := range matches {
		if n, err := strconv.Atoi(strings.TrimPrefix(m, path+".")); err != nil || n < 1 {
			continue
		}
		if fi, err := os.Lstat(m); err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
	}
	if maxAge > 0 || maxBytes > 0 {
		_, reclaim, err = planLogFiles(path, maxAge, maxBytes, now, true)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return total, 0, nil
		}
	}
	return total, reclaim, nil
}

// StorageCleanup runs the Docker steps of a StorageCleanup: unused images, container logs and
// one orphan volume, each with the protection rules of node cleanup. A dry run changes
// nothing. Each step's error is a warning; the other steps still run.
func (r *Runtime) StorageCleanup(ctx context.Context, req *agentpb.StorageCleanup, protected []string) *agentpb.StorageCleanupResult {
	res := &agentpb.StorageCleanupResult{DryRun: req.GetDryRun()}
	warn := func(format string, a ...any) { res.Warnings = append(res.Warnings, fmt.Sprintf(format, a...)) }
	scope := ServiceScope{Org: req.GetOrgId(), Service: req.GetServiceId()}
	if !scope.Valid() {
		warn("invalid service scope")
		return res
	}
	keep := imageKeys(append(slices.Clone(req.GetKeepImages()), protected...))
	if req.GetImages() {
		n, bytes, err := r.pruneImagesScoped(ctx, keep, scope, req.GetDryRun())
		res.Images, res.ImageBytes = int32(n), bytes
		if err != nil {
			warn("images: %v", err)
		}
	}
	if age, limit := time.Duration(req.GetLogMaxAgeSeconds())*time.Second, req.GetLogMaxBytes(); age > 0 || limit > 0 {
		n, bytes, err := r.pruneContainerLogsScoped(ctx, age, limit, scope, req.GetDryRun())
		res.LogFiles, res.LogBytes = int32(n), bytes
		if err != nil {
			warn("container logs: %v", err)
		}
	}
	if name := req.GetVolume(); name != "" {
		size, err := r.removeOrphan(ctx, name, req.GetKnownVolumePrefixes(), scope, req.GetDryRun())
		switch {
		case errors.Is(err, ErrNotOrphan):
			res.VolumeRefused = true
			warn("volume: %v", err)
		case err != nil:
			warn("volume: %v", err)
		default:
			res.VolumeRemoved, res.VolumeBytes = name, size
		}
	}
	return res
}

// ErrNotOrphan refuses a volume that is not (or no longer) an orphan.
var ErrNotOrphan = errors.New("not an orphan service volume")

// removeOrphan removes one orphan service volume (a dry run only checks it). It is refused
// unless the volume has the service volume form, is in scope, is not a buildkitd volume,
// matches no known service/environment prefix and no container (running or stopped) mounts
// it. Docker removes it without force: its reference count, not the vol: lock (no create path
// takes it), is what stops a container created meanwhile from losing the volume. The size is
// -1 (inspect does not measure; the caller fills it from its last report).
func (r *Runtime) removeOrphan(ctx context.Context, name string, known []string, scope ServiceScope, dryRun bool) (int64, error) {
	anon := anonymousVolumeRE.MatchString(name) && scope.all() // anonymous volumes belong to no service
	if !anon && (!serviceVolumeRE.MatchString(name) || !scope.volume(name)) {
		return -1, ErrNotOrphan
	}
	unlock := r.locks.lock("vol:" + name)
	defer unlock()
	ins, err := r.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return -1, ErrNotOrphan
	}
	if err != nil {
		return -1, fmt.Errorf("inspect volume: %w", err)
	}
	mounted, err := r.mountedVolumes(ctx)
	if err != nil {
		return -1, err
	}
	v := ins.Volume
	v.Name = name
	if !orphan(v, mounted, known) && !(anon && anonymousOrphan(v, mounted, r.now())) {
		return -1, ErrNotOrphan
	}
	if dryRun {
		return volumeSize(v), nil
	}
	_, err = r.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	switch {
	case err == nil:
		return volumeSize(v), nil
	case cerrdefs.IsNotFound(err):
		return -1, ErrNotOrphan
	case cerrdefs.IsConflict(err):
		return -1, fmt.Errorf("volume %s is used by a container: %w", name, ErrNotOrphan)
	default:
		return -1, fmt.Errorf("remove volume %s: %w", name, err)
	}
}

// pruneImagesScoped is pruneImages limited to scope; a dry run sums the unique sizes of the
// images it would remove (a lower bound: layers shared only among them are freed too).
func (r *Runtime) pruneImagesScoped(ctx context.Context, keep map[string]bool, scope ServiceScope, dryRun bool) (int, int64, error) {
	if !dryRun {
		before := r.imageBytes(ctx)
		cands, err := r.imageCandidates(ctx, keep, scope, false)
		if err != nil {
			return 0, 0, err
		}
		n, errs := 0, []error(nil)
		for _, im := range cands {
			gone, err := r.removeImage(ctx, im, scope)
			if gone {
				n++
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("remove %s: %w", shortID(im.ID), err))
			}
		}
		var bytes int64
		if before >= 0 {
			if after := r.imageBytes(ctx); after >= 0 && after < before {
				bytes = before - after
			}
		}
		return n, bytes, errors.Join(errs...)
	}
	cands, err := r.imageCandidates(ctx, keep, scope, true)
	if err != nil {
		return 0, 0, err
	}
	var bytes int64
	for _, im := range cands {
		bytes += uniqueSize(im)
	}
	return len(cands), bytes, nil
}

// removeImage removes one candidate without force and reports whether the underlying image was
// deleted (an ImageRemove response carried a Deleted entry, not merely Untagged). Single-tag
// and untagged images are removed by immutable im.ID so a concurrent pull/re-tag cannot be hit.
// Multi-tag (or multi-digest) images must be untagged ref by ref because the engine refuses
// removal by ID while several refs point at it: in a service-scoped cleanup only refs belonging
// to scope.Service are untagged (protecting sibling services sharing an image ID), and each ref
// is locked via pulls.lockImage and re-verified with ImageInspect before removal so a tag that
// moved to a newer image ID is never removed.
func (r *Runtime) removeImage(ctx context.Context, im image.Summary, scope ServiceScope) (bool, error) {
	refs := imageRemovalRefs(im)
	multiRef := len(refs) > 1
	if multiRef && !scope.all() {
		var scoped []string
		for _, ref := range refs {
			if matchesService(ref, scope.Service) {
				scoped = append(scoped, ref)
			}
		}
		refs = scoped
	}
	gone := false
	var errs []error
	for _, ref := range refs {
		if multiRef {
			var unlock func()
			if r.pulls != nil {
				unlock = r.pulls.lockImage(ref)
			}
			ins, err := r.cli.ImageInspect(ctx, ref)
			if err != nil {
				if unlock != nil {
					unlock()
				}
				if cerrdefs.IsNotFound(err) {
					continue
				}
				errs = append(errs, fmt.Errorf("inspect %s: %w", ref, err))
				continue
			}
			if ins.ID != im.ID {
				if unlock != nil {
					unlock()
				}
				continue // tag moved to a different image since ImageList
			}
			res, err := r.cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{PruneChildren: false})
			if unlock != nil {
				unlock()
			}
			switch {
			case err == nil:
				if imageDeleted(res.Items) {
					gone = true
				}
			case cerrdefs.IsNotFound(err), cerrdefs.IsConflict(err):
			default:
				errs = append(errs, fmt.Errorf("tag %s: %w", ref, err))
			}
			continue
		}
		res, err := r.cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{PruneChildren: false})
		switch {
		case err == nil:
			if imageDeleted(res.Items) {
				gone = true
			}
		case cerrdefs.IsNotFound(err), cerrdefs.IsConflict(err):
		default:
			errs = append(errs, fmt.Errorf("image %s: %w", ref, err))
		}
	}
	return gone, errors.Join(errs...)
}

func imageDeleted(items []image.DeleteResponse) bool {
	for _, it := range items {
		if it.Deleted != "" {
			return true
		}
	}
	return false
}

// imageRemovalRefs are the references to remove: when multiple real tags point at the image,
// those tags (removing by ID is refused while several tags exist); without tags, multiple real
// repo@digest references when several repositories point at it; otherwise (single tag, single
// digest, or dangling) the immutable image ID.
func imageRemovalRefs(im image.Summary) []string {
	if refs := imageTagRefs(im); len(refs) > 1 {
		return refs
	} else if len(refs) == 1 {
		return []string{im.ID}
	}
	if digests := imageDigestRefs(im); len(digests) > 1 {
		return digests
	}
	return []string{im.ID}
}

// imageTagRefs are the real tags of an image (not the "<none>:<none>" placeholder).
func imageTagRefs(im image.Summary) []string {
	var out []string
	for _, t := range im.RepoTags {
		if t != "" && t != "<none>:<none>" {
			out = append(out, t)
		}
	}
	return out
}

// imageDigestRefs are the real repo@digest references of an image (not "<none>@<none>").
func imageDigestRefs(im image.Summary) []string {
	var out []string
	for _, d := range im.RepoDigests {
		if d != "" && d != "<none>@<none>" {
			out = append(out, d)
		}
	}
	return out
}

// imageCandidates are the images cleanup removes: unused by any container, not kept, not
// recent, not pinned (prunable), and in scope.
func (r *Runtime) imageCandidates(ctx context.Context, keep map[string]bool, scope ServiceScope, sizes bool) ([]image.Summary, error) {
	cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	used := map[string]bool{}
	for _, c := range cs.Items {
		used[c.ImageID] = true
	}
	imgs, err := r.cli.ImageList(ctx, client.ImageListOptions{All: false, SharedSize: sizes})
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}
	cutoff := time.Now().Add(-recentImage).Unix()
	var out []image.Summary
	for _, im := range imgs.Items {
		if prunable(im, used, cutoff, keep) && scope.image(im) {
			out = append(out, im)
		}
	}
	return out, nil
}

// pruneContainerLogsScoped is pruneContainerLogs limited to scope, or a dry run of it.
func (r *Runtime) pruneContainerLogsScoped(ctx context.Context, maxAge time.Duration, maxBytes int64, scope ServiceScope, dryRun bool) (int, int64, error) {
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true,
		Filters: client.Filters{}.Add("label", LabelManaged+"=1")})
	if err != nil {
		return 0, 0, fmt.Errorf("list containers: %w", err)
	}
	now := time.Now()
	files, bytes := 0, int64(0)
	var errs []error
	unreadable := 0
	for _, c := range list.Items {
		if !logRetained(c.Labels) || !scope.container(c.Labels) {
			continue
		}
		ins, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect %s: %w", strings.TrimPrefix(firstName(c.Names), "/"), err))
			continue
		}
		n, b, err := planLogFiles(ins.Container.LogPath, maxAge, maxBytes, now, dryRun)
		files, bytes = files+n, bytes+b
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
			unreadable++
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", strings.TrimPrefix(firstName(c.Names), "/"), err))
		}
	}
	if unreadable > 0 {
		errs = append(errs, fmt.Errorf("the log files of %d containers are not reachable from the agent", unreadable))
	}
	return files, bytes, errors.Join(errs...)
}
