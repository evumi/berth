package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A named volume that is new is owned by root. Docker copies the owner of the image directory
// into it when the mount target exists in the image (so most images work); when the target does
// not exist, an image whose USER is not root cannot write to it. fixNewVolumes gives the root of
// such a volume to the container's user, through the engine's archive API only: the tar entry of
// the mount directory is extracted with the container user's uid and gid in its header. The
// agent resolves a user name from the container's own /etc/passwd and /etc/group (read through
// the same archive API; a number needs no lookup). It does not use the daemon's copyUIDGID,
// which resolves the user inside the daemon, not the container: through Docker 29.3 the lookup
// is the host's passwd (idtools.LookupUser up to 27, moby/sys/user in the daemon process from
// 28; only the unreleased main branch resolves it from the container's filesystem), so a name
// the host does not know fails and a name the host maps differently gives the wrong owner.
// Explicit ids work on every engine version and are mapped through the daemon's userns.
// No host path, no shell, no helper container.
//
// When the engine cannot apply the ownership (an error from the lookup or the extraction) the
// failure is logged and the volume stays owned by root, as it was before this step existed.
//
// What is never touched: a volume that existed before this start (existing data and owners
// stay), a volume with any content (Docker's copy-up put it there), a volume whose root is not
// owned by root:root. On a rootless Docker the daemon cannot do it, so the agent leaves it alone.
//
// Podman has its own mechanism, which this archive step cannot beat. At container init (start)
// libpod's fixVolumePermissions chowns a new, empty named volume to the container user and then,
// unless the mount has the U option, chowns it again to the owner of the mount target in the
// image (and copies its mode), so for a target that exists in the image as root the volume
// ends up root-owned and a later extraction is overwritten. With U libpod recursively chowns
// the volume on container create, which would recursively rewrite ownership of existing data on
// every redeploy if applied unconditionally. podmanOwnedVolumes therefore restricts the U bind
// option strictly to volumes in fresh (brand-new volumes that did not exist before create).

// podmanOwnedVolumes moves brand-new named volumes (those present in fresh) of a Podman
// container from HostConfig.Mounts to HostConfig.Binds with the U option ("name:/path:U"), the
// only way the Docker-compatible API carries that option. Because libpod's :U recursively chowns
// on container create, existing volumes (not in fresh) and volumes shared from another service
// stay plain mounts so existing data and owners are never rewritten. A volume name or mount path
// the bind syntax cannot carry stays a plain mount (and logs a warning). user is the container's
// effective user (the service's run-as user, else the image's USER): only a non-root one gets U.
// A container that runs as root (an empty USER included) keeps libpod's default, under which a
// new volume takes the owner of the image's directory: images that start as root and drop
// privileges (gosu to the owner of their data directory) rely on that.
func podmanOwnedVolumes(hc *container.HostConfig, req *agentpb.RunContainer, user string, fresh map[string]bool, log *slog.Logger) {
	if hc == nil || user == "" || core.RunUserIsRoot(user) || len(fresh) == 0 {
		return
	}
	for _, v := range req.GetVolumes() {
		n, p := v.GetName(), v.GetMountPath()
		if v.GetFromService() != "" || !fresh[n] {
			continue // another service's volume or an existing volume: never recursively chown
		}
		if n == "" || strings.HasPrefix(n, ".") || strings.Contains(n, "..") || strings.ContainsAny(n, ":,/") || !strings.HasPrefix(p, "/") || strings.ContainsAny(p, ":,") {
			if n != "" && log != nil {
				log.Warn("podman volume ownership skipped: bind syntax cannot carry volume name or mount path", "instance", req.GetInstanceId(), "volume", n, "mount", p)
			}
			continue
		}
		i := slices.IndexFunc(hc.Mounts, func(m mount.Mount) bool { return m.Type == mount.TypeVolume && m.Source == n && m.Target == p })
		if i < 0 {
			continue
		}
		hc.Mounts = slices.Delete(hc.Mounts, i, i+1)
		hc.Binds = append(hc.Binds, n+":"+p+":U")
	}
}

// newVolumes returns the named volumes of req that do not exist yet (create makes them).
func (r *Runtime) newVolumes(ctx context.Context, req *agentpb.RunContainer) map[string]bool {
	if req.GetUser() != "" && core.RunUserIsRoot(req.GetUser()) {
		return nil
	}
	var out map[string]bool
	for _, v := range req.GetVolumes() {
		if v.GetFromService() != "" {
			continue // another service's volume: never given to this container's user
		}
		_, err := r.cli.VolumeInspect(ctx, v.GetName(), client.VolumeInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			if out == nil {
				out = map[string]bool{}
			}
			out[v.GetName()] = true
		} else if err != nil && r.log != nil {
			r.log.Warn("could not inspect volume before container create; leaving volume ownership unchanged", "instance", req.GetInstanceId(), "volume", v.GetName(), "err", err)
		}
	}
	return out
}

func (r *Runtime) isRootless(ctx context.Context) bool {
	r.rootlessOnce.Do(func() {
		info, err := r.cli.Info(ctx, client.InfoOptions{})
		if err != nil {
			if r.log != nil {
				r.log.Warn("could not inspect engine info for rootless mode; skipping new volume ownership fix", "err", err)
			}
			r.rootless = true
			return
		}
		r.rootless = slices.ContainsFunc(info.Info.SecurityOptions, func(o string) bool { return strings.Contains(o, "rootless") })
	})
	return r.rootless
}

// fixNewVolumes runs between create and start. Failures are logged and never fail the start:
// the container then behaves as it did before (the volume stays root-owned).
func (r *Runtime) fixNewVolumes(ctx context.Context, id string, req *agentpb.RunContainer, fresh map[string]bool) {
	if r.engine.EngineKind() == engine.Podman || len(fresh) == 0 {
		return
	}
	if r.isRootless(ctx) {
		return
	}
	ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		if !cerrdefs.IsNotFound(err) && r.log != nil {
			r.log.Warn("could not inspect container before fixing new volume ownership", "instance", req.GetInstanceId(), "container", id, "err", err)
		}
		return
	}
	if ins.Container.Config == nil || ins.Container.Config.User == "" || core.RunUserIsRoot(ins.Container.Config.User) {
		return // root (the image's USER or ours): nothing to fix
	}
	for _, v := range req.GetVolumes() {
		if !fresh[v.GetName()] {
			continue
		}
		if err := r.chownVolumeRoot(ctx, id, v.GetMountPath(), ins.Container.Config.User); err != nil {
			if r.log != nil {
				r.log.Warn("could not give a new volume to the container's user; it stays owned by root", "instance", req.GetInstanceId(), "volume", v.GetName(), "err", err)
			}
		}
	}
}

var errVolumeNotFresh = errors.New("volume root is not an empty directory owned by root")

// chownVolumeRoot extracts a tar entry for mountPath itself when the directory is empty and
// owned by root:root, with the resolved uid and gid of user.
func (r *Runtime) chownVolumeRoot(ctx context.Context, id, mountPath, user string) error {
	hdr, err := r.volumeRootHeader(ctx, id, mountPath)
	if err != nil {
		if errors.Is(err, errVolumeNotFresh) {
			return nil
		}
		return err
	}
	uid, gid, err := r.resolveRunUser(ctx, id, user)
	if err != nil {
		return err
	}
	if uid == 0 && gid == 0 {
		return nil
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: path.Base(mountPath) + "/", Mode: hdr.Mode & 0o7777, ModTime: hdr.ModTime, Uid: uid, Gid: gid}); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err = r.cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: path.Dir(mountPath), Content: &buf})
	return err
}

// maxUnixID matches core.ValidRunUser (UINT32_MAX - 1; 4294967295 is invalid in Linux userns).
const maxUnixID = 4294967294

func parseUnixID(s string) (int, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n > maxUnixID {
		return 0, false
	}
	return int(n), true
}

// resolveRunUser turns a container user ("name", "uid", "name:group", "uid:gid") into ids. A
// number needs no lookup; a name is read from the container's /etc/passwd and /etc/group. A
// uid without a known passwd entry keeps gid 0, as docker run does.
func (r *Runtime) resolveRunUser(ctx context.Context, id, user string) (uid, gid int, err error) {
	name, group, _ := strings.Cut(user, ":")
	if name != "" {
		n, isNum := parseUnixID(name)
		if isNum && group != "" {
			// Group is given explicitly below, so /etc/passwd is not needed at all.
			uid = n
		} else {
			e, ok, err := r.passwdEntry(ctx, id, "/etc/passwd", name, isNum)
			if err != nil {
				return 0, 0, err
			}
			switch {
			case ok:
				uid, gid = e[0], e[1]
			case isNum:
				uid = n
			default:
				return 0, 0, fmt.Errorf("user %q is not in the container's /etc/passwd", name)
			}
		}
	}
	if group != "" {
		if n, isNum := parseUnixID(group); isNum {
			gid = n
		} else {
			e, ok, err := r.passwdEntry(ctx, id, "/etc/group", group, false)
			if err != nil {
				return 0, 0, err
			}
			if !ok {
				return 0, 0, fmt.Errorf("group %q is not in the container's /etc/group", group)
			}
			gid = e[0]
		}
	}
	return uid, gid, nil
}

// passwdEntry looks name (or, byID, the numeric id) up in a passwd or group file of the
// container. For passwd it returns uid and gid, for group the gid in [0]. ok is false when the
// file or the entry does not exist (a missing file is not an error: scratch images have none).
func (r *Runtime) passwdEntry(ctx context.Context, id, file, name string, byID bool) (ids [2]int, ok bool, err error) {
	const maxSymlinkHops = 4
	cur := file
	var data []byte
	for hops := 0; ; hops++ {
		res, err := r.cli.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: cur})
		if err != nil {
			if cerrdefs.IsNotFound(err) {
				return ids, false, nil
			}
			return ids, false, err
		}
		tr := tar.NewReader(res.Content)
		hdr, herr := tr.Next()
		if herr != nil {
			res.Content.Close()
			return ids, false, herr
		}
		if hdr.Typeflag == tar.TypeSymlink {
			res.Content.Close()
			if hops >= maxSymlinkHops {
				return ids, false, fmt.Errorf("%s: too many symlinks", file)
			}
			target := hdr.Linkname
			if target == "" {
				return ids, false, fmt.Errorf("%s: empty symlink target", file)
			}
			if strings.HasPrefix(target, "/") {
				cur = path.Clean(target)
			} else {
				cur = path.Clean(path.Join(path.Dir(cur), target))
			}
			if !strings.HasPrefix(cur, "/") || cur == "/" {
				return ids, false, fmt.Errorf("%s: invalid symlink target %q", file, target)
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			res.Content.Close()
			return ids, false, fmt.Errorf("%s: not a regular file (type %d)", file, hdr.Typeflag)
		}
		data, err = io.ReadAll(io.LimitReader(tr, 1<<20))
		res.Content.Close()
		if err != nil {
			return ids, false, err
		}
		break
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) < 3 {
			continue
		}
		switch {
		case file == "/etc/group" && f[0] == name:
			n, valid := parseUnixID(f[2])
			if !valid {
				return ids, false, fmt.Errorf("invalid gid %q for group %q in %s", f[2], name, file)
			}
			return [2]int{n, 0}, true, nil
		case file == "/etc/passwd" && len(f) >= 4 && (!byID && f[0] == name || byID && f[2] == name):
			u, uok := parseUnixID(f[2])
			g, gok := parseUnixID(f[3])
			if !uok || !gok {
				return ids, false, fmt.Errorf("invalid uid/gid (%q:%q) for user %q in %s", f[2], f[3], name, file)
			}
			return [2]int{u, g}, true, nil
		}
	}
	return ids, false, nil
}

// volumeRootHeader reads the first two entries of the mount directory's archive: the directory
// itself (must be root:root) and then nothing (must be empty).
func (r *Runtime) volumeRootHeader(ctx context.Context, id, mountPath string) (*tar.Header, error) {
	res, err := r.cli.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: mountPath})
	if err != nil {
		return nil, err
	}
	defer res.Content.Close()
	tr := tar.NewReader(res.Content)
	hdr, err := tr.Next()
	if err != nil {
		return nil, err
	}
	if hdr.Typeflag != tar.TypeDir || hdr.Uid != 0 || hdr.Gid != 0 {
		return nil, errVolumeNotFresh
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errVolumeNotFresh
		}
		return nil, err
	}
	return hdr, nil
}

// maxImageVolumes bounds the paths reported for image VOLUME declarations.
const maxImageVolumes = 8

// imageVolumePaths are the container paths the engine gave anonymous volumes (the image's own
// VOLUME declarations) that no named volume of req covers. Paths only, sorted and bounded.
func (r *Runtime) imageVolumePaths(ctx context.Context, id string, req *agentpb.RunContainer) []string {
	ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil
	}
	return imageVolumePathsFromMounts(ins.Container.Mounts, req)
}

func imageVolumePathsFromMounts(mounts []container.MountPoint, req *agentpb.RunContainer) []string {
	covered := map[string]bool{}
	for _, v := range req.GetVolumes() {
		covered[path.Clean(v.GetMountPath())] = true
	}
	var out []string
	for _, m := range mounts {
		if m.Type != mount.TypeVolume || covered[path.Clean(m.Destination)] || !safeEventPath(m.Destination) {
			continue
		}
		out = append(out, m.Destination)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxImageVolumes {
		out = out[:maxImageVolumes]
	}
	return out
}

func safeEventPath(p string) bool {
	if !strings.HasPrefix(p, "/") || len(p) > 200 {
		return false
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// anonymousOrphanAge: an anonymous volume younger than this may still belong to a container
// being created.
const anonymousOrphanAge = time.Hour

// anonymousVolumeRE: the name of an anonymous volume (the engine's 64-hex id), which an image's
// VOLUME declaration creates.
var anonymousVolumeRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// anonymousOrphan: an anonymous volume no container (running or stopped) mounts and that is old
// enough not to belong to a container being created. Removing the container with its volumes
// normally takes them along; these are what an older agent or an engine restart left.
func anonymousOrphan(v volume.Volume, mounted map[string]bool, now time.Time) bool {
	if !anonymousVolumeRE.MatchString(v.Name) || mounted[v.Name] || v.Labels[labelBuildkit] != "" {
		return false
	}
	created, err := time.Parse(time.RFC3339Nano, v.CreatedAt)
	return err == nil && now.Sub(created) >= anonymousOrphanAge
}
